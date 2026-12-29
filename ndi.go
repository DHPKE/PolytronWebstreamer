package main

// NDI inputs and outputs. The NDI library is proprietary, so it is not part
// of this program: the helper tools/ndi-bridge, built with the NDI SDK, loads
// the NDI runtime (libndi.so.6). It lists and studies sources, receives a
// source into FFmpeg, and sends a channel out of FFmpeg. This program starts
// it like it starts FFmpeg. Without the helper or the runtime NDI inputs and
// the NDI switch say why they cannot work.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

var ndiBridgePath = flag.String("ndi", "ndi-bridge", "NDI helper program (tools/ndi-bridge), for NDI inputs and outputs")

const (
	ndiScheme = "ndi://" // an input from the NDI source after it, for example "ndi://STUDIO (Camera 1)"
	ndiInput  = "@NDI_INPUT@"
)

// Set once by detectNDI before anything runs, then only read.
var ndiVersion, ndiProblem string

// ndiOnDemand tells whether the installed helper runs FFmpeg only while
// somebody receives, and reports its receivers. Helpers built before
// December 2026 do neither.
var ndiOnDemand bool

// ndiConfigDir holds the ndi-config.v1.json this server writes for the NDI
// library; NDI_CONFIG_DIR points every helper to it, so the server's own
// settings apply instead of whatever is in $HOME/.ndi.
var ndiConfigDir string

// setupNDIConfig chooses the folder for the NDI settings and writes them.
func setupNDIConfig(dataDir string, cfg Config) error {
	dir, err := filepath.Abs(filepath.Join(dataDir, "ndi"))
	if err != nil {
		return err
	}
	ndiConfigDir = dir
	if err := os.Setenv("NDI_CONFIG_DIR", dir); err != nil {
		return err
	}
	return writeNDIConfig(cfg)
}

// writeNDIConfig writes the NDI library's settings: the Discovery Servers.
// With one, NDI senders announce themselves only there, not over mDNS;
// finders and receivers use both.
func writeNDIConfig(cfg Config) error {
	if ndiConfigDir == "" {
		return nil
	}
	ndi := map[string]any{}
	if cfg.NDIDiscovery != "" {
		ndi["networks"] = map[string]string{"discovery": cfg.NDIDiscovery}
	}
	data, err := json.MarshalIndent(map[string]any{"ndi": ndi}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(ndiConfigDir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(ndiConfigDir, "ndi-config.v1.json"), data, 0o644)
}

// normalizeNDIDiscovery checks a comma-separated list of Discovery Servers,
// each a name or IPv4 address with an optional port (NDI's default is 5959).
func normalizeNDIDiscovery(s string) (string, error) {
	var list []string
	for _, item := range strings.Split(s, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		host, port := item, ""
		if h, p, err := net.SplitHostPort(item); err == nil {
			host, port = h, p
		}
		if strings.Contains(item, "/") || !hostPattern.MatchString(host) {
			return "", fmt.Errorf("%q is not a server name or address; enter for example 10.1.1.10 or 10.1.1.10:5959", item)
		}
		if port != "" {
			if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
				return "", fmt.Errorf("%q has no valid port", item)
			}
		}
		list = append(list, item)
	}
	if len(list) > 8 {
		return "", errors.New("enter at most 8 NDI Discovery Servers")
	}
	return strings.Join(list, ","), nil
}

// detectNDI asks the helper whether NDI can be used here.
func detectNDI(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := runBridge(ctx, "check")
	if err != nil {
		ndiProblem = err.Error()
		log.Printf("NDI: %s", ndiProblem)
		return
	}
	version, bridge, _ := strings.Cut(strings.TrimSpace(out), "\n")
	ndiVersion, ndiOnDemand = strings.TrimSpace(version), strings.HasPrefix(bridge, "ndi-bridge ")
	log.Printf("NDI: %s", ndiVersion)
	if !ndiOnDemand {
		log.Print("NDI: the ndi-bridge helper is old and converts even when nobody receives; build it again, see the README")
	}
}

func ndiReady() error {
	if ndiVersion == "" {
		if ndiProblem == "" {
			return errors.New("NDI is not installed")
		}
		return errors.New(ndiProblem)
	}
	return nil
}

// runBridge runs a short helper command and returns what it printed, or its
// last line of errors.
func runBridge(ctx context.Context, args ...string) (string, error) {
	path, err := exec.LookPath(*ndiBridgePath)
	if err != nil {
		return "", errors.New("NDI needs the ndi-bridge helper and the NDI runtime, see the README")
	}
	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stdout, cmd.Stderr = &out, &errOut
	cmd.WaitDelay = 3 * time.Second
	if err := cmd.Run(); err != nil {
		lines := strings.Split(strings.TrimSpace(errOut.String()), "\n")
		if msg := strings.TrimSpace(lines[len(lines)-1]); msg != "" {
			return "", errors.New(msg)
		}
		return "", err
	}
	return out.String(), nil
}

// ndiSources lists the NDI sources on the network.
func ndiSources(ctx context.Context) ([]string, error) {
	if err := ndiReady(); err != nil {
		return nil, err
	}
	out, err := runBridge(ctx, "list", "5")
	if err != nil {
		return nil, err
	}
	var list []string
	for _, s := range strings.Split(out, "\n") {
		if s = strings.TrimSpace(s); s != "" {
			list = append(list, s)
		}
	}
	return list, nil
}

// ndiProbe describes an NDI source like probe describes a stream.
func ndiProbe(ctx context.Context, source string) ([]Program, error) {
	if err := ndiReady(); err != nil {
		return nil, err
	}
	out, err := runBridge(ctx, "probe", source)
	if err != nil {
		if strings.Contains(err.Error(), "no signal") {
			return nil, errors.New("no signal")
		}
		return nil, err
	}
	var q struct {
		Width, Height, RateN, RateD int
		Interlaced, Alpha, Audio    bool
	}
	if err := json.Unmarshal([]byte(out), &q); err != nil || q.RateD == 0 {
		return nil, errors.New("the NDI source could not be read")
	}
	p := Program{Name: ndiShortName(source), Video: "rawvideo", Width: q.Width, Height: q.Height,
		FPS: float64(q.RateN) / float64(q.RateD), Interlaced: q.Interlaced, PixFmt: "uyvy422",
		videoIndex: 0, audioIndex: -1, ndi: true}
	if q.Alpha {
		p.PixFmt = "bgra"
	}
	if q.Audio {
		p.Audio, p.audioIndex = "pcm_f32le", 1
	}
	return []Program{p}, nil
}

// ndiShortName is the part of "MACHINE (Name)" that names the source itself.
func ndiShortName(source string) string {
	if i := strings.Index(source, " ("); i >= 0 && strings.HasSuffix(source, ")") {
		return source[i+2 : len(source)-1]
	}
	return source
}

// ffmpegCommand runs FFmpeg for an input: an NDI source through the helper,
// which puts its picture and sound where the arguments say ndiInput.
func ffmpegCommand(src string, audio bool, args []string) (string, []string) {
	source, ok := strings.CutPrefix(src, ndiScheme)
	if !ok {
		return *ffmpegPath, args
	}
	b := []string{"receive", "--source", source}
	if audio {
		b = append(b, "--audio")
	}
	return *ndiBridgePath, append(append(b, "--", *ffmpegPath), args...)
}

// ndiName is how the channel appears in NDI receivers; NDI puts the machine name in front.
func ndiName(c Channel) string { return c.Name }

// ndiLoop refuses a channel that would receive its own NDI output.
func ndiLoop(c Channel) error {
	source, ok := strings.CutPrefix(c.URL, ndiScheme)
	if !ok || !c.Outputs.NDI {
		return nil
	}
	machine, _, _ := strings.Cut(source, " (")
	host, _ := os.Hostname()
	if ndiShortName(source) == ndiName(c) && strings.EqualFold(machine, host) {
		return errors.New(c.Name + " cannot receive its own NDI output")
	}
	return nil
}

// applyNDI starts or stops the NDI sender of a channel.
func (m *Manager) applyNDI(cfg Config, c Channel, r *running) {
	key := ""
	if c.Outputs.NDI && ndiVersion != "" {
		key = "ndi|" + ndiName(c) + "|" + cfg.NDIDiscovery // a new Discovery Server needs a new sender
	}
	if r.ndi != nil && r.ndi.key != key {
		r.ndi.stop()
		r.ndi = nil
	}
	if r.ndi == nil && key != "" {
		r.ndi = startProc(m.ctx, m.ndiSpec(key, c, r))
	}
}

// ndiPictureArgs gives the FFmpeg options before the input and the picture
// filter for an NDI sender. The helper sends progressive 4:2:0 as NDI's I420
// without repacking it. live/<id> is H.264 4:2:0 and progressive unless the
// channel passes its input through, so only then can it need deinterlacing.
// Above 1080p30 the GPU decodes (hw: the encoder whose GPU chain works for
// H.264, or ""): for 1080p60 that is a third of the processor time, but each
// such FFmpeg holds about 200 MB for CUDA, which smaller channels do not
// repay. Otherwise two threads are enough and keep the memory small (85 MB
// for 1080p60).
func ndiPictureArgs(hw string, info *Program, converted bool) ([]string, string) {
	interlaced := info != nil && info.Interlaced && !converted
	plain := converted || (info != nil && info.Video == "h264" && info.PixFmt == "yuv420p")
	heavy := info != nil && float64(info.Width*info.Height)*info.FPS > 1920*1080*30
	switch {
	case interlaced:
		return []string{"-threads", "2"}, "bwdif=mode=send_frame:deint=interlaced,format=yuv420p"
	case hw == "nvidia" && plain && heavy:
		return hwInputArgs(hw), "scale_cuda=format=yuv420p,hwdownload,format=yuv420p"
	case hw != "" && plain && heavy:
		// The copy scale_vaapi makes can always be fetched, see gpuPreview. It
		// only makes one when it has something to change, here the range.
		return hwInputArgs(hw), "scale_vaapi=format=nv12:out_range=tv,hwdownload,format=nv12,format=yuv420p"
	}
	return []string{"-threads", "2"}, "format=yuv420p"
}

// ndiSpec: the helper starts FFmpeg, which decodes the channel into raw
// picture (4:2:0, progressive) and sound for it.
func (m *Manager) ndiSpec(key string, c Channel, r *running) procSpec {
	gpu := false        // FFmpeg decodes on the graphics chip
	var began time.Time // set while it does
	var alone time.Time // since when nobody receives
	return procSpec{
		key:   key,
		label: c.ID + " NDI",
		floor: 1024 * mb, // FFmpeg comes and goes with the receivers
		command: func(ctx context.Context) (string, []string, error) {
			for !r.isLive() {
				select {
				case <-ctx.Done():
					return "", nil, ctx.Err()
				case <-time.After(300 * time.Millisecond):
				}
			}
			if *ffmpegPath == "" {
				return "", nil, errors.New("no FFmpeg")
			}
			info, converted := r.input()
			hw := m.pickEncoder(m.store.get().Encoder)
			if !hwChains[hw+"|h264"] {
				hw = ""
			}
			before, filter := ndiPictureArgs(hw, info, converted)
			gpu = before[0] == "-hwaccel"
			paused := r.gpu.paused() || r.ndiGPU.paused()
			r.ndiGPU.setCPU(gpu && paused)
			if gpu && paused {
				gpu = false
				before, filter = ndiPictureArgs("", info, converted)
			}
			began, alone = time.Time{}, time.Time{}
			if gpu && !ndiOnDemand {
				began = time.Now()
			}
			args := []string{"send", "--name", ndiName(c)}
			if ndiOnDemand {
				args = append(args, "--on-demand")
			}
			args = append(args, "--", *ffmpegPath, "-v", "error", "-nostdin", "-fflags", "nobuffer", "-analyzeduration", "1000000")
			args = append(args, before...)
			args = append(args, "-rtsp_transport", "tcp", "-timeout", "8000000", "-i", m.engine.internalURL(mainPath(c.ID)),
				"-map", "0:v:0", "-vf", filter, "-f", "yuv4mpegpipe", "pipe:3")
			// A channel without sound sends only the picture; the helper then
			// waits on the sound pipe until FFmpeg ends.
			if r.hasAudio() {
				// Without aresample a repeated timestamp ends FFmpeg.
				args = append(args, "-map", "0:a:0", "-af", "aresample=async=1000", "-ac", "2", "-ar", "48000", "-c:a", "pcm_f32le", "-f", "f32le", "pipe:4")
			}
			return *ndiBridgePath, args, nil
		},
		onStdout: func(rd io.Reader) string {
			return watchNDI(rd, ndiOnDemand, r.isLive, func(n int) {
				switch {
				case n > 0:
					if alone = (time.Time{}); gpu && began.IsZero() {
						began = time.Now() // the first receiver starts FFmpeg
					}
				case alone.IsZero():
					alone = time.Now()
				case !began.IsZero() && time.Since(alone) > 35*time.Second:
					// The helper has ended FFmpeg and waits for the next receiver.
					r.ndiGPU.result(alone.Sub(began), "", c.ID+" NDI")
					began = time.Time{}
				}
				r.setReceivers(n)
			})
		},
		onExit: func(detail string) {
			r.setReceivers(0)
			r.ndiGPU.setCPU(false)
			if !began.IsZero() {
				r.ndiGPU.result(time.Since(began), detail, c.ID+" NDI")
				began = time.Time{}
			}
		},
		redact: m.engine.redact,
	}
}

// watchNDI reads the helper's "receivers N" lines. It returns when the helper
// ended (""), hangs, or the channel stopped: the next start then fits the new input.
func watchNDI(rd io.Reader, reports bool, live func() bool, receivers func(int)) string {
	lines, stop := readLines(rd)
	defer stop()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	heard, lost := time.Now(), 0
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				return ""
			}
			if n, err := strconv.Atoi(strings.TrimPrefix(l, "receivers ")); err == nil {
				heard = time.Now()
				receivers(n)
			}
		case <-tick.C:
			if reports && time.Since(heard) > 30*time.Second {
				return "the NDI helper does not answer"
			}
			if live() {
				lost = 0
			} else if lost++; lost >= 3 {
				return "the channel stopped"
			}
		}
	}
}

func (r *running) setReceivers(n int) {
	r.mu.Lock()
	r.receivers = n
	r.mu.Unlock()
}
