package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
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
	floor  int64 // see procSpec
	cancel context.CancelFunc
	done   chan struct{}

	mu      sync.Mutex
	running bool
	lastErr string
	pid     int
	started time.Time          // of the running program
	end     context.CancelFunc // ends this run, not the proc
	why     string             // set by restart
	memory  int64              // of the running program once it has settled, see care.go
}

type procSpec struct {
	key   string
	label string // name in the log
	// command returns the program and its arguments. It may wait, and it runs again before each restart.
	command func(ctx context.Context) (string, []string, error)
	// onStdout reads the program's output. Returning ends the program; the
	// text says why, and is empty when the program itself ended.
	onStdout func(r io.Reader) string
	// onExit learns why the program ended, with all it printed in the last
	// seconds, or gets nothing when the server ended it.
	onExit func(detail string)
	redact func(string) string
	// floor is how much memory the program may always use, because its need
	// changes while it runs.
	floor int64
}

// healthyRun is how long a program must run for its end to be news.
const healthyRun = 30 * time.Second

func (s procSpec) clean(text string) string {
	if s.redact == nil {
		return text
	}
	return s.redact(text)
}

func startProc(parent context.Context, spec procSpec) *proc {
	ctx, cancel := context.WithCancel(parent)
	p := &proc{key: spec.key, floor: spec.floor, cancel: cancel, done: make(chan struct{})}
	go p.loop(ctx, spec)
	return p
}

func (p *proc) stop() {
	p.cancel()
	<-p.done
}

// restart ends the running program; it starts again after a second.
func (p *proc) restart(why string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.end != nil && p.why == "" {
		p.why = why
		p.end()
	}
}

func (p *proc) status() (bool, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.running, p.lastErr
}

// age is how long the program has been running, 0 when it is not.
func (p *proc) age() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.running {
		return 0
	}
	return time.Since(p.started)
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
		runCtx, end := context.WithCancel(ctx)
		p.mu.Lock()
		p.end, p.why, p.started, p.pid, p.memory = end, "", time.Time{}, 0, 0
		p.mu.Unlock()
		msg, detail, full := p.once(runCtx, spec)
		end()
		p.mu.Lock()
		why, healthy := p.why, !p.started.IsZero() && time.Since(p.started) > healthyRun
		p.end, p.pid = nil, 0
		p.mu.Unlock()
		if spec.onExit != nil {
			if ctx.Err() != nil || why != "" {
				spec.onExit("")
			} else {
				spec.onExit(spec.clean(full))
			}
		}
		if ctx.Err() != nil {
			break
		}
		msg, detail = spec.clean(msg), spec.clean(detail)
		switch {
		case why != "":
			log.Printf("%s: restarting, %s", spec.label, why)
			msg = ""
		case healthy:
			log.Printf("%s: %s", spec.label, detail)
		default:
			calmLog.print(spec.label, detail)
		}
		p.set(false, msg)
		if healthy || why != "" {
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

// once runs the program until it ends and returns why it ended: in one line
// for the interface, in a few for the log, and in full.
func (p *proc) once(ctx context.Context, spec procSpec) (msg, detail, full string) {
	name, args, err := spec.command(ctx)
	if err != nil {
		return err.Error(), err.Error(), err.Error()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 3 * time.Second
	tail := &tailWriter{}
	cmd.Stderr = tail
	var stdout io.ReadCloser
	if spec.onStdout != nil {
		if stdout, err = cmd.StdoutPipe(); err != nil {
			return err.Error(), err.Error(), err.Error()
		}
	}
	if err := cmd.Start(); err != nil {
		return err.Error(), err.Error(), err.Error()
	}
	p.mu.Lock()
	p.running, p.started, p.pid = true, time.Now(), cmd.Process.Pid
	p.mu.Unlock()
	reason := ""
	if stdout != nil {
		if reason = spec.onStdout(stdout); reason != "" {
			cancel()
		} else {
			// The program closed its output, so it is about to end by itself.
			t := time.AfterFunc(2*time.Second, cancel)
			defer t.Stop()
		}
	}
	err = waitAtMost(ctx, cmd.Wait)
	if os.Getenv("DEBUG") != "" {
		log.Printf("%s: full output:\n%s", spec.label, spec.clean(tail.all()))
	}
	ended := "the program ended"
	if err != nil && !errors.Is(err, context.Canceled) {
		ended = err.Error()
	}
	if reason != "" {
		ended = reason
	}
	lines := tail.final()
	switch {
	case len(lines) == 0:
		return ended, ended, ended
	case reason != "":
		msg = reason
	default:
		msg = lines[len(lines)-1]
	}
	full = ended + ": " + strings.Join(lines, " | ")
	if len(lines) > 6 {
		lines = append(append(lines[:3:3], "…"), lines[len(lines)-3:]...)
	}
	return msg, ended + ": " + strings.Join(lines, " | "), full
}

var errStuck = errors.New("the program does not end, it hangs in a driver; going on without it")

// waitAtMost waits for a program that ctx ends. Not even the system can end
// one that hangs in the driver of a graphics chip: it is left behind, so that
// the channel goes on with a new one, after some tries on the processor.
func waitAtMost(ctx context.Context, wait func() error) error {
	done := make(chan error, 1)
	go func() { done <- wait() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	select {
	case err := <-done:
		return err
	case <-time.After(stuckAfter):
		return errStuck
	}
}

var stuckAfter = 15 * time.Second // WaitDelay is over long before

// tailWriter remembers the last lines a program printed, and when.
type tailWriter struct {
	mu    sync.Mutex
	lines []tailLine
	part  string // of a line that is not finished
}

type tailLine struct {
	at   time.Time
	text string
}

const (
	tailLines    = 60
	tailLineSize = 1000
	// What a program printed this long before its end tells why it ended.
	// Older lines are about something it survived.
	tailFinal = 5 * time.Second
)

func (t *tailWriter) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	parts := strings.Split(t.part+string(b), "\n")
	for _, l := range parts[:len(parts)-1] {
		t.addLocked(l)
	}
	t.part = parts[len(parts)-1]
	if len(t.part) > tailLineSize {
		t.addLocked(t.part)
		t.part = ""
	}
	return len(b), nil
}

func (t *tailWriter) addLocked(l string) {
	l = strings.TrimSpace(addressPattern.ReplaceAllString(l, ""))
	if len(l) > tailLineSize {
		l = strings.ToValidUTF8(l[:tailLineSize], "") + "…"
	}
	now := time.Now()
	if n := len(t.lines); l == "" || n > 0 && t.lines[n-1].text == l {
		if l != "" {
			t.lines[n-1].at = now
		}
		return
	}
	if len(t.lines) == tailLines {
		copy(t.lines, t.lines[1:])
		t.lines = t.lines[:tailLines-1]
	}
	t.lines = append(t.lines, tailLine{now, l})
}

func (t *tailWriter) since(at time.Time) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.part != "" {
		t.addLocked(t.part)
		t.part = ""
	}
	var res []string
	for _, l := range t.lines {
		if l.at.After(at) {
			res = append(res, l.text)
		}
	}
	return res
}

func (t *tailWriter) all() string     { return strings.Join(t.since(time.Time{}), "\n") }
func (t *tailWriter) final() []string { return t.since(time.Now().Add(-tailFinal)) }

func (t *tailWriter) last() string {
	if l := t.since(time.Time{}); len(l) > 0 {
		return l[len(l)-1]
	}
	return ""
}

// readLines hands over a program's output line by line until it ends or stop is called.
func readLines(r io.Reader) (lines <-chan string, stop func()) {
	ch, quit := make(chan string), make(chan struct{})
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			select {
			case ch <- sc.Text():
			case <-quit:
				return
			}
		}
	}()
	return ch, func() { close(quit) }
}

// watchProgress reads ffmpeg's -progress output and returns when no new video
// arrives for the given time, which makes the caller restart ffmpeg. The
// result is empty when ffmpeg itself ended.
func watchProgress(r io.Reader, stall time.Duration, onAdvance func(), onOther func(line string)) string {
	lines, stop := readLines(r)
	defer stop()
	timer := time.NewTimer(2 * stall) // starting takes longer
	defer timer.Stop()
	last := ""
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				return ""
			}
			if strings.HasPrefix(l, "{") { // a helper in front of ffmpeg reports too
				if onOther != nil {
					onOther(l)
				}
				continue
			}
			k, v, _ := strings.Cut(l, "=")
			if k == "frame" && strings.TrimSpace(v) != "0" && v != last {
				last = v
				onAdvance()
				timer.Reset(stall)
			}
		case <-timer.C:
			return fmt.Sprintf("no new picture for %v", stall)
		}
	}
}
