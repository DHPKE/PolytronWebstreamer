package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Manager keeps the running programs in line with the configuration.
type Manager struct {
	ctx    context.Context
	store  *Store
	engine *Engine
	dir    string // previews

	encoders []string // hardware encoders that work on this machine

	mu       sync.Mutex
	channels map[string]*running
}

type running struct {
	ingest *proc
	rtc    *proc
	pushes map[string]*proc

	mu        sync.Mutex
	live      bool
	info      *Program
	converted bool
	problem   string
}

func (r *running) isLive() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.live
}

func newManager(ctx context.Context, s *Store, e *Engine, dir string) *Manager {
	return &Manager{ctx: ctx, store: s, engine: e, dir: dir, channels: map[string]*running{}}
}

func (m *Manager) previewFile(id string) string { return filepath.Join(m.dir, id+".jpg") }

// apply starts, restarts and stops only what a change affects.
func (m *Manager) apply() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() != nil {
		return
	}
	cfg := m.store.get()
	wanted := map[string]bool{}
	for _, c := range cfg.Channels {
		switch {
		case !c.Enabled:
		case cfg.Role != "edge":
			wanted[c.ID] = true
			m.applyChannel(cfg, c)
		case cfg.Master != nil && c.Outputs.any():
			// Edges fetch the finished channel from the master and never send pushes.
			wanted[c.ID] = true
			m.applyRelay(cfg, c)
		}
	}
	for id, r := range m.channels {
		if !wanted[id] {
			m.stopChannel(id, r)
		}
	}
	m.engine.dropForbidden(m.ctx)
}

func (m *Manager) stopChannel(id string, r *running) {
	for _, p := range r.pushes {
		p.stop()
	}
	if r.rtc != nil {
		r.rtc.stop()
	}
	if r.ingest != nil {
		r.ingest.stop()
	}
	os.Remove(m.previewFile(id))
	delete(m.channels, id)
}

func (m *Manager) stopAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, r := range m.channels {
		m.stopChannel(id, r)
	}
}

func needsStream(c Channel) bool {
	if c.Outputs.any() {
		return true
	}
	for _, p := range c.Pushes {
		if p.Enabled {
			return true
		}
	}
	return false
}

func (m *Manager) applyChannel(cfg Config, c Channel) {
	r := m.channels[c.ID]
	if r == nil {
		r = &running{pushes: map[string]*proc{}}
		m.channels[c.ID] = r
	}

	// WebRTC cannot show B-frames, so it only affects inputs that have them.
	r.mu.Lock()
	avoidB := c.Outputs.WebRTC && r.info != nil && r.info.BFrames && c.Convert == "auto" && r.info.Video == "h264" && !r.info.Interlaced
	r.mu.Unlock()
	key := fmt.Sprint(c.URL, "|", c.Program, "|", c.Convert, "|", c.Height, "|", needsStream(c), "|", avoidB, "|", cfg.InputIP, "|", cfg.Encoder)
	if r.ingest == nil || r.ingest.key != key {
		if r.ingest != nil {
			r.ingest.stop()
		}
		r.ingest = startProc(m.ctx, m.ingestSpec(key, cfg, c, r))
	}

	if r.rtc != nil && !c.Outputs.WebRTC {
		r.rtc.stop()
		r.rtc = nil
	}
	if r.rtc == nil && c.Outputs.WebRTC {
		r.rtc = startProc(m.ctx, m.followSpec(c.ID, "rtc", r, func() []string {
			return []string{"-map", "0", "-c:v", "copy", "-c:a", "libopus", "-b:a", "128k",
				"-f", "rtsp", "-rtsp_transport", "tcp", m.engine.internalURL(rtcPath(c.ID))}
		}))
	}

	wanted := map[string]Push{}
	for _, p := range c.Pushes {
		if p.Enabled {
			wanted[p.ID] = p
		}
	}
	for id, p := range r.pushes {
		if w, ok := wanted[id]; !ok || w.URL != p.key {
			p.stop()
			delete(r.pushes, id)
		}
	}
	for id, p := range wanted {
		if r.pushes[id] == nil {
			r.pushes[id] = startProc(m.ctx, m.followSpec(c.ID, p.URL, r, func() []string {
				format := "flv"
				if strings.HasPrefix(p.URL, "srt:") {
					format = "mpegts"
				}
				// Copied AAC from the engine loses the sound on the way (seen with SRT), so it is encoded again.
				return []string{"-map", "0", "-c:v", "copy", "-c:a", "aac", "-b:a", "160k", "-f", format, p.URL}
			}))
		}
	}
}

// followSpec runs ffmpeg on the finished stream of a channel once it is live.
func (m *Manager) followSpec(id, key string, r *running, output func() []string) procSpec {
	return procSpec{
		key:   key,
		label: id + " output",
		command: func(ctx context.Context) (string, []string, error) {
			for !r.isLive() {
				select {
				case <-ctx.Done():
					return "", nil, ctx.Err()
				case <-time.After(300 * time.Millisecond):
				}
			}
			args := []string{"-v", "error", "-nostdin", "-progress", "pipe:1", "-fflags", "nobuffer",
				"-analyzeduration", "1000000", "-rtsp_transport", "tcp", "-timeout", "8000000",
				"-i", m.engine.internalURL(mainPath(id))}
			return *ffmpegPath, append(args, output()...), nil
		},
		onStdout: func(rd io.Reader) { watchProgress(rd, 15*time.Second, func() {}) },
		redact: func(s string) string {
			// The key can hold a stream key, for example for YouTube.
			return m.engine.redact(strings.ReplaceAll(s, key, "the destination"))
		},
	}
}

func (m *Manager) ingestSpec(key string, cfg Config, c Channel, r *running) procSpec {
	return procSpec{
		key:   key,
		label: c.ID + " input",
		command: func(ctx context.Context) (string, []string, error) {
			list, err := probe(ctx, c.URL, cfg.InputIP)
			var p Program
			if err == nil {
				p, err = pickProgram(list, c.Program)
			}
			if err == nil && p.Width == 0 {
				err = errors.New("the picture cannot be read, the channel may be encrypted")
			}
			r.mu.Lock()
			if err != nil {
				r.problem = err.Error()
				r.mu.Unlock()
				return "", nil, err
			}
			newB := p.BFrames && c.Convert == "auto" && p.Video == "h264" && !p.Interlaced && (r.info == nil || !r.info.BFrames)
			r.info, r.problem = &p, ""
			convert := needsConvert(c, p)
			r.converted = convert && needsStream(c)
			r.mu.Unlock()
			if newB && c.Outputs.WebRTC {
				// The key depends on B-frames, so bring it up to date without a second restart.
				go m.apply()
				return "", nil, errors.New("starting")
			}
			return *ffmpegPath, m.ingestArgs(cfg, c, p, convert), nil
		},
		onStdout: func(rd io.Reader) {
			watchProgress(rd, 15*time.Second, func() {
				r.mu.Lock()
				r.live = true
				r.mu.Unlock()
			})
		},
		onExit: func() {
			r.mu.Lock()
			r.live = false
			r.mu.Unlock()
		},
		redact: m.engine.redact,
	}
}

// needsConvert decides whether browsers can play the input as it is.
func needsConvert(c Channel, p Program) bool {
	switch c.Convert {
	case "always":
		return true
	case "never":
		return false
	}
	return p.Video != "h264" || p.Interlaced || p.PixFmt != "yuv420p" ||
		(c.Outputs.WebRTC && p.BFrames) || (c.Height > 0 && p.Height > c.Height)
}

func (m *Manager) ingestArgs(cfg Config, c Channel, p Program, convert bool) []string {
	stream := needsStream(c)
	encoder := ""
	if stream && convert {
		encoder = m.pickEncoder(cfg.Encoder)
	}
	args := []string{"-y", "-v", "error", "-nostdin", "-progress", "pipe:1", "-stats_period", "1"}
	if encoder == "vaapi" {
		args = append(args, "-vaapi_device", "/dev/dri/renderD128")
	}
	// Without this limit FFmpeg studies some streams for more than ten seconds.
	args = append(args, "-analyzeduration", "3000000", "-probesize", "10000000", "-fflags", "+genpts+discardcorrupt")
	if encoder == "" {
		// Only the preview needs decoding here, so key frames are enough.
		args = append(args, "-skip_frame", "nokey")
	}
	args = append(args, inputArgs(c.URL, cfg.InputIP)...)

	if stream {
		args = append(args, "-map", mapVideo(p))
		if p.audioIndex >= 0 {
			args = append(args, "-map", mapAudio(p), "-c:a", "aac", "-b:a", "160k", "-ac", "2", "-ar", "48000",
				"-af", "aresample=async=1000")
		}
		if convert {
			args = append(args, videoArgs(encoder, p, c.Height)...)
		} else {
			args = append(args, "-c:v", "copy")
		}
		args = append(args, "-f", "rtsp", "-rtsp_transport", "tcp", m.engine.internalURL(mainPath(c.ID)))
	}
	return append(args, "-map", mapVideo(p), "-an",
		"-vf", "select='isnan(prev_selected_t)+gte(t-prev_selected_t,2)',scale=480:270",
		"-fps_mode", "vfr", "-c:v", "mjpeg", "-pix_fmt", "yuvj420p", "-q:v", "5",
		"-f", "image2", "-update", "1", "-atomic_writing", "1", m.previewFile(c.ID))
}

func videoArgs(encoder string, p Program, maxHeight int) []string {
	h := p.Height
	if maxHeight > 0 && maxHeight < h {
		h = maxHeight
	}
	h -= h % 2
	// dar keeps 16:9 SD channels, which are stored as 720x576, from looking squeezed.
	filter := fmt.Sprintf("scale=w='trunc(%d*dar/2)*2':h=%d,setsar=1", h, h)
	if p.Interlaced {
		filter = "yadif=mode=send_frame:deint=interlaced," + filter
	}
	kbit := 2000
	switch {
	case h > 1080:
		kbit = 14000
	case h > 720:
		kbit = 5000
	case h > 576:
		kbit = 3500
	}
	if p.FPS > 31 && !p.Interlaced {
		kbit = kbit * 3 / 2
	}
	pix := "nv12"
	codec := []string{"-c:v", "h264_qsv", "-preset", "faster"}
	switch encoder {
	case "cpu":
		pix = "yuv420p"
		codec = []string{"-c:v", "libx264", "-preset", "veryfast", "-tune", "zerolatency"}
	case "nvidia":
		pix = "yuv420p"
		codec = []string{"-c:v", "h264_nvenc", "-preset", "p4", "-tune", "ll"}
	case "vaapi":
		pix = "nv12,hwupload"
		codec = []string{"-c:v", "h264_vaapi"}
	}
	fps := p.FPS
	if fps < 1 || fps > 120 {
		fps = 25
	}
	args := append([]string{"-vf", filter + ",format=" + pix}, codec...)
	return append(args, "-profile:v", "main", "-bf", "0", "-g", fmt.Sprint(int(fps*2+0.5)),
		"-b:v", fmt.Sprintf("%dk", kbit), "-maxrate", fmt.Sprintf("%dk", kbit*5/4), "-bufsize", fmt.Sprintf("%dk", kbit*2))
}

// detectEncoders tries each hardware encoder with a short test picture.
func (m *Manager) detectEncoders() {
	for _, name := range []string{"nvidia", "intel", "vaapi"} {
		args := []string{"-v", "error", "-nostdin"}
		if name == "vaapi" {
			args = append(args, "-vaapi_device", "/dev/dri/renderD128")
		}
		args = append(args, "-f", "lavfi", "-i", "color=size=640x360:rate=25")
		args = append(args, videoArgs(name, Program{Height: 360, FPS: 25}, 0)...)
		args = append(args, "-frames:v", "10", "-f", "null", "-")
		ctx, cancel := context.WithTimeout(m.ctx, 15*time.Second)
		if exec.CommandContext(ctx, *ffmpegPath, args...).Run() == nil {
			m.encoders = append(m.encoders, name)
		}
		cancel()
	}
	log.Printf("hardware encoders: %v", m.encoders)
}

func (m *Manager) pickEncoder(setting string) string {
	for _, e := range m.encoders {
		if setting == "auto" || setting == e {
			return e
		}
	}
	return "cpu"
}

// Status is what the interface shows about one channel.
type Status struct {
	State     string            `json:"state"` // off, starting, live, nosignal
	Problem   string            `json:"problem"`
	Input     *Program          `json:"input"`
	Converted bool              `json:"converted"`
	Viewers   map[string]int    `json:"viewers"`
	Pushes    map[string]string `json:"pushes"` // running, or the problem
}

func (m *Manager) status() map[string]Status {
	ctx, cancel := context.WithTimeout(m.ctx, 2*time.Second)
	defer cancel()
	viewers := m.engine.countViewers(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	res := map[string]Status{}
	for id, r := range m.channels {
		_, procErr := r.ingest.status()
		r.mu.Lock()
		s := Status{State: "starting", Problem: r.problem, Input: r.info, Converted: r.converted, Viewers: viewers[id], Pushes: map[string]string{}}
		if r.live {
			s.State = "live"
		} else if r.problem != "" {
			s.State = "nosignal"
		} else if procErr != "" && procErr != "starting" {
			s.Problem = "the stream was interrupted, trying again"
		}
		r.mu.Unlock()
		for pid, p := range r.pushes {
			on, msg := p.status()
			switch {
			case on:
				msg = "running"
			case msg == "":
				msg = "waiting"
			}
			s.Pushes[pid] = msg
		}
		res[id] = s
	}
	return res
}
