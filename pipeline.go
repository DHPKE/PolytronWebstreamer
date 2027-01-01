package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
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

	tr10       tr10Senders
	tr10Notify func() // tells NMOS that something about the streams may have changed

	statusMu   sync.Mutex
	lastStatus map[string]Status // shared by everyone who asks within a second
	statusAt   time.Time

	mu       sync.Mutex
	channels map[string]*running
}

type running struct {
	ingest *proc
	rtc    *proc
	pushes map[string]*proc
	mcast  *proc // MPEG-TS over RTP multicast
	aes67  *proc
	ndi    *proc
	omt    *proc
	tr10   *proc

	ladder    *proc         // smaller pictures for the player, see qualities.go
	ladderRTC map[int]*proc // the same for WebRTC, by height

	mu        sync.Mutex
	live      bool
	info      *Program
	converted bool
	problem   string
	sound     string    // why there is none although a stream arrives, see tr10_aes3.go
	noData    string    // why the ancillary data that is connected is not passed on
	watched   time.Time // when somebody last watched, see care.go
	heights   []int     // the qualities the player can choose from now
	// NDI and OMT receivers that are connected.
	receivers, omtReceivers int

	gpu, ndiGPU, omtGPU, tr10GPU, ladderGPU gpuGuard // of the input, the NDI, OMT and TR-10 senders and the smaller pictures

	places         tr10Places // where the TR-10 streams go
	sent, received pathWatch  // redundant TR-10 streams
}

// gpuGuard keeps a graphics chip that stopped working from keeping a channel
// off the air. After three failures in a row the processor works for a while.
// Then the chip gets another try (see Caretaker.refresh), and when that fails
// too the next pause is twice as long.
type gpuGuard struct {
	mu    sync.Mutex
	fails int
	until time.Time // the processor works until then
	pause time.Duration
	quiet time.Duration // the last pause, when nothing named the chip as the reason
	onCPU bool          // the running program would use the chip without the pause
}

const (
	gpuPause, gpuPauseMax = 10 * time.Minute, 24 * time.Hour
	gpuPauseQuiet         = 6 * time.Hour    // the longest when only the picture stood still
	gpuProven             = 10 * time.Minute // a run this long clears the chip in any case
)

// What FFmpeg says, or how it ends, when the graphics chip is the reason.
var gpuTrouble = regexp.MustCompile(`(?i)vaapi|libva|cuda|nvenc|cuvid|qsv|hwdownload|hwupload|hwaccel|AVHW|` +
	`signal: aborted|signal: segmentation|exit status 13[49]|double free`)

// FFmpeg puts these in front of messages. They name the encoder whatever the
// reason is, also when the engine closed the connection.
var streamLabel = regexp.MustCompile(`\[(?:[va]?[io]st#|enc:|dec:)[^\]]*\]`)

// result counts runs on the graphics chip that ended early because of it.
func (g *gpuGuard) result(ran time.Duration, detail, label string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	chip := gpuTrouble.MatchString(streamLabel.ReplaceAllString(detail, ""))
	if ran > gpuProven || ran > healthyRun+stallTime && !chip {
		g.fails, g.pause, g.quiet = 0, 0, 0
		return
	}
	if !chip && !strings.Contains(detail, "no new picture") {
		return
	}
	if g.fails++; g.fails >= 3 {
		g.fails = 2 // one more failure after the pause is enough
		if chip {
			g.pause, g.quiet = min(max(2*g.pause, gpuPause), gpuPauseMax), 0
		} else {
			// Perhaps only the input stopped, so begin with a short pause again.
			g.quiet = min(max(2*g.quiet, gpuPause), gpuPauseQuiet)
			g.pause = g.quiet
		}
		g.until = time.Now().Add(g.pause)
		log.Printf("%s: the graphics chip keeps failing, the processor works for the next %v", label, g.pause)
	}
}

func (g *gpuGuard) paused() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return time.Now().Before(g.until)
}

func (g *gpuGuard) setCPU(on bool) {
	g.mu.Lock()
	g.onCPU = on
	g.mu.Unlock()
}

// over tells that the pause ended while the program still uses the processor.
func (g *gpuGuard) over() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.onCPU && time.Now().After(g.until)
}

func (r *running) isLive() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.live
}

// waitLive waits until the engine has the finished stream of a channel. It
// gets it a moment after FFmpeg has written the first pictures.
func (m *Manager) waitLive(ctx context.Context, id string, r *running) error {
	for !r.isLive() || !m.engine.pathReady(ctx, mainPath(id)) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	return nil
}

// input returns what is known about the channel's input and whether it is converted.
func (r *running) input() (*Program, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.info, r.converted
}

// hasAudio tells whether the channel's input has sound, as far as is known.
func (r *running) hasAudio() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.info != nil && r.info.audioIndex >= 0
}

func newManager(ctx context.Context, s *Store, e *Engine, dir string) *Manager {
	m := &Manager{ctx: ctx, store: s, engine: e, dir: dir, channels: map[string]*running{}}
	m.tr10.now = s.get
	return m
}

func (m *Manager) previewFile(id string) string { return filepath.Join(m.dir, id+".jpg") }

// apply starts, restarts and stops only what a change affects.
func (m *Manager) apply() {
	m.applyAll()
	m.tr10Tell()
	m.statusMu.Lock()
	m.lastStatus = nil
	m.statusMu.Unlock()
}

func (m *Manager) applyAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() != nil {
		return
	}
	if err := sounds.write(m.store); err != nil { // before a helper wants to read them
		calmLog.print("TR-10", err.Error())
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

// procs lists the programs of a channel, those that depend on the input first.
func (r *running) procs() []*proc {
	var list []*proc
	for _, p := range r.pushes {
		list = append(list, p)
	}
	for _, p := range []*proc{r.mcast, r.aes67, r.ndi, r.omt, r.tr10, r.ladderRTC[720], r.ladderRTC[480], r.ladder, r.rtc, r.ingest} {
		if p != nil {
			list = append(list, p)
		}
	}
	return list
}

// programs lists the programs of all channels.
func (m *Manager) programs() []*proc {
	m.mu.Lock()
	defer m.mu.Unlock()
	var list []*proc
	for _, r := range m.channels {
		list = append(list, r.procs()...)
	}
	return list
}

// restartAll gives every channel a fresh start. The programs that send a
// channel out end and start with its input.
func (m *Manager) restartAll(why string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.channels {
		if r.ingest != nil {
			r.ingest.restart(why)
		}
	}
}

func (m *Manager) stopChannel(id string, r *running) {
	for _, p := range r.procs() {
		p.cancel() // all at once: a program that hangs takes some seconds to end
	}
	for _, p := range r.procs() {
		p.stop()
	}
	os.Remove(m.previewFile(id))
	delete(m.channels, id)
}

func (m *Manager) stopAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.channels {
		for _, p := range r.procs() {
			p.cancel()
		}
	}
	for id, r := range m.channels {
		m.stopChannel(id, r)
	}
}

// needsStream tells whether a channel is streamed at all, or only previewed.
func needsStream(cfg Config, c Channel) bool {
	if c.Outputs.any() || c.Multicast.Video || c.Multicast.Audio && cfg.AES67 || c.TR10.any() && cfg.TR10.Enabled {
		return true
	}
	for _, p := range c.Pushes {
		if p.Enabled {
			return true
		}
	}
	return false
}

// ingestKey is everything that makes the program of a channel's input start anew when it changes.
func ingestKey(cfg Config, c Channel, avoidB bool) string {
	key := fmt.Sprint(c.URL, "|", c.Program, "|", c.Convert, "|", c.Height, "|", needsStream(cfg, c), "|", avoidB, "|", cfg.InputIP, "|", cfg.Encoder)
	if strings.HasPrefix(c.URL, ndiScheme) {
		key += "|" + cfg.NDIDiscovery // the receiver finds its source through the Discovery Server
	}
	if c.Buffers.Input > 0 {
		key += fmt.Sprint("|buffer ", c.Buffers.Input)
	}
	if c.URL == tr10Scheme {
		in := c.TR10In
		in.Data = TR10Receive{} // the sender receives it
		key += fmt.Sprintf("|%v|%+v|%s|%s", cfg.TR10.Enabled, in, tr10IP(cfg), cfg.TR10.SecondIP) + inputKeys(cfg, c, tr10Main)
	}
	return key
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
	key := ingestKey(cfg, c, avoidB)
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
				// Copied AAC from the engine loses the sound on the way (seen with SRT), so it is encoded again.
				return append([]string{"-map", "0", "-c:v", "copy", "-c:a", "aac", "-b:a", "160k"}, pushFormat(p.URL)...)
			}))
		}
	}
	m.applyMulticast(cfg, c, r)
	m.applyNDI(cfg, c, r)
	m.applyOMT(c, r)
	m.applyTR10(cfg, c, r)
	m.applyQualities(cfg, c, r)
}

// applyMulticast starts or stops the multicast senders of a channel.
func (m *Manager) applyMulticast(cfg Config, c Channel, r *running) {
	ttl := multicastTTL(cfg)
	vkey, akey := "", ""
	if c.Multicast.Video && c.Multicast.Group != "" {
		vkey = fmt.Sprint("ts|", c.Multicast.Group, "|", c.Multicast.Plain, "|", ttl, "|", cfg.MulticastIP, "|", c.Name)
	}
	if cfg.AES67 && c.Multicast.Audio && c.Multicast.AudioGroup != "" {
		akey = fmt.Sprint("aes67|", c.Multicast.AudioGroup, "|", ttl, "|", cfg.MulticastIP)
	}
	if r.mcast != nil && r.mcast.key != vkey {
		r.mcast.stop()
		r.mcast = nil
	}
	if r.mcast == nil && vkey != "" {
		format, dest := "rtp_mpegts", fmt.Sprintf("rtp://%s?ttl=%d&pkt_size=1328", c.Multicast.Group, ttl)
		if c.Multicast.Plain {
			format, dest = "mpegts", fmt.Sprintf("udp://%s?ttl=%d&pkt_size=1316", c.Multicast.Group, ttl)
		}
		if cfg.MulticastIP != "" {
			dest += "&localaddr=" + cfg.MulticastIP
		}
		spec := m.followSpec(c.ID, vkey, r, func() []string {
			// The names show up in decoders that read the MPEG-TS service list instead of SAP.
			return []string{"-map", "0", "-c:v", "copy", "-c:a", "aac", "-b:a", "160k",
				"-metadata", "service_name=" + c.Name, "-metadata", "service_provider=" + hostName(),
				"-f", format, dest}
		})
		spec.label = c.ID + " multicast"
		r.mcast = startProc(m.ctx, spec)
	}
	if r.aes67 != nil && r.aes67.key != akey {
		r.aes67.stop()
		r.aes67 = nil
	}
	if r.aes67 == nil && akey != "" {
		r.aes67 = startProc(m.ctx, m.aes67Spec(akey, c, cfg, r))
	}
}

// aes67Spec decodes the sound of a channel and hands it to the AES67 sender.
func (m *Manager) aes67Spec(key string, c Channel, cfg Config, r *running) procSpec {
	return procSpec{
		key:   key,
		label: c.ID + " AES67",
		command: func(ctx context.Context) (string, []string, error) {
			if err := m.waitLive(ctx, c.ID, r); err != nil {
				return "", nil, err
			}
			if !r.hasAudio() {
				return "", nil, errors.New("the channel has no sound")
			}
			return *ffmpegPath, []string{"-v", "error", "-nostdin", "-fflags", "nobuffer", "-analyzeduration", "1000000",
				"-rtsp_transport", "tcp", "-timeout", "8000000", "-i", m.engine.internalURL(mainPath(c.ID)),
				"-map", "0:a:0", "-vn", "-af", "aresample=async=1000", "-ar", "48000", "-ac", "2",
				"-c:a", "pcm_s24be", "-flush_packets", "1", "-f", "s24be", "pipe:1"}, nil
		},
		onStdout: func(rd io.Reader) string {
			if err := sendAES67(rd, c.Multicast.AudioGroup, cfg.MulticastIP, multicastTTL(cfg), nil); err != nil {
				return err.Error()
			}
			return ""
		},
		redact: m.engine.redact,
	}
}

// multicastRunning tells the SAP announcer which senders are running.
func (m *Manager) multicastRunning() map[string]bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	res := map[string]bool{}
	for id, r := range m.channels {
		if r.mcast != nil {
			res[id+"/video"], _ = r.mcast.status()
		}
		if r.aes67 != nil {
			res[id+"/audio"], _ = r.aes67.status()
		}
	}
	return res
}

// followSpec runs ffmpeg on the finished stream of a channel once it is live.
func (m *Manager) followSpec(id, key string, r *running, output func() []string) procSpec {
	return procSpec{
		key:   key,
		label: id + " output",
		command: func(ctx context.Context) (string, []string, error) {
			if err := m.waitLive(ctx, id, r); err != nil {
				return "", nil, err
			}
			args := []string{"-v", "error", "-nostdin", "-progress", "pipe:1", "-fflags", "nobuffer",
				"-analyzeduration", "1000000", "-rtsp_transport", "tcp", "-timeout", "8000000",
				"-i", m.engine.internalURL(mainPath(id))}
			return *ffmpegPath, append(args, output()...), nil
		},
		onStdout: func(rd io.Reader) string { return watchProgress(rd, stallTime, func() {}, nil) },
		redact: func(s string) string {
			// The key can hold a stream key, for example for YouTube.
			return m.engine.redact(strings.ReplaceAll(s, key, "the destination"))
		},
	}
}

// stallTime is how long a program may send no new picture before it is restarted.
const stallTime = 15 * time.Second

func (m *Manager) ingestSpec(key string, cfg Config, c Channel, r *running) procSpec {
	var began time.Time // set while a program converts on the graphics chip
	endPace := func() {}
	return procSpec{
		key:   key,
		label: c.ID + " input",
		command: func(ctx context.Context) (string, []string, error) {
			src := m.inputURL(c)
			key, pushed := pushedKey(cfg, c.URL)
			waiting := func() string {
				if strings.HasPrefix(c.URL, srtScheme) {
					return srtNet.why(c.URL)
				}
				return "waiting for an encoder to send to this channel"
			}
			if pushed {
				// Notice an encoder within half a second instead of probing again and again.
				for !m.engine.pathReady(ctx, pushPath(key)) {
					r.mu.Lock()
					r.problem = waiting()
					r.mu.Unlock()
					select {
					case <-ctx.Done():
						return "", nil, ctx.Err()
					case <-time.After(500 * time.Millisecond):
					}
				}
			}
			var list []Program
			var err error
			var receive []string // the helper's options for a TR-10 input
			if c.URL == tr10Scheme {
				var p Program
				if name := m.jxsSender(cfg); name != "" && c.TR10In.Video.jxs() {
					err = errJXSSent(name)
				} else {
					m.watchInput(cfg, c, tr10Main)
					p, receive, err = tr10Receive(ctx, cfg, c, func(e tr10Event) {
						if e.Event == "received_health" {
							m.tr10.health.report(inputPlace(c.ID, e.Kind), e, time.Now())
						}
					})
				}
				if err != nil {
					m.tr10.health.ended(inputPlaces(c.ID), err.Error(), time.Now())
				}
				list = []Program{p}
			} else {
				list, err = probe(ctx, src, cfg.InputIP)
			}
			if err != nil && pushed {
				err = errors.New(waiting())
			}
			var p Program
			if err == nil {
				p, err = pickProgram(list, c.Program)
			}
			if err == nil && p.Width == 0 {
				err = errors.New("the picture cannot be read, the channel may be encrypted")
			}
			// Not every switch restarts the input, and the encoder may have come
			// hours later: WebRTC can be on now, and it cannot show B-frames.
			c := c
			for _, now := range m.store.get().Channels {
				if now.ID == c.ID {
					c.Outputs = now.Outputs
				}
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
			r.converted = convert && needsStream(cfg, c)
			r.mu.Unlock()
			m.tr10Source(c.ID, p)
			if newB && c.Outputs.WebRTC {
				// The key depends on B-frames, so bring it up to date without a second restart.
				go m.apply()
				return "", nil, errors.New("starting")
			}
			cfg := cfg
			began = time.Time{}
			gpu, paused := convert && needsStream(cfg, c) && m.pickEncoder(cfg.Encoder) != "cpu", r.gpu.paused()
			r.gpu.setCPU(gpu && paused)
			if paused {
				cfg.Encoder = "cpu"
			} else if gpu {
				began = time.Now()
			}
			args := m.ingestArgs(cfg, c, src, p, convert)
			endPace()
			if c.hold() > 0 {
				var pacing context.Context
				pacing, endPace = context.WithCancel(ctx)
				if err := paceOutput(pacing, c, args); err != nil {
					return "", nil, err
				}
			}
			if receive != nil {
				m.watchInput(cfg, c, tr10Main)
				receive = append(append([]string{"receive"}, receive...), "--", *ffmpegPath)
				return *tr10BridgePath, append(receive, args...), nil
			}
			return ffmpegCommand(ctx, src, p.audioIndex >= 0, args)
		},
		onStdout: func(rd io.Reader) string {
			repaired := int64(0)
			return watchProgress(rd, stallTime, func() {
				r.mu.Lock()
				r.live = true
				r.mu.Unlock()
			}, func(line string) {
				var e tr10Event
				if json.Unmarshal([]byte(line), &e) != nil {
					return
				}
				if e.Event == "received_health" {
					m.tr10.health.report(inputPlace(c.ID, e.Kind), e, time.Now())
				} else if e.Event == "sound" {
					name, problem := e.soundKind()
					calmLog.print(c.ID+" TR-10 input", "the received AES3 stream carries "+name+" now")
					r.mu.Lock()
					r.sound = problem
					r.mu.Unlock()
				} else if e.Event == "received_paths" {
					r.received.note(c.ID+" TR-10 input", e, [2]bool{true, true})
				} else if e.Repaired > repaired { // the picture does not show it, so say that the network loses packets
					calmLog.print(c.ID+" TR-10 input", fmt.Sprintf("the network loses packets, the error correction repaired %d so far", e.Repaired))
					repaired = e.Repaired
				}
			})
		},
		onExit: func(detail string) {
			endPace()
			r.mu.Lock()
			r.live, r.sound = false, ""
			r.mu.Unlock()
			r.received.clear()
			m.tr10Lost(c.ID)
			m.tr10.health.ended(inputPlaces(c.ID), detail, time.Now())
			r.gpu.setCPU(false) // the next run may wait for its input for days
			if !began.IsZero() {
				r.gpu.result(time.Since(began), detail, c.ID+" input")
				began = time.Time{}
			}
		},
		redact: m.engine.redact,
	}
}

// needsConvert decides whether browsers can play the input as it is.
func needsConvert(c Channel, p Program) bool {
	if p.Video == "rawvideo" {
		return true // NDI, OMT and TR-10 arrive as raw pictures, which must be encoded whatever the setting
	}
	switch c.Convert {
	case "always":
		return true
	case "never":
		return false
	}
	return p.Video != "h264" || p.Interlaced || p.PixFmt != "yuv420p" ||
		(c.Outputs.WebRTC && p.BFrames) || (c.Height > 0 && p.Height > c.Height)
}

// inputURL is where FFmpeg reads a channel: a pushed channel from its engine path.
func (m *Manager) inputURL(c Channel) string {
	if key, ok := pushedKey(m.store.get(), c.URL); ok {
		return m.engine.internalURL(pushPath(key))
	}
	return withSRTWait(c.URL, c.Buffers.Input)
}

func (m *Manager) ingestArgs(cfg Config, c Channel, src string, p Program, convert bool) []string {
	stream := needsStream(cfg, c)
	encoder := ""
	if stream && convert {
		encoder = m.pickEncoder(cfg.Encoder)
	}
	args := []string{"-y", "-v", "error", "-nostdin", "-progress", "pipe:1", "-stats_period", "1"}
	gpu := gpuChain(encoder, p)
	if encoder == "vaapi" && !gpu {
		args = append(args, "-vaapi_device", vaapiDevice)
	}
	// Without this limit FFmpeg studies some streams for more than ten seconds.
	args = append(args, "-analyzeduration", "3000000", "-probesize", "10000000", "-fflags", "+genpts+discardcorrupt")
	if encoder == "" {
		// Only the preview needs decoding here, so key frames are enough.
		args = append(args, "-skip_frame", "nokey")
	}
	if gpu {
		args = append(args, hwInputArgs(encoder)...)
	}
	args = append(args, inputArgs(src, cfg.InputIP)...)

	if stream {
		args = append(args, "-map", mapVideo(p))
		if p.audioIndex >= 0 {
			args = append(args, "-map", mapAudio(p), "-c:a", "aac", "-b:a", "160k", "-ac", "2", "-ar", "48000",
				"-af", "aresample=async=1000")
		}
		video := p.Video
		if convert {
			video = "h264"
			args = append(args, videoArgs(encoder, p, c.Height)...)
		} else {
			args = append(args, "-c:v", "copy")
		}
		args = append(args, m.engine.publish(mainPath(c.ID), video)...)
	}
	preview := "select='isnan(prev_selected_t)+gte(t-prev_selected_t,2)',scale=480:270"
	if gpu {
		preview = "select='isnan(prev_selected_t)+gte(t-prev_selected_t,2)'," + gpuPreview(encoder)
	}
	if stream && (p.ndi || p.split) && p.audioIndex >= 0 {
		// FFmpeg stops reading an input whose output is ahead of the slowest
		// one, which is the preview. With picture and sound in separate inputs
		// the sound, and with it the finished stream, then came in bursts of
		// two seconds (measured). Two empty outputs that are always a minute
		// behind, further than the preview can be, keep both inputs going.
		// Without conversion only key pictures are decoded, so such an output
		// would hold up the sound until the next one. The preview then claims
		// to be a day ahead, and nothing waits for it.
		if !convert {
			preview += ",setpts=PTS+86400/TB"
		} else {
			args = append(args, "-map", mapVideo(p), "-vf", "setpts=PTS-60/TB", "-fps_mode", "passthrough", "-f", "null", "-",
				"-map", mapAudio(p), "-af", "asetpts=PTS-60/TB", "-f", "null", "-")
		}
	}
	return append(args, "-map", mapVideo(p), "-an",
		"-vf", preview,
		"-fps_mode", "vfr", "-c:v", "mjpeg", "-threads", "1", "-pix_fmt", "yuvj420p", "-q:v", "5",
		"-f", "image2", "-update", "1", "-atomic_writing", "1", m.previewFile(c.ID))
}

// gpuPreview brings a small picture from the GPU to the processor. The GPU
// must scale it first: Intel's driver refuses to hand over a picture it could
// not decode completely, which ended FFmpeg and with it the whole channel for
// every damaged picture from an encoder. A scaled copy is always complete.
func gpuPreview(encoder string) string {
	if encoder == "nvidia" {
		return "scale_cuda=w=480:h=270:format=nv12,hwdownload,format=nv12"
	}
	return "scale_vaapi=w=480:h=270:" + vaapiCopy + ",hwdownload,format=nv12"
}

const vaapiDevice = "/dev/dri/renderD128"

// Set once by detectEncoders before anything runs, then only read: which
// hardware encoder can also decode and filter which codec ("nvidia|h264").
var hwChains = map[string]bool{}

// gpuChain tells whether a conversion stays on the GPU from decoding to
// encoding: the pictures never travel to the processor, which then has a
// quarter of the work (1080i: 31 % of a core instead of 7 %). Only for
// formats the GPU decoded in the start-up test (8-bit 4:2:0); raw NDI
// pictures and everything else use the processor as before.
func gpuChain(encoder string, p Program) bool {
	return !p.ndi && p.PixFmt == "yuv420p" && hwChains[encoder+"|"+p.Video]
}

// rawChain tells whether the chip also takes over the colours and the size of
// raw pictures (NDI, OMT): 1080p60 then needs 0.5 instead of 1.3 processor
// cores (i3-7100U, measured). Interlaced ones stay with the processor.
func rawChain(encoder string, p Program) bool {
	return p.ndi && !p.Interlaced && encoder == "vaapi" && hwChains[encoder+"|"+p.PixFmt]
}

// hwInputArgs: FFmpeg's options before the input for a GPU chain. Intel
// chips (Quick Sync or VA-API) decode and filter through VA-API.
func hwInputArgs(encoder string) []string {
	if encoder == "nvidia" {
		return []string{"-hwaccel", "cuda", "-hwaccel_output_format", "cuda"}
	}
	return []string{"-hwaccel", "vaapi", "-hwaccel_device", vaapiDevice, "-hwaccel_output_format", "vaapi"}
}

// hwFilter is the picture filter of a GPU chain: deinterlace (when the
// input is interlaced) and scale, on the GPU.
func hwFilter(encoder, scale string, interlaced bool) string {
	switch encoder {
	case "nvidia":
		f := "scale_cuda=" + scale + ",setsar=1"
		if interlaced {
			f = "yadif_cuda=mode=send_frame:deint=interlaced," + f
		}
		return f
	}
	f := "scale_vaapi=" + scale + ":format=nv12,setsar=1"
	if interlaced {
		// rate=frame: one picture per frame like yadif's send_frame; auto=1 leaves progressive frames alone.
		f = "deinterlace_vaapi=rate=frame:auto=1," + f
	}
	if encoder == "intel" {
		// Quick Sync encodes VA-API pictures after mapping them, without a copy.
		f += ",hwmap=derive_device=qsv,format=qsv"
	}
	return f
}

func videoArgs(encoder string, p Program, maxHeight int) []string {
	return encodeArgs(encoder, p, maxHeight, 0)
}

// encodeArgs is for at most so many kbit/s at up to 30 pictures a second; 0: fits the picture.
func encodeArgs(encoder string, p Program, maxHeight, kbit int) []string {
	h := p.Height
	if maxHeight > 0 && maxHeight < h {
		h = maxHeight
	}
	h -= h % 2
	// dar keeps 16:9 SD channels, which are stored as 720x576, from looking squeezed.
	scale := fmt.Sprintf("w='trunc(%d*dar/2)*2':h=%d", h, h)
	filter := "scale=" + scale + ",setsar=1"
	if p.ndi { // raw pictures do not say their colours, and FFmpeg takes HD for SD when it converts RGB
		if c := p.colours(); p.rgb() {
			filter = "scale=" + scale + ":out_color_matrix=" + strings.TrimSuffix(c.matrix, "nc") + ":out_range=tv,setsar=1," + c.params()
		} else {
			filter = c.params() + "," + filter
		}
	}
	if p.Interlaced {
		filter = "yadif=mode=send_frame:deint=interlaced," + filter
		if p.ndi {
			// Raw pictures carry no field order; NDI and OMT send the upper field first.
			filter = "setfield=tff," + filter
		}
	}
	switch {
	case kbit > 0:
	case h > 1080:
		kbit = 14000
	case h > 720:
		kbit = 5000
	case h > 576:
		kbit = 3500
	default:
		kbit = 2000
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
		// p2 instead of p4 halves the encoder's work; at these bitrates the difference is hard to see.
		codec = []string{"-c:v", "h264_nvenc", "-preset", "p2", "-tune", "ll"}
	case "vaapi":
		pix = "nv12,hwupload"
		codec = []string{"-c:v", "h264_vaapi"}
	}
	fps := p.FPS
	if fps < 1 || fps > 120 {
		fps = 25
	}
	vf := filter + ",format=" + pix
	if gpuChain(encoder, p) {
		vf = hwFilter(encoder, scale, p.Interlaced)
	} else if rawChain(encoder, p) {
		vf = p.colours().params() + ",hwupload," + hwFilter(encoder, scale, false)
	}
	args := append([]string{"-vf", vf}, codec...)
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
		if waitAtMost(ctx, exec.CommandContext(ctx, *ffmpegPath, args...).Run) == nil {
			m.encoders = append(m.encoders, name)
		}
		cancel()
	}
	log.Printf("hardware encoders: %v", m.encoders)
	m.detectChains()
}

// detectChains tries each hardware encoder's GPU chain (decode, deinterlace,
// scale, encode, and the preview's copy back) on a short interlaced clip per
// codec, so a driver without, say, MPEG-2 decoding keeps the old way.
func (m *Manager) detectChains() {
	if len(m.encoders) == 0 {
		return
	}
	dir, err := os.MkdirTemp("", "chaintest")
	if err != nil {
		return
	}
	defer os.RemoveAll(dir)
	clips := map[string][]string{
		"h264":       {"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-flags", "+ildct+ilme"},
		"mpeg2video": {"-c:v", "mpeg2video", "-flags", "+ildct+ilme"},
	}
	var found []string
	for codec, enc := range clips {
		clip := filepath.Join(dir, codec+".ts")
		args := append([]string{"-v", "error", "-nostdin", "-f", "lavfi", "-i", "testsrc2=size=720x576:rate=50",
			"-vf", "interlace", "-t", "2"}, enc...)
		ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
		err := exec.CommandContext(ctx, *ffmpegPath, append(args, "-f", "mpegts", clip)...).Run()
		cancel()
		if err != nil {
			continue
		}
		for _, e := range m.encoders {
			hwChains[e+"|"+codec] = true // so videoArgs builds the chain for the test
			p := Program{Video: codec, PixFmt: "yuv420p", Width: 720, Height: 576, FPS: 25, Interlaced: true}
			args := append([]string{"-v", "error", "-nostdin"}, hwInputArgs(e)...)
			args = append(args, "-i", clip, "-map", "0:v:0")
			args = append(args, videoArgs(e, p, 0)...)
			args = append(args, "-f", "null", "-", "-map", "0:v:0", "-vf", gpuPreview(e), "-f", "null", "-")
			ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
			tail := &tailWriter{}
			cmd := exec.CommandContext(ctx, *ffmpegPath, args...)
			cmd.Stderr = tail
			err := waitAtMost(ctx, cmd.Run)
			cancel()
			if err != nil {
				delete(hwChains, e+"|"+codec)
				if msg := tail.last(); msg != "" {
					log.Printf("GPU chain %s for %s does not work, the processor decodes: %s", e, codec, msg)
				}
				continue
			}
			found = append(found, e+" "+codec)
		}
	}
	if slices.Contains(m.encoders, "vaapi") {
		hwChains["vaapi|uyvy422"] = true
		args := []string{"-v", "error", "-nostdin", "-vaapi_device", vaapiDevice, "-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=50,format=uyvy422", "-t", "1"}
		args = append(args, videoArgs("vaapi", Program{Video: "rawvideo", PixFmt: "uyvy422", Width: 1280, Height: 720, FPS: 50, ndi: true}, 0)...)
		ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
		if waitAtMost(ctx, exec.CommandContext(ctx, *ffmpegPath, append(args, "-f", "null", "-")...).Run) == nil {
			found = append(found, "vaapi raw")
		} else {
			delete(hwChains, "vaapi|uyvy422")
		}
		cancel()
	}
	slices.Sort(found)
	log.Printf("GPU chains (decode to encode on the GPU): %v", found)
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
	Sound     string            `json:"sound,omitempty"`  // why the channel is silent
	NoData    string            `json:"noData,omitempty"` // why its TR-10 output has no ancillary data
	Input     *Program          `json:"input"`
	Converted bool              `json:"converted"`
	Viewers   map[string]int    `json:"viewers"`
	Pushes    map[string]string `json:"pushes"`    // running, or the problem
	Multicast map[string]string `json:"multicast"` // video, audio: running, waiting or the problem
	NDI       string            `json:"ndi,omitempty"`
	OMT       string            `json:"omt,omitempty"`
	TR10      string            `json:"tr10,omitempty"`
	TR10Kbit  int               `json:"tr10Kbit,omitempty"`
	Ladder    string            `json:"ladder,omitempty"`    // the program for the smaller pictures
	Qualities []int             `json:"qualities,omitempty"` // heights the player can choose from
	// Of redundant TR-10 streams: how the two paths are doing.
	Sent     *PathStatus `json:"sentPaths,omitempty"`
	Received *PathStatus `json:"receivedPaths,omitempty"`
}

// status is asked for by every open administration and website, so the
// answer is worked out at most once a second.
func (m *Manager) status() map[string]Status {
	m.statusMu.Lock()
	defer m.statusMu.Unlock()
	if m.lastStatus == nil || time.Since(m.statusAt) > time.Second {
		m.lastStatus, m.statusAt = m.newStatus(), time.Now()
	}
	res := make(map[string]Status, len(m.lastStatus))
	for id, s := range m.lastStatus {
		s.Viewers = maps.Clone(s.Viewers) // the edges' viewers are added to it
		res[id] = s
	}
	return res
}

// outputState says "running", "waiting" (for the channel's picture) or what is wrong.
func outputState(p *proc, live bool) string {
	on, msg := p.status()
	switch {
	case on:
		return "running"
	case msg == "" || !live:
		return "waiting"
	}
	return msg
}

func (m *Manager) newStatus() map[string]Status {
	ctx, cancel := context.WithTimeout(m.ctx, 2*time.Second)
	defer cancel()
	viewers := m.engine.countViewers(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	res := map[string]Status{}
	var linked [2]bool
	channel := map[string]Channel{}
	if cfg := m.store.get(); tr10Second(cfg) != "" {
		linked = tr10Linked(cfg)
		for _, c := range cfg.Channels {
			channel[c.ID] = c
		}
	}
	for id, r := range m.channels {
		_, procErr := r.ingest.status()
		r.mu.Lock()
		s := Status{State: "starting", Problem: r.problem, Sound: r.sound, NoData: r.noData, Input: r.info, Converted: r.converted, Viewers: viewers[id], Qualities: slices.Clone(r.heights),
			Pushes: map[string]string{}, Multicast: map[string]string{}}
		for kind, n := range map[string]int{"ndi": r.receivers, "omt": r.omtReceivers} {
			if n > 0 {
				if s.Viewers == nil {
					s.Viewers = map[string]int{}
				}
				s.Viewers[kind] = n
			}
		}
		if r.live {
			s.State = "live"
		} else if r.problem != "" {
			s.State = "nosignal"
		} else if procErr != "" && procErr != "starting" {
			s.Problem = "the stream was interrupted, trying again"
		}
		r.mu.Unlock()
		live := s.State == "live"
		for pid, p := range r.pushes {
			s.Pushes[pid] = outputState(p, live)
		}
		for kind, p := range map[string]*proc{"video": r.mcast, "audio": r.aes67} {
			if p != nil {
				s.Multicast[kind] = outputState(p, live)
			}
		}
		if r.ndi != nil {
			s.NDI = outputState(r.ndi, live)
		}
		if r.omt != nil {
			s.OMT = outputState(r.omt, live)
		}
		if r.ladder != nil {
			s.Ladder = outputState(r.ladder, live)
		}
		if r.tr10 != nil {
			s.TR10 = outputState(r.tr10, live)
			out := m.tr10.output(channel[id])
			s.TR10Kbit = withFEC(m.tr10.kbit(id), out)
			s.Sent = r.sent.view(linked)
		}
		s.Received = r.received.view([2]bool{true, true})
		o, in := channel[id].TR10, channel[id].TR10In
		for _, kind := range o.kinds() {
			s.Sent.oneWay(*o.of(kind).pathOff)
			s.Received.oneWay(in.of(kind).PathOff)
		}
		res[id] = s
	}
	return res
}
