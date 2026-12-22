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
	"log"
	"os"
	"os/exec"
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
	ndiVersion = strings.TrimSpace(out)
	log.Printf("NDI: %s", ndiVersion)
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
	out, err := runBridge(ctx, "list", "3")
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
func (m *Manager) applyNDI(c Channel, r *running) {
	key := ""
	if c.Outputs.NDI && ndiVersion != "" {
		key = "ndi|" + ndiName(c)
	}
	if r.ndi != nil && r.ndi.key != key {
		r.ndi.stop()
		r.ndi = nil
	}
	if r.ndi == nil && key != "" {
		r.ndi = startProc(m.ctx, m.ndiSpec(key, c, r))
	}
}

// ndiSpec: the helper starts FFmpeg, which decodes the channel into raw
// picture (4:2:2, progressive) and sound for it.
func (m *Manager) ndiSpec(key string, c Channel, r *running) procSpec {
	return procSpec{
		key:   key,
		label: c.ID + " NDI",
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
			args := []string{"send", "--name", ndiName(c), "--",
				*ffmpegPath, "-v", "error", "-nostdin", "-fflags", "nobuffer", "-analyzeduration", "1000000",
				"-rtsp_transport", "tcp", "-timeout", "8000000", "-i", m.engine.internalURL(mainPath(c.ID)),
				"-map", "0:v:0", "-vf", "bwdif=mode=send_frame:deint=interlaced,format=yuv422p", "-f", "yuv4mpegpipe", "pipe:3"}
			// A channel without sound sends only the picture; the helper then
			// waits on the sound pipe until FFmpeg ends.
			if r.hasAudio() {
				args = append(args, "-map", "0:a:0", "-ac", "2", "-ar", "48000", "-c:a", "pcm_f32le", "-f", "f32le", "pipe:4")
			}
			return *ndiBridgePath, args, nil
		},
		redact: m.engine.redact,
	}
}
