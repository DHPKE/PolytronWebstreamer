package main

// The caretaker keeps a server healthy that nobody looks after for years. It
// restarts programs that hang or use more and more memory, gives everything a
// fresh start while nobody watches, clears what is left over, and tells
// systemd that the server is alive.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	careEvery = 30 * time.Second

	cleanAfter = 10 * time.Minute // without viewers
	cleanEvery = time.Hour
	cleanLate  = 24 * time.Hour // even with viewers

	freshAfter = 30 * time.Minute // without viewers
	// How long programs run before they get a fresh start.
	freshChannel   = 24 * time.Hour
	freshMulticast = 7 * 24 * time.Hour // and only at night
	freshEngine    = 7 * 24 * time.Hour

	settled = 10 * time.Minute // then a program's memory is its normal need
	mb      = 1 << 20

	maxOwnMemory = 1 << 30 // the server itself needs about 30 MB
)

type Caretaker struct {
	store      *Store
	manager    *Manager
	engine     *Engine
	engineProc *proc
	cluster    *Cluster
	server     *Server
	previews   string
	end        func() // ends the server; systemd or Docker starts it again

	deaf     int       // checks the engine did not answer
	watched  time.Time // when somebody last watched any channel
	moved    int       // checks a chosen network port had another address
	cleaned  time.Time
	reported time.Time
	started  time.Time
}

func (c *Caretaker) run(ctx context.Context) {
	now := time.Now()
	c.watched, c.cleaned, c.reported, c.started = now, now, now, now
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(careEvery):
		}
		c.checkEngine(ctx)
		c.engine.dropForbidden(ctx)
		c.checkMemory()
		c.checkSelf()
		c.followPorts()
		if err := c.engine.setPublicHost(ctx); err != nil && ctx.Err() == nil {
			calmLog.print("public address", err.Error())
		}
		reapOrphans()
		if a, err := c.audience(ctx); err == nil { // otherwise somebody may be watching
			c.refresh(a, time.Now())
		}
		c.clean(time.Now())
		if time.Since(c.reported) >= 24*time.Hour {
			c.reported = time.Now()
			c.report()
		}
	}
}

// checkEngine restarts an engine that runs but does not answer.
func (c *Caretaker) checkEngine(ctx context.Context) {
	if c.engineProc.age() < careEvery {
		c.deaf = 0
		return
	}
	if err := c.engine.call(ctx, "GET", "/paths/list?itemsPerPage=1", nil); err == nil || ctx.Err() != nil {
		c.deaf = 0
		return
	}
	if c.deaf++; c.deaf >= 3 {
		c.deaf = 0
		c.engineProc.restart("it does not answer")
	}
}

// ---- a clock and addresses that change ----

// watchClock gives all channels a fresh start when somebody sets the clock,
// or when a machine that started with a wrong clock gets the right time. The
// engine tells the time with every stream, and FFmpeg would fill the step:
// an hour's step with an hour of still picture and silence.
func (c *Caretaker) watchClock(ctx context.Context) {
	last := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
		now := time.Now()
		if step := clockStep(last, now); step.Abs() > 10*time.Second {
			c.manager.restartAll(fmt.Sprintf("the clock was changed by %s", step.Round(time.Second)))
		}
		last = now
	}
}

// clockStep is how much further the clock went than time passed.
func clockStep(last, now time.Time) time.Duration {
	return now.Round(0).Sub(last.Round(0)) - now.Sub(last)
}

// followPorts keeps the chosen network ports when their address changes, for
// example with a new router. The settings hold the address, which FFmpeg and
// the multicast sockets need, and the name of the port.
func (c *Caretaker) followPorts() {
	ports, old := networkPorts(), c.store.get()
	inIP, inName := followPort(old.InputIP, old.InputPort, ports)
	outIP, outName := followPort(old.MulticastIP, old.MulticastPort, ports)
	twoIP, twoName := followPort(old.TR10.SecondIP, old.TR10.SecondPort, ports)
	moved := inIP != old.InputIP || outIP != old.MulticastIP || twoIP != old.TR10.SecondIP
	if !moved {
		c.moved = 0
		if inName == old.InputPort && outName == old.MulticastPort && twoName == old.TR10.SecondPort {
			return
		}
	} else if c.moved++; c.moved < 2 {
		return // it may be on its way back
	}
	c.moved = 0
	err := c.store.learned(func(cfg *Config) error {
		if cfg.InputIP != old.InputIP || cfg.MulticastIP != old.MulticastIP || cfg.TR10.SecondIP != old.TR10.SecondIP {
			return errors.New("the settings were changed meanwhile")
		}
		cfg.InputIP, cfg.InputPort, cfg.MulticastIP, cfg.MulticastPort = inIP, inName, outIP, outName
		cfg.TR10.SecondIP, cfg.TR10.SecondPort = twoIP, twoName
		return nil
	})
	if err != nil {
		calmLog.print("network ports", err.Error())
		return
	}
	if moved {
		log.Printf("the network ports have new addresses: input %q, multicast %q, second %q", inIP, outIP, twoIP)
		c.manager.apply()
	}
}

// followPort finds the address and the name of a chosen port again.
func followPort(ip, name string, ports []networkPort) (string, string) {
	if ip == "" {
		return "", "" // automatic
	}
	found := ""
	for _, p := range ports {
		if p.IP == ip {
			return ip, p.Name
		}
		// Machines give themselves a 169.254 address when no router answers.
		if p.Name == name && (found == "" || net.ParseIP(found).IsLinkLocalUnicast()) {
			found = p.IP
		}
	}
	if found == "" {
		return ip, name
	}
	return found, name
}

// ---- memory ----

// memoryLimit is where a program counts as leaking: normal is what it used
// ten minutes after its start, 0 when that is not known yet.
func memoryLimit(floor, normal, total int64) int64 {
	limit := total * 2 / 5
	if normal == 0 {
		return limit
	}
	return min(limit, max(floor, normal*3+256*mb))
}

func (c *Caretaker) checkMemory() {
	total := totalMemory()
	if total == 0 {
		return
	}
	for _, p := range append(c.manager.programs(), c.engineProc) {
		p.mu.Lock()
		pid, normal := p.pid, p.memory
		settledNow := pid != 0 && normal == 0 && time.Since(p.started) > settled
		p.mu.Unlock()
		if pid == 0 {
			continue
		}
		used := memoryOf(pid)
		if settledNow {
			p.mu.Lock()
			p.memory = used
			p.mu.Unlock()
		}
		if used > memoryLimit(p.floor, normal, total) {
			p.restart(fmt.Sprintf("it uses %d MB of memory, normal are %d MB", used/mb, normal/mb))
		}
	}
}

// checkSelf ends the server when it is the one that leaks: a new start of a
// few seconds is better than a machine without memory or free connections.
func (c *Caretaker) checkSelf() {
	files, limit := openFiles()
	if why := selfProblem(ownMemory(os.Getpid()), totalMemory(), files, limit); why != "" {
		log.Printf("the server ends and starts again, %s; %d tasks", why, runtime.NumGoroutine())
		c.end()
	}
}

func selfProblem(used, total int64, files, limit int) string {
	if total > 0 && used > min(maxOwnMemory, total*2/5) {
		return fmt.Sprintf("it uses %d MB of memory", used/mb)
	}
	if limit > 0 && files > limit/10*9 {
		return fmt.Sprintf("it has %d open files and connections of %d", files, limit)
	}
	return ""
}

func openFiles() (open, limit int) {
	files, _ := os.ReadDir("/proc/self/fd")
	var r syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &r) == nil {
		limit = int(min(uint64(r.Cur), 1<<30))
	}
	return len(files), limit
}

func totalMemory() int64 {
	b, _ := os.ReadFile("/proc/meminfo")
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == "MemTotal:" {
			kb, _ := strconv.ParseInt(f[1], 10, 64)
			return kb << 10
		}
	}
	return 0
}

func ownMemory(pid int) int64 {
	b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/statm", pid))
	f := strings.Fields(string(b))
	if len(f) < 2 {
		return 0
	}
	pages, _ := strconv.ParseInt(f[1], 10, 64)
	return pages * int64(os.Getpagesize())
}

// memoryOf is the memory a program and the programs it started use.
func memoryOf(pid int) int64 {
	sum := ownMemory(pid)
	for _, n := range children(pid) {
		sum += memoryOf(n)
	}
	return sum
}

// children lists the programs that any thread of a program started.
func children(pid int) (list []int) {
	files, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/children", pid))
	for _, f := range files {
		kids, _ := os.ReadFile(f)
		for _, k := range strings.Fields(string(kids)) {
			if n, err := strconv.Atoi(k); err == nil && n > 1 {
				list = append(list, n)
			}
		}
	}
	return list
}

// ended are programs that had ended at the last check without anybody taking note.
var ended = map[int]bool{}

// reapOrphans clears away programs whose own parent died first. In Docker
// this server is the first program, which inherits them; elsewhere the system
// does it. What this server started itself is gone long before the second check.
func reapOrphans() {
	if os.Getpid() != 1 {
		return
	}
	now := map[int]bool{}
	for _, pid := range children(1) {
		b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if s := string(b); !strings.HasPrefix(s[strings.LastIndexByte(s, ')')+1:], " Z") {
			continue
		}
		if ended[pid] {
			syscall.Wait4(pid, nil, syscall.WNOHANG, nil)
		} else {
			now[pid] = true
		}
	}
	ended = now
}

// ---- viewers ----

type audience struct {
	busy       map[string]bool // channels somebody watches
	publishers int             // encoders that send to this server
}

// audience finds out which channels are being watched, here and on the edges.
func (c *Caretaker) audience(ctx context.Context) (audience, error) {
	a := audience{busy: map[string]bool{}}
	for protocol := range viewerLists {
		list, err := c.engine.sessions(ctx, protocol)
		if err != nil {
			return a, err
		}
		a.add(protocol, list)
	}
	for id := range c.engine.jointViewers(time.Now()) {
		a.busy[id] = true
	}
	list, err := c.engine.list(ctx, "/rtspssessions")
	if err != nil {
		return a, err
	}
	// Every edge fetches every channel all the time and reports who watches there.
	viewers, online := c.cluster.edgeAudience()
	fetching := map[string]int{}
	for _, v := range list {
		if _, id, _ := strings.Cut(v.Path, "/"); v.State == "read" {
			fetching[id]++
		}
	}
	for id, n := range fetching {
		if n > online || viewers[id] {
			a.busy[id] = true
		}
	}
	return a, nil
}

func (a *audience) add(protocol string, list []viewer) {
	for _, v := range list {
		kind, id, _ := strings.Cut(v.Path, "/")
		switch {
		case v.State == "publish":
			if kind == "in" {
				a.publishers++
			}
		case protocol == "rtsp" && isLoopback(v.RemoteAddr):
			// this server's own programs
		case kind == "live" || isRTC(kind):
			a.busy[id] = true
		}
	}
}

// ---- a fresh start while nobody watches ----

// mayRefresh decides whether a channel gets a fresh start now. Nobody can
// tell whether multicast is being watched, so such a channel gets it only
// once a week in the small hours.
func mayRefresh(idle, age time.Duration, multicast bool, now time.Time) bool {
	if idle < freshAfter || age < freshChannel {
		return false
	}
	return !multicast || age >= freshMulticast && isNight(now)
}

func isNight(now time.Time) bool { return now.Hour() == 3 || now.Hour() == 4 }

func (c *Caretaker) refresh(a audience, now time.Time) {
	m := c.manager
	m.mu.Lock()
	defer m.mu.Unlock()
	allIdle, multicast := true, false
	var next *running
	var gpu *proc
	for id, r := range m.channels {
		r.mu.Lock()
		if a.busy[id] || r.receivers+r.omtReceivers > 0 || len(r.pushes) > 0 || r.watched.IsZero() {
			r.watched = now
		}
		idle, receivers, omtReceivers := now.Sub(r.watched), r.receivers, r.omtReceivers
		r.mu.Unlock()
		allIdle = allIdle && idle >= freshAfter
		if idle < careEvery {
			c.watched = now
		}
		// The same goes for NDI when the helper is too old to tell who receives.
		cast := r.mcast != nil || r.aes67 != nil || r.tr10 != nil || r.ndi != nil && !ndiOnDemand
		multicast = multicast || cast
		if r.ingest != nil && next == nil && mayRefresh(idle, r.ingest.age(), cast, now) {
			next = r
		}
		switch {
		case r.ingest != nil && r.gpu.over():
			gpu = r.ingest
		case r.ndi != nil && r.ndiGPU.over() && !r.gpu.paused() && receivers == 0 && (ndiOnDemand || isNight(now)):
			gpu = r.ndi
		case r.omt != nil && r.omtGPU.over() && !r.gpu.paused() && omtReceivers == 0:
			gpu = r.omt
		case r.ladder != nil && r.ladderGPU.over() && !r.gpu.paused():
			gpu = r.ladder
		case r.tr10 != nil && r.tr10GPU.over() && !r.gpu.paused() && isNight(now): // nobody knows who receives
			gpu = r.tr10
		}
	}
	if gpu != nil { // also with viewers: the processor may be too slow for all channels
		gpu.restart("the graphics chip gets another try")
		return
	}
	// The engine's restart would also disconnect the encoders, and some never come back by themselves.
	if age := c.engineProc.age(); allIdle && a.publishers == 0 && age >= freshEngine && (!multicast || isNight(now)) {
		c.engineProc.restart(fmt.Sprintf("a fresh start after %s, nobody is watching", days(age)))
		return
	}
	if next != nil { // one at a time
		why := fmt.Sprintf("a fresh start after %s, nobody is watching", days(next.ingest.age()))
		next.ingest.restart(why) // the programs that send the channel out end and start with it
		if next.ndi != nil {
			next.ndi.restart(why)
		}
		if next.omt != nil {
			next.omt.restart(why)
		}
	}
}

func days(d time.Duration) string {
	if d < 48*time.Hour {
		return fmt.Sprintf("%.0f hours", d.Hours())
	}
	return fmt.Sprintf("%.0f days", d.Hours()/24)
}

// clean clears what is left over and gives memory back to the system, every
// hour while nobody watches and otherwise once a day.
func (c *Caretaker) clean(now time.Time) {
	since := now.Sub(c.cleaned)
	if !(since >= cleanLate || since >= cleanEvery && now.Sub(c.watched) >= cleanAfter) {
		return
	}
	c.cleaned = now
	c.cluster.tidy()
	c.server.tidy(now)
	calmLog.tidy(now)
	c.engine.client.CloseIdleConnections()
	engineTransport.CloseIdleConnections()
	c.cleanPreviews(now)
	debug.FreeOSMemory()
}

// cleanPreviews removes pictures of channels that are gone, and parts of
// pictures FFmpeg did not finish.
func (c *Caretaker) cleanPreviews(now time.Time) {
	known := map[string]bool{}
	for _, ch := range c.store.get().Channels {
		known[ch.ID+".jpg"] = true
	}
	entries, _ := os.ReadDir(c.previews)
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || known[e.Name()] || now.Sub(info.ModTime()) < time.Hour {
			continue
		}
		os.Remove(filepath.Join(c.previews, e.Name()))
	}
}

// report writes one line a day, so a slow change shows up in the log.
func (c *Caretaker) report() {
	var programs int64
	list := c.manager.programs()
	running := 0
	for _, p := range list {
		p.mu.Lock()
		pid := p.pid
		p.mu.Unlock()
		if pid != 0 {
			running++
			programs += memoryOf(pid)
		}
	}
	c.engineProc.mu.Lock()
	enginePID := c.engineProc.pid
	c.engineProc.mu.Unlock()
	live, watching := 0, 0
	status := c.manager.status()
	c.cluster.edgeViewers(status)
	for _, s := range status {
		if s.State == "live" {
			live++
		}
		for _, n := range s.Viewers {
			watching += n
		}
	}
	files, _ := openFiles()
	log.Printf("running for %s: %d channels live, %d watching; memory: server %d MB, engine %d MB, %d programs %d MB; %d open files, %d tasks",
		days(time.Since(c.started)), live, watching, ownMemory(os.Getpid())/mb, ownMemory(enginePID)/mb, running, programs/mb, files, runtime.NumGoroutine())
}

// ---- systemd ----

// notify tells systemd something (see sd_notify). Without systemd it does nothing.
func notify(state string) {
	addr := os.Getenv("NOTIFY_SOCKET")
	if addr == "" {
		return
	}
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: addr, Net: "unixgram"})
	if err != nil {
		return
	}
	defer conn.Close()
	conn.Write([]byte(state))
}

// watchdog reports to systemd as long as the server really works: the
// manager is not stuck and the web interface answers. When the reports stop,
// systemd starts the server again (WatchdogSec in the unit).
//
// Docker has no such thing. There the server is the container's first program
// and ends itself, so that Docker starts it again (restart: unless-stopped).
func watchdog(ctx context.Context, m *Manager, webAddr string) {
	usec, _ := strconv.ParseInt(os.Getenv("WATCHDOG_USEC"), 10, 64)
	limit := time.Duration(usec) * time.Microsecond
	ok := func() { notify("WATCHDOG=1") }
	if limit <= 0 {
		if os.Getpid() != 1 {
			return
		}
		limit = 3 * time.Minute
		end := time.AfterFunc(limit, func() { log.Fatal("the server is stuck and ends, so that Docker starts it again") })
		defer end.Stop()
		ok = func() { end.Reset(limit) }
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	for ctx.Err() == nil {
		if err := alive(client, m, webAddr); err == nil {
			ok()
		} else {
			calmLog.print("watchdog", err.Error())
		}
		select {
		case <-ctx.Done():
		case <-time.After(limit / 5):
		}
	}
}

func alive(client *http.Client, m *Manager, webAddr string) error {
	m.mu.Lock() // waits forever when the manager is stuck
	m.mu.Unlock()
	res, err := client.Get("http://" + webAddr + "/api/session")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	_, err = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	return err
}

// localAddr is where the server reaches its own web interface.
func localAddr(a net.Addr) string {
	host, port, _ := net.SplitHostPort(a.String())
	if ip := net.ParseIP(host); ip == nil || ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}
