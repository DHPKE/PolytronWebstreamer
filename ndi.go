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
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

// ndiNested: the helper can receive for an FFmpeg that hands its pictures to
// tr10-bridge (version 3).
var ndiNested bool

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
	number, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(bridge, "ndi-bridge ")))
	ndiNested = number >= 3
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
	return runHelper(ctx, *ndiBridgePath, "NDI needs the ndi-bridge helper and the NDI runtime, see the README", args...)
}

func runHelper(ctx context.Context, program, missing string, args ...string) (string, error) {
	path, err := exec.LookPath(program)
	if err != nil {
		return "", errors.New(missing)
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

// ffmpegCommand runs FFmpeg for an input: an NDI or OMT source through its
// helper, which puts picture and sound where the arguments say ndiInput or omtInput.
func ffmpegCommand(ctx context.Context, src string, audio bool, args []string) (string, []string, error) {
	path := *ndiBridgePath
	source, ok := strings.CutPrefix(src, ndiScheme)
	if omt, is := strings.CutPrefix(src, omtScheme); is {
		addr, err := omtNet.resolve(ctx, omt)
		if err != nil {
			return "", nil, err
		}
		path, source = *omtBridgePath, addr
	} else if !ok {
		return *ffmpegPath, args, nil
	}
	b := []string{"receive", "--source", source}
	if audio {
		b = append(b, "--audio")
	}
	return path, append(append(b, "--", *ffmpegPath), args...), nil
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
		s := rawSender{kind: "NDI", path: *ndiBridgePath, args: []string{"send", "--name", ndiName(c)}, onDemand: ndiOnDemand,
			gpu: &r.ndiGPU, receivers: &r.receivers}
		if ndiOnDemand {
			s.args = append(s.args, "--on-demand")
		}
		r.ndi = startProc(m.ctx, m.rawSpec(key, c, r, s))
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
		return hwInputArgs(hw), "scale_vaapi=" + vaapiCopy + ",hwdownload,format=nv12,format=yuv420p"
	}
	return []string{"-threads", "2"}, "format=yuv420p"
}

// vaapiCopy makes scale_vaapi write new pictures even when size and format stay
// the same: otherwise it hands on the decoder's own, and fetching a damaged one
// of those ends FFmpeg (see gpuPreview).
const vaapiCopy = "format=nv12:out_range=tv"

// rawSender is a helper that sends raw pictures and sound: NDI or OMT.
type rawSender struct {
	kind      string
	path      string
	args      []string
	onDemand  bool // FFmpeg runs only while somebody receives
	steady    bool // the helper takes the time from the number of pictures and samples
	gpu       *gpuGuard
	receivers *int      // under running.mu
	port      func(int) // told where the helper offers the channel, 0 when it ended
}

// frameRate is a picture rate as a fraction: a usual one, or the exact one.
func frameRate(fps float64) (n, d int) {
	for _, r := range tr10Rates {
		if math.Abs(float64(r[0])/float64(r[1])-fps) < 0.004*fps/10 {
			return r[0], r[1]
		}
	}
	if fps < 1 || fps > 240 {
		return 25, 1
	}
	return int(math.Round(fps * 1000)), 1000
}

// rawSpec: the helper starts FFmpeg, which decodes the channel into raw
// picture (4:2:0, progressive) and sound for it.
func (m *Manager) rawSpec(key string, c Channel, r *running, s rawSender) procSpec {
	gpu := false        // FFmpeg decodes on the graphics chip
	var began time.Time // set while it does
	var alone time.Time // since when nobody receives
	return procSpec{
		key:   key,
		label: c.ID + " " + s.kind,
		floor: 1024 * mb, // FFmpeg comes and goes with the receivers
		command: func(ctx context.Context) (string, []string, error) {
			if err := m.waitLive(ctx, c.ID, r); err != nil {
				return "", nil, err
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
			paused := r.gpu.paused() || s.gpu.paused()
			s.gpu.setCPU(gpu && paused)
			if gpu && paused {
				gpu = false
				before, filter = ndiPictureArgs("", info, converted)
			}
			began, alone = time.Time{}, time.Time{}
			if gpu && !s.onDemand {
				began = time.Now()
			}
			resample := "aresample=async=1000"
			if s.steady {
				fps := 0.0
				if info != nil {
					fps = info.FPS
				}
				n, d := frameRate(fps)
				filter += fmt.Sprintf(",fps=%d/%d:start_time=0", n, d)
				resample += ":first_pts=0"
			}
			args := append(slices.Clone(s.args), "--", *ffmpegPath, "-v", "error", "-nostdin", "-fflags", "nobuffer", "-analyzeduration", "1000000")
			args = append(args, before...)
			args = append(args, "-rtsp_transport", "tcp", "-timeout", "8000000", "-i", m.engine.internalURL(mainPath(c.ID)),
				"-map", "0:v:0", "-vf", filter, "-f", "yuv4mpegpipe", "pipe:3")
			// A channel without sound sends only the picture; the helper then
			// waits on the sound pipe until FFmpeg ends.
			if r.hasAudio() {
				// Without aresample a repeated timestamp ends FFmpeg.
				args = append(args, "-map", "0:a:0", "-af", resample, "-ac", "2", "-ar", "48000", "-c:a", "pcm_f32le", "-f", "f32le", "pipe:4")
			}
			return s.path, args, nil
		},
		onStdout: func(rd io.Reader) string {
			return watchRaw(rd, s, r.isLive, func(n int) {
				switch {
				case n > 0:
					if alone = (time.Time{}); gpu && began.IsZero() {
						began = time.Now() // the first receiver starts FFmpeg
					}
				case alone.IsZero():
					alone = time.Now()
				case !began.IsZero() && time.Since(alone) > 35*time.Second:
					// The helper has ended FFmpeg and waits for the next receiver.
					s.gpu.result(alone.Sub(began), "", c.ID+" "+s.kind)
					began = time.Time{}
				}
				r.setReceivers(s.receivers, n)
			})
		},
		onExit: func(detail string) {
			r.setReceivers(s.receivers, 0)
			if s.port != nil {
				s.port(0)
			}
			s.gpu.setCPU(false)
			if !began.IsZero() {
				s.gpu.result(time.Since(began), detail, c.ID+" "+s.kind)
				began = time.Time{}
			}
		},
		redact: m.engine.redact,
	}
}

// watchRaw reads the helper's "receivers N" and "port N" lines. It returns when the helper
// ended (""), hangs, or the channel stopped: the next start then fits the new input.
func watchRaw(rd io.Reader, s rawSender, live func() bool, receivers func(int)) string {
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
			} else if n, err := strconv.Atoi(strings.TrimPrefix(l, "port ")); err == nil && s.port != nil {
				s.port(n)
			}
		case <-tick.C:
			if s.onDemand && time.Since(heard) > 30*time.Second {
				return "the " + s.kind + " helper does not answer"
			}
			if live() {
				lost = 0
			} else if lost++; lost >= 3 {
				return "the channel stopped"
			}
		}
	}
}

func (r *running) setReceivers(which *int, n int) {
	r.mu.Lock()
	*which = n
	r.mu.Unlock()
}
