package main

import (
	"bufio"
	"context"
	"io"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// proc keeps one external program running until it is stopped.
type proc struct {
	key    string
	cancel context.CancelFunc
	done   chan struct{}

	mu      sync.Mutex
	running bool
	lastErr string
}

type procSpec struct {
	key   string
	label string // name in the log
	// command returns the program and its arguments. It may wait, and it runs again before each restart.
	command func(ctx context.Context) (string, []string, error)
	// onStdout reads the program's output. Returning ends the program.
	onStdout func(r io.Reader)
	onExit   func()
	redact   func(string) string
}

func (s procSpec) clean(text string) string {
	if s.redact == nil {
		return text
	}
	return s.redact(text)
}

func startProc(parent context.Context, spec procSpec) *proc {
	ctx, cancel := context.WithCancel(parent)
	p := &proc{key: spec.key, cancel: cancel, done: make(chan struct{})}
	go p.loop(ctx, spec)
	return p
}

func (p *proc) stop() {
	p.cancel()
	<-p.done
}

func (p *proc) status() (bool, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.running, p.lastErr
}

func (p *proc) lastError() string {
	_, err := p.status()
	return err
}

func (p *proc) set(running bool, err string) {
	p.mu.Lock()
	p.running, p.lastErr = running, err
	p.mu.Unlock()
}

func (p *proc) loop(ctx context.Context, spec procSpec) {
	defer close(p.done)
	wait := time.Second
	for ctx.Err() == nil {
		began := time.Now()
		msg := p.once(ctx, spec)
		if spec.onExit != nil {
			spec.onExit()
		}
		if ctx.Err() != nil {
			break
		}
		msg = spec.clean(msg)
		if _, old := p.status(); msg != old {
			log.Printf("%s: %s", spec.label, msg)
		}
		p.set(false, msg)
		if time.Since(began) > 30*time.Second {
			wait = time.Second
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		wait = min(wait*2, 5*time.Second)
	}
	p.set(false, "")
}

func (p *proc) once(ctx context.Context, spec procSpec) string {
	name, args, err := spec.command(ctx)
	if err != nil {
		return err.Error()
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(runCtx, name, args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 3 * time.Second
	tail := &tailWriter{}
	cmd.Stderr = tail
	var stdout io.ReadCloser
	if spec.onStdout != nil {
		if stdout, err = cmd.StdoutPipe(); err != nil {
			return err.Error()
		}
	}
	if err := cmd.Start(); err != nil {
		return err.Error()
	}
	p.set(true, p.lastError())
	if stdout != nil {
		spec.onStdout(stdout)
		cancel()
	}
	err = cmd.Wait()
	if t := tail.last(); t != "" {
		if os.Getenv("DEBUG") != "" {
			log.Printf("%s: full output:\n%s", spec.label, spec.clean(tail.all()))
		}
		return t
	}
	if err != nil {
		return err.Error()
	}
	return "stopped"
}

// tailWriter remembers the last lines a program printed.
type tailWriter struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailWriter) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, b...)
	if len(t.buf) > 4096 {
		t.buf = append([]byte{}, t.buf[len(t.buf)-4096:]...)
	}
	return len(b), nil
}

func (t *tailWriter) all() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

func (t *tailWriter) last() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	lines := strings.Split(strings.TrimSpace(string(t.buf)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// watchProgress reads ffmpeg's -progress output and returns when no new video
// arrives for the given time, which makes the caller restart ffmpeg.
func watchProgress(r io.Reader, stall time.Duration, onAdvance func()) {
	lines := make(chan string)
	quit := make(chan struct{})
	defer close(quit)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			select {
			case lines <- sc.Text():
			case <-quit:
				return
			}
		}
	}()
	timer := time.NewTimer(2 * stall) // starting takes longer
	defer timer.Stop()
	last := ""
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				return
			}
			k, v, _ := strings.Cut(l, "=")
			if k == "frame" && strings.TrimSpace(v) != "0" && v != last {
				last = v
				onAdvance()
				timer.Reset(stall)
			}
		case <-timer.C:
			return
		}
	}
}
