package main

// NDI output. The NDI library is proprietary, so it is not part of this
// program: the helper tools/ndi-send, built with the NDI SDK, loads the NDI
// runtime (libndi.so.6) and sends one channel. This program starts one
// helper per channel with NDI switched on, like it starts FFmpeg. Without the
// helper or the runtime the NDI switch stays off and says why.

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"log"
	"os/exec"
	"strings"
	"time"
)

var ndiSendPath = flag.String("ndi-send", "ndi-send", "NDI helper program (tools/ndi-send), for the NDI output")

// detectNDI asks the helper whether NDI can be used here.
func (m *Manager) detectNDI() {
	ctx, cancel := context.WithTimeout(m.ctx, 10*time.Second)
	defer cancel()
	path, err := exec.LookPath(*ndiSendPath)
	if err != nil {
		m.ndiProblem = "NDI needs the ndi-send helper and the NDI runtime, see the README"
		log.Printf("NDI: %v", err)
		return
	}
	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(ctx, path, "--check")
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		m.ndiProblem = strings.TrimSpace(errOut.String())
		if m.ndiProblem == "" {
			m.ndiProblem = err.Error()
		}
		log.Printf("NDI: %s", m.ndiProblem)
		return
	}
	m.ndiVersion = strings.TrimSpace(out.String())
	log.Printf("NDI: %s", m.ndiVersion)
}

// ndiName is how the channel appears in NDI receivers; NDI puts the machine name in front.
func ndiName(c Channel) string { return c.Name }

// applyNDI starts or stops the NDI sender of a channel.
func (m *Manager) applyNDI(c Channel, r *running) {
	key := ""
	if c.Outputs.NDI && m.ndiVersion != "" {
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
			args := []string{"--name", ndiName(c), "--",
				*ffmpegPath, "-v", "error", "-nostdin", "-fflags", "nobuffer", "-analyzeduration", "1000000",
				"-rtsp_transport", "tcp", "-timeout", "8000000", "-i", m.engine.internalURL(mainPath(c.ID)),
				"-map", "0:v:0", "-vf", "bwdif=mode=send_frame:deint=interlaced,format=yuv422p", "-f", "yuv4mpegpipe", "pipe:3"}
			// A channel without sound sends only the picture; the helper then
			// waits on the sound pipe until FFmpeg ends.
			if r.hasAudio() {
				args = append(args, "-map", "0:a:0", "-ac", "2", "-ar", "48000", "-c:a", "pcm_f32le", "-f", "f32le", "pipe:4")
			}
			return *ndiSendPath, args, nil
		},
		redact: m.engine.redact,
	}
}
