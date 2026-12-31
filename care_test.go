package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCalm(t *testing.T) {
	c := &calm{every: time.Hour}
	if s, ok := c.pass("a", "port 1234 failed"); !ok || s != "port 1234 failed" {
		t.Errorf("the first message must be logged: %q", s)
	}
	for range 5 {
		if _, ok := c.pass("a", "port 99 failed"); ok {
			t.Error("a repeat must be held back")
		}
	}
	if _, ok := c.pass("b", "port 1234 failed"); !ok {
		t.Error("the same message from another source is news")
	}
	for _, e := range c.seen {
		e.last = e.last.Add(-2 * time.Hour)
	}
	if s, ok := c.pass("a", "port 1234 failed"); !ok || !strings.Contains(s, "and 5 more times") {
		t.Errorf("after an hour with the number of repeats: %q", s)
	}
	for i := range 5000 {
		c.pass("source "+strings.Repeat("x", i%1700), "message")
	}
	if len(c.seen) > maxCalmed {
		t.Errorf("it remembers %d messages", len(c.seen))
	}
}

func TestTailWriter(t *testing.T) {
	w := &tailWriter{}
	io.WriteString(w, "[h264 @ 0x55cb16b7c540] old trou")
	io.WriteString(w, "ble\n")
	w.lines[0].at = time.Now().Add(-time.Minute)
	io.WriteString(w, "[hwdownload @ 0x7f98] Failed to download frame: -5.\n[vf#1:0 @ 0x55b1] Error\n[vf#1:0 @ 0x55b2] Error\nno newline")
	want := "[hwdownload] Failed to download frame: -5.|[vf#1:0] Error|no newline"
	if got := strings.Join(w.final(), "|"); got != want {
		t.Errorf("the last seconds: %q", got)
	}
	if w.last() != "no newline" || !strings.HasPrefix(w.all(), "[h264] old trouble\n") {
		t.Errorf("all: %q", w.all())
	}
	for range 1000 {
		io.WriteString(w, time.Now().String()+strings.Repeat("ä", 3000)+"\n")
	}
	if len(w.lines) > tailLines || len(w.all()) > tailLines*(tailLineSize+10) {
		t.Errorf("it keeps %d lines, %d bytes", len(w.lines), len(w.all()))
	}
}

func shell(script string) func(context.Context) (string, []string, error) {
	return func(context.Context) (string, []string, error) { return "sh", []string{"-c", script}, nil }
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 100 {
		if ok() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("waited in vain: " + what)
}

func TestProcRestart(t *testing.T) {
	var starts atomic.Int32
	var ended atomic.Value
	ended.Store("?")
	p := startProc(context.Background(), procSpec{key: "x", label: "x",
		command: func(context.Context) (string, []string, error) {
			starts.Add(1)
			return "sleep", []string{"60"}, nil
		},
		onExit: func(d string) { ended.Store(d) }})
	running := func() bool { on, _ := p.status(); return on }
	waitFor(t, "start", running)
	p.restart("a test")
	waitFor(t, "second start", func() bool { return starts.Load() == 2 && running() })
	if ended.Load() != "" {
		t.Errorf("a wanted restart is no failure: %q", ended.Load())
	}
	if _, msg := p.status(); msg != "" {
		t.Errorf("a wanted restart is no problem to show: %q", msg)
	}
	p.stop()
	p.restart("after its end") // must not panic or block
}

func TestProcMessages(t *testing.T) {
	once := func(script string, out func(io.Reader) string) (string, string) {
		msg, detail, _ := (&proc{}).once(context.Background(), procSpec{command: shell(script), onStdout: out})
		return msg, detail
	}
	read := func(r io.Reader) string { io.Copy(io.Discard, r); return "" }
	if msg, detail := once("echo first >&2; echo second >&2; exit 3", read); msg != "second" || detail != "exit status 3: first | second" {
		t.Errorf("%q %q", msg, detail)
	}
	if msg, _ := once("exit 0", read); msg != "the program ended" {
		t.Errorf("%q", msg)
	}
	if msg, _ := once("sleep 30", func(io.Reader) string { return "no new picture" }); msg != "no new picture" {
		t.Errorf("%q", msg)
	}
	// The log gets a few lines, onExit all: the reason may be in the middle.
	_, detail, full := (&proc{}).once(context.Background(), procSpec{onStdout: read, command: shell(
		"for i in a b c '[h264_vaapi @ 0x5] broken' d e f g; do echo $i >&2; done; exit 1")})
	if detail != "exit status 1: a | b | c | … | e | f | g" || !strings.Contains(full, "c | [h264_vaapi] broken | d") {
		t.Errorf("%q %q", detail, full)
	}
	// A program that ignores the polite end is killed.
	began := time.Now()
	once("trap '' TERM; while :; do sleep 0.1; done", func(io.Reader) string { return "it hangs" })
	if time.Since(began) > 6*time.Second {
		t.Error("a program that hangs was not killed")
	}
}

func TestConfigCopy(t *testing.T) {
	dir := t.TempDir()
	s, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.update(func(c *Config) error { c.Role = "master"; c.PasswordHash = "h"; return nil })
	secret := s.get().EngineSecret
	for name, damage := range map[string]func(){
		"cut off": func() { os.WriteFile(s.path, []byte(`{"role": "mas`), 0o600) },
		"empty":   func() { os.WriteFile(s.path, nil, 0o600) },
		"zeros":   func() { os.WriteFile(s.path, make([]byte, 500), 0o600) },
		"missing": func() { os.Remove(s.path) },
	} {
		damage()
		again, err := openStore(dir)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if c := again.get(); c.Role != "master" || c.PasswordHash != "h" || c.EngineSecret != secret {
			t.Errorf("%s: the settings are lost", name)
		}
		if _, err := readConfig(s.path); err != nil {
			t.Errorf("%s: not repaired: %v", name, err)
		}
	}
	// A server from before the second copy gets one at its next start.
	os.Remove(s.path + ".bak")
	if _, err := openStore(dir); err != nil {
		t.Fatal(err)
	}
	if c, err := readConfig(s.path + ".bak"); err != nil || c.EngineSecret != secret {
		t.Errorf("no second copy after the start: %v", err)
	}
	// Without a usable copy it must stop: with empty settings, anyone could set the password.
	os.WriteFile(s.path, []byte("{"), 0o600)
	os.WriteFile(s.path+".bak", []byte("{"), 0o600)
	if _, err := openStore(dir); err == nil {
		t.Error("damaged settings without a copy were accepted")
	}
	if left, _ := filepath.Glob(dir + "/*.tmp"); len(left) > 0 {
		t.Errorf("left over: %v", left)
	}
}

func TestMayRefresh(t *testing.T) {
	day, night := time.Date(2027, 5, 3, 14, 0, 0, 0, time.Local), time.Date(2027, 5, 3, 3, 30, 0, 0, time.Local)
	for _, c := range []struct {
		idle, age time.Duration
		cast      bool
		now       time.Time
		want      bool
	}{
		{time.Hour, 25 * time.Hour, false, day, true},
		{time.Minute, 25 * time.Hour, false, day, false}, // somebody just watched
		{time.Hour, 2 * time.Hour, false, day, false},    // started today
		{time.Hour, 25 * time.Hour, true, night, false},  // multicast: once a week
		{time.Hour, 200 * time.Hour, true, day, false},   // and only at night
		{time.Hour, 200 * time.Hour, true, night, true},
	} {
		if got := mayRefresh(c.idle, c.age, c.cast, c.now); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

func TestMemoryLimit(t *testing.T) {
	for _, c := range []struct {
		floor, normal, total, want int64
	}{
		{0, 0, 8000 * mb, 3200 * mb},
		{0, 170 * mb, 8000 * mb, 766 * mb},
		{1024 * mb, 7 * mb, 8000 * mb, 1024 * mb}, // an NDI helper nobody receives from
		{1024 * mb, 90 * mb, 1000 * mb, 400 * mb},
	} {
		if got := memoryLimit(c.floor, c.normal, c.total); got != c.want {
			t.Errorf("%+v: %d MB", c, got/mb)
		}
	}
	if ownMemory(os.Getpid()) < mb || totalMemory() < 100*mb {
		t.Error("the memory cannot be read")
	}
}

func TestAudience(t *testing.T) {
	a := audience{busy: map[string]bool{}}
	a.add("rtsp", []viewer{{Path: "live/one", State: "read", RemoteAddr: "127.0.0.1:5000"}, {Path: "live/two", State: "read", RemoteAddr: "10.0.0.5:5000"}})
	a.add("webrtc", []viewer{{Path: "rtc/three", State: "read"}})
	a.add("rtmp", []viewer{{Path: "in/abc", State: "publish"}, {Path: "", State: "idle"}})
	if a.busy["one"] || !a.busy["two"] || !a.busy["three"] || len(a.busy) != 2 || a.publishers != 1 {
		t.Errorf("%+v", a)
	}
}

func TestGPUResult(t *testing.T) {
	r := &gpuGuard{}
	for range 5 {
		r.result(time.Second, "exit status 1: Connection refused", "x")
	}
	if !r.until.IsZero() {
		t.Error("a lost input is not the graphics chip's fault")
	}
	r.result(time.Second, "[h264_vaapi] Failed to end picture encode issue", "x")
	r.result(time.Hour, "anything", "x")
	r.result(time.Second, "[AVHWDeviceContext] Failed to initialise", "x")
	r.result(time.Second, "no new picture for 15s", "x")
	if !r.until.IsZero() {
		t.Error("a long run in between starts the count again")
	}
	r.result(time.Second, "[hwdownload] Failed", "x")
	if time.Until(r.until) < gpuPause/2 {
		t.Error("after three failures in a row the processor must take over")
	}
	r.setCPU(true)
	if !r.paused() || r.over() {
		t.Error("the pause must last")
	}
	r.until = time.Now().Add(-time.Second)
	if r.paused() || !r.over() {
		t.Error("after the pause the chip gets another try")
	}
	r.result(time.Second, "exit status 134: free(): double free detected in tcache 2", "x")
	if left := time.Until(r.until); left < gpuPause*3/2 {
		t.Errorf("the next pause must be longer: %v", left)
	}
	r.result(time.Second, "no new picture for 15s", "x")
	if r.pause != gpuPause {
		t.Errorf("an input that stops must not make the pause longer: %v", r.pause)
	}
	for range 10 {
		r.result(time.Second, "no new picture for 15s", "x")
	}
	if r.pause != gpuPauseQuiet {
		t.Errorf("a chip that hangs each time must not be tried every few minutes: %v", r.pause)
	}
	r.result(time.Hour, "anything", "x")
	if r.fails != 0 || r.pause != 0 || r.quiet != 0 {
		t.Error("a long run makes everything good again")
	}

	r = &gpuGuard{}
	for range 5 {
		r.result(time.Second, "[vost#0:0/h264_nvenc @ 0x55d0] Error submitting a packet to the muxer: Broken pipe\n"+
			"[enc:h264_vaapi @ 0x55d1] Could not open encoder before EOF\n[vist#0:0/mpeg2_cuvid @ 0x5] End of file", "x")
	}
	if r.fails != 0 {
		t.Error("when the engine stops, the encoder's name in front of the message is no reason")
	}
	for range 3 {
		r.result(time.Minute, "[vost#0:0/h264_vaapi @ 0x5] Error\n[AVHWFramesContext @ 0x6] Failed to sync surface", "x")
	}
	if !r.paused() {
		t.Error("a chip that fails after a minute each time must hand over to the processor too")
	}
	r = &gpuGuard{}
	for range 5 {
		r.result(20*time.Minute, "exit status 134", "x")
	}
	if r.paused() {
		t.Error("the chip worked for long enough")
	}
}

func TestFollowPort(t *testing.T) {
	ports := []networkPort{{"eth0", "169.254.7.7"}, {"eth0", "10.0.0.9"}, {"eth1", "192.168.1.2"}}
	for _, c := range []struct{ ip, name, wantIP, wantName string }{
		{"", "", "", ""},
		{"192.168.1.2", "", "192.168.1.2", "eth1"},     // the name is filled in
		{"10.0.0.5", "eth0", "10.0.0.9", "eth0"},       // a new address
		{"10.0.0.9", "eth0", "10.0.0.9", "eth0"},       // one of several
		{"10.0.0.5", "eth7", "10.0.0.5", "eth7"},       // unplugged: wait for it
		{"10.0.0.5", "", "10.0.0.5", ""},               // the port was never known
		{"192.168.1.2", "eth0", "192.168.1.2", "eth1"}, // moved to another port
	} {
		if ip, name := followPort(c.ip, c.name, ports); ip != c.wantIP || name != c.wantName {
			t.Errorf("%+v: %s %s", c, ip, name)
		}
	}
}

func TestClockStep(t *testing.T) {
	a := time.Now()
	b := a.Add(2 * time.Second)
	if d := clockStep(a, b); d != 0 {
		t.Errorf("no step: %v", d)
	}
}

// The engine must always start with the present settings, also from a disk
// that can no longer be written.
func TestEngineConfigFollowsSettings(t *testing.T) {
	data, run := t.TempDir(), t.TempDir()
	t.Setenv("RUNTIME_DIRECTORY", run)
	st, err := openStore(data)
	if err != nil {
		t.Fatal(err)
	}
	certs, err := loadCerts(data)
	if err != nil {
		t.Fatal(err)
	}
	old := *mediamtxPath
	defer func() { *mediamtxPath = old }()
	*mediamtxPath = "/bin/cat" // prints its configuration and ends
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e := newEngine(st, certs, data)
	p, err := e.start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer p.stop()
	st.update(func(c *Config) error { c.PublicHost = "tv.example.com"; return nil })
	for range 50 {
		b, _ := os.ReadFile(filepath.Join(run, "mediamtx.yml"))
		if strings.Contains(string(b), `webrtcAdditionalHosts: ["tv.example.com"]`) {
			if exists(filepath.Join(data, "mediamtx.yml")) {
				t.Error("written to the disk")
			}
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Error("the engine's next start does not have the new address")
}

func TestCertificateCopy(t *testing.T) {
	dir := t.TempDir()
	a, err := loadCerts(dir)
	if err != nil {
		t.Fatal(err)
	}
	crt, _ := a.selfFiles()
	os.WriteFile(crt, []byte("damaged"), 0o600)
	b, err := loadCerts(dir)
	if err != nil || b.selfPin != a.selfPin {
		t.Fatalf("a damaged file must not lead to a new certificate: %v", err)
	}
	if c, err := loadCerts(dir); err != nil || c.selfPin != a.selfPin {
		t.Error("the damaged file must be repaired")
	}
}

func TestSessionCookies(t *testing.T) {
	s := &Server{sessions: map[string]time.Time{"a": time.Now().Add(time.Hour), "old": time.Now().Add(-time.Hour)}}
	for cookie, want := range map[string]bool{cookieHTTP + "=a": true, cookieHTTPS + "=a": true, "session=a": false,
		cookieHTTPS + "=old": false, cookieHTTPS + "=old; " + cookieHTTP + "=a": true} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Cookie", cookie)
		if got := s.signedIn(r); got != want {
			t.Errorf("%s: %v", cookie, got)
		}
	}
}

func TestWatchNDI(t *testing.T) {
	r, w := io.Pipe()
	got := make(chan int, 10)
	res := make(chan string)
	live := atomic.Bool{}
	live.Store(true)
	go func() {
		res <- watchRaw(r, rawSender{kind: "NDI", onDemand: true}, live.Load, func(n int) { got <- n })
	}()
	io.WriteString(w, "receivers 0\nreceivers 2\n")
	if a, b := <-got, <-got; a != 0 || b != 2 {
		t.Errorf("receivers %d %d", a, b)
	}
	live.Store(false)
	if s := <-res; s != "the channel stopped" {
		t.Errorf("%q", s)
	}
}

// A browser that stops in the middle of a request must not hold anything up.
func TestRequestReadFirst(t *testing.T) {
	var body string
	h := secure(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		body = string(b)
		reply(w, err == nil)
	}))
	send := func(b io.Reader) int {
		q := httptest.NewRequest("PUT", "/api/x", b)
		q.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, q)
		return w.Code
	}
	if code := send(strings.NewReader("{}")); code != 200 || body != "{}" {
		t.Errorf("%d %q", code, body)
	}
	body = "untouched"
	if code := send(io.MultiReader(strings.NewReader("{"), failing{})); code != 400 || body != "untouched" {
		t.Errorf("a broken request reached its handler: %d %q", code, body)
	}
	if code := send(strings.NewReader(strings.Repeat("x", 2<<20))); code != 400 || body != "untouched" {
		t.Errorf("too large: %d", code)
	}
}

type failing struct{}

func (failing) Read([]byte) (int, error) { return 0, errors.New("the network is gone") }

// An engine that has to start again gets its last configuration when the disk
// cannot be written, but never one from before this server's start.
func TestEngineStartsWithoutDisk(t *testing.T) {
	data := t.TempDir()
	t.Setenv("RUNTIME_DIRECTORY", "")
	st, err := openStore(data)
	if err != nil {
		t.Fatal(err)
	}
	certs, err := loadCerts(data)
	if err != nil {
		t.Fatal(err)
	}
	old := *mediamtxPath
	defer func() { *mediamtxPath = old }()
	*mediamtxPath = "/bin/cat"
	file := filepath.Join(data, "mediamtx.yml")
	os.WriteFile(file, []byte("of an earlier start"), 0o600)
	os.Mkdir(file+".tmp", 0o700) // makes writing fail
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e := newEngine(st, certs, data)
	p, err := e.start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer p.stop()
	ran := func() bool {
		for range 40 {
			if p.mu.Lock(); !p.started.IsZero() {
				p.mu.Unlock()
				return true
			}
			p.mu.Unlock()
			time.Sleep(20 * time.Millisecond)
		}
		return false
	}
	if ran() {
		t.Fatal("started with a file that leads to the wrong port")
	}
	os.Remove(file + ".tmp")
	for i := 0; i < 100 && !strings.Contains(readFile(file), "webrtcAdditionalHosts: []"); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	os.Mkdir(file+".tmp", 0o700)
	st.update(func(c *Config) error { c.PublicHost = "tv.example.com"; return nil })
	time.Sleep(1500 * time.Millisecond)
	for i := 0; i < 100; i++ {
		if p.mu.Lock(); !p.started.IsZero() {
			p.mu.Unlock()
			e.hostsMu.Lock()
			defer e.hostsMu.Unlock()
			if e.hosts != "[]" {
				t.Error("the caretaker must still send the new address")
			}
			return
		}
		p.mu.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
	t.Error("the engine must start with its last configuration")
}

func readFile(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

func TestSelfProblem(t *testing.T) {
	const total = 8 << 30
	for _, c := range []struct {
		used, total  int64
		files, limit int
		bad          bool
	}{
		{30 * mb, total, 100, 65536, false},
		{maxOwnMemory + mb, total, 100, 65536, true},
		{300 * mb, 512 * mb, 100, 65536, true}, // a small machine
		{maxOwnMemory + mb, 0, 100, 65536, false},
		{30 * mb, total, 60000, 65536, true},
		{30 * mb, total, 60000, 0, false}, // the limit is not known
	} {
		if got := selfProblem(c.used, c.total, c.files, c.limit); (got != "") != c.bad {
			t.Errorf("%+v: %q", c, got)
		}
	}
	if open, limit := openFiles(); open < 3 || limit < open {
		t.Errorf("open files %d of %d", open, limit)
	}
}
