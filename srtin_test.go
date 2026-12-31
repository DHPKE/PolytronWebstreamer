package main

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// srtPacket makes a caller's handshake packet.
func srtPacket(kind, version uint32, id string, more ...[]byte) []byte {
	p := make([]byte, srtHead+srtHandshake)
	p[0] = 0x80
	binary.BigEndian.PutUint32(p[srtHead:], version)
	binary.BigEndian.PutUint32(p[srtHead+20:], kind)
	for _, m := range more {
		p = append(p, m...)
	}
	if id != "" {
		p = withSRTID(p, id)
	}
	return p
}

var srtKeyMaterial = append([]byte{0, extKey, 0, 2}, make([]byte, 8)...)

func TestSRTHandshake(t *testing.T) {
	request := append([]byte{0, 1, 0, 3}, "123456789012"...)
	for _, id := range []string{"", "a", "abcd", "abcde", "publish:in/0123456789abcdef01234567", "#!::r=live/x,m=request", strings.Repeat("x", 512)} {
		h, ok := readSRTHello(srtPacket(srtConclusion, 5, id, request))
		if !ok || h.id != id || h.encrypted {
			t.Errorf("%q came back as %+v", id, h)
		}
		p := withSRTID(srtPacket(srtConclusion, 5, id, request), "publish:in/key")
		if h, ok := readSRTHello(p); !ok || h.id != "publish:in/key" {
			t.Errorf("%q was not replaced: %+v", id, h)
		}
		if !strings.Contains(string(p), string(request)) || p[srtHead+7]&4 == 0 {
			t.Error("the other extensions must stay, and the packet must say that it has an ID")
		}
	}
	// As the draft shows it: "STREAM" travels as "ERTS", "\0\0MA".
	if p := withSRTID(srtPacket(srtConclusion, 5, ""), "STREAM"); !strings.HasSuffix(string(p), "\x00\x05\x00\x02ERTS\x00\x00MA") {
		t.Errorf("wrong order of bytes: %s", hex.EncodeToString(p[srtHead+srtHandshake:]))
	}
	if h, _ := readSRTHello(srtPacket(srtConclusion, 5, "x", srtKeyMaterial)); !h.encrypted {
		t.Error("an encrypted stream was not noticed")
	}
	bad := srtPacket(srtConclusion, 5, "abcdefgh")
	if _, ok := readSRTHello(bad[:len(bad)-3]); ok {
		t.Error("a packet that is cut off was accepted")
	}
}

func TestSRTRequest(t *testing.T) {
	for id, want := range map[string][2]string{
		"read:live/cam:::key=1": {"read", "live/cam"}, "publish:in/x": {"publish", "in/x"}, "#!::m=publish,r=in/x": {"publish", "in/x"},
		"#!::r=live/cam": {"read", "live/cam"}, "#!::h=a,m=request,r=live/cam": {"read", "live/cam"}, "d405": {}, "": {}, "write:x": {}, "read": {},
	} {
		if a, p := srtRequest(id); a != want[0] || p != want[1] {
			t.Errorf("%q: %q %q", id, a, p)
		}
	}
}

func TestSRTAddress(t *testing.T) {
	for in, want := range map[string]string{
		"srtin://8891": "srtin://8891", "srtin://8891/whatever": "srtin://8891", "SRTIN://8890/d405": "srtin://8890/d405", "srtin://8890": "srtin://8890",
		"srtin://8890/publish:in/x y": "srtin://8890/publish:in/x y", "srtin://8889": "", "srtin://8900": "", "srtin://": "", "srtin://8890/\x01": "", "srtin://8890/cam ": "srtin://8890/cam ",
		"srtin://8890/" + strings.Repeat("x", 513): "",
	} {
		if got, err := normalizeInput(in); got != want || (err == nil) != (want != "") {
			t.Errorf("normalizeInput(%q) = %q, %v", in, got, err)
		}
	}
	a, _ := pushedKey(Config{EngineSecret: "a"}, "srtin://8891")
	b, _ := pushedKey(Config{EngineSecret: "b"}, "srtin://8891")
	if a == b || !pushKeyPattern.MatchString(a) {
		t.Errorf("the key of a stream must depend on the server's secret: %s %s", a, b)
	}
	if _, ok := pushedKey(Config{}, "srt://a:9000"); ok {
		t.Error("a stream this server fetches has no key")
	}
}

func TestSRTPorts(t *testing.T) {
	cfg := Config{Role: "edge"}
	if got := srtPorts(cfg); !slices.Equal(got, []int{8890}) {
		t.Errorf("an edge listens on %v", got)
	}
	cfg = Config{Role: "master", Channels: []Channel{{URL: "udp://0.0.0.0:8893"}, {URL: "omt://PC (vMix - Output 1)"}}}
	if got := srtPorts(cfg); len(got) != 9 || slices.Contains(got, 8893) {
		t.Errorf("a port a channel receives on must stay free: %v", got)
	}
}

func srtTestRelay(t *testing.T, channels ...Channel) (*srtRelay, map[int]*srtListener) {
	t.Helper()
	st := loginStore(t)
	st.update(func(c *Config) error { c.Channels = append(c.Channels, channels...); return nil })
	r := &srtRelay{}
	r.start(st, nil)
	for _, port := range []int{8890, 8891} {
		r.ports[port] = &srtListener{port: port, flows: map[netip.AddrPort]*srtFlow{}}
	}
	t.Cleanup(func() {
		for _, l := range r.ports {
			r.mu.Lock()
			for _, f := range l.flows {
				f.up.Close()
			}
			r.mu.Unlock()
		}
	})
	return r, r.ports
}

func TestSRTAdmission(t *testing.T) {
	const key = "0123456789abcdef01234567"
	r, l := srtTestRelay(t, Channel{ID: "cam", Name: "Cam", Enabled: true, URL: pushScheme + key}, Channel{ID: "off", URL: "srtin://8890/off"},
		Channel{ID: "vmix", Enabled: true, URL: "srtin://8890/d405"}, Channel{ID: "own", Enabled: true, URL: "srtin://8891"})
	cfg := r.store.get()
	sent := func(source string) string { k, _ := pushedKey(cfg, source); return "publish:in/" + k }
	now, next := time.Now(), uint16(5000)
	call := func(port int, id string, version uint32, more ...[]byte) string {
		next++
		return srtCall(t, r, l[port], netip.AddrPortFrom(netip.MustParseAddr("::ffff:10.1.1.52"), next), now, srtPacket(srtConclusion, version, id, more...))
	}
	for _, c := range []struct {
		port     int
		id, want string
	}{
		{8890, "read:live/open", "read:live/open"}, {8890, "publish:in/" + key, "publish:in/" + key}, {8890, key, "publish:in/" + key},
		{8890, "d405", sent("srtin://8890/d405")}, {8891, "any", sent("srtin://8891")}, {8890, "", "refused"}, {8890, "off", "refused"},
		{8890, "publish:in/aaaaaaaaaaaaaaaaaaaaaaaa", "refused"}, {8890, "publish:live/open", "refused"}, {8891, "", "refused"}, // the port is in use
	} {
		if got := call(c.port, c.id, 5); got != c.want {
			t.Errorf("port %d, ID %q: %q, want %q", c.port, c.id, got, c.want)
		}
	}
	call(8890, "secret", 5, srtKeyMaterial)
	call(8890, "bad\x01id", 5)
	problems := map[string]string{}
	for _, f := range r.present(now) {
		if f.From != "10.1.1.52" {
			t.Errorf("from %q", f.From)
		}
		problems[f.URL] += "|" + f.Problem
	}
	if !strings.Contains(problems["srtin://8890/"+key], "Cam receives it already") {
		t.Errorf("a stream that an encoder channel has: %q", problems)
	}
	if len(problems) != 9 || problems["srtin://8890"] != "|" || problems["srtin://8890/off"] != "|" || !strings.Contains(problems["srtin://8890/secret"], "passphrase") ||
		!strings.Contains(problems["srtin://8891"], "||another stream") || problems["srtin://8890/publish:in/aaaaaaaaaaaaaaaaaaaaaaaa"] != "|" {
		t.Errorf("listed: %q", problems)
	}
	// The sender starts again from another port: the first silence is enough.
	now = now.Add(srtSilent + time.Second)
	if got := call(8891, "", 5); got != sent("srtin://8891") {
		t.Errorf("a sender that came back: %q", got)
	}
	if n := len(r.present(now.Add(srtCalling + time.Second))); n != 0 {
		t.Errorf("%d streams are listed long after they ended", n)
	}
}

// srtCall plays a caller and the engine up to the first data packet, and gives
// the stream ID that the engine sees.
func srtCall(t *testing.T, r *srtRelay, l *srtListener, from netip.AddrPort, now time.Time, last []byte) string {
	t.Helper()
	first := srtPacket(srtInduction, 4, "")
	copy(field(first, atSocket), "SOCK")
	hi := r.welcome(from, first, now)
	if string(hi[12:16]) != "SOCK" || srtHandshakeType(hi) != srtInduction || binary.BigEndian.Uint32(field(hi, atKind)) != 0x4a17 {
		t.Fatalf("the welcome is wrong: %x", hi)
	}
	copy(field(last, atCookie), field(hi, atCookie))
	up, p := r.called(l, from, nil, last, now)
	if up == nil {
		return "refused"
	}
	if srtHandshakeType(p) != srtInduction || binary.BigEndian.Uint32(field(p, atCookie)) != 0 || len(p) != srtHead+srtHandshake {
		t.Errorf("the engine must be asked for its cookie first: %x", p)
	}
	if r.arrived(l, from, []byte("a data packet that comes too early"), now) != nil {
		t.Error("nothing may pass before the engine has taken the stream")
	}
	f := l.flows[from]
	answer := srtPacket(srtInduction, 5, "")
	copy(field(answer, atCookie), "COOK")
	p, pass := r.said(f, answer)
	h, _ := readSRTHello(p)
	if pass || string(field(p, atCookie)) != "COOK" {
		t.Errorf("the engine must get its own cookie: %x", p)
	}
	if f.source != "" && l.sending(f.source, now) {
		t.Error("a caller the engine has not taken blocks others")
	}
	if up, again := r.called(l, from, nil, last, now); up == nil || string(again) != string(p) {
		t.Error("a packet that comes again must go on in the same form")
	}
	if _, pass := r.said(f, srtPacket(srtConclusion, 5, "")); !pass {
		t.Error("the caller must hear that it is in")
	}
	if r.arrived(l, from, []byte("a data packet"), now) == nil {
		t.Error("data must pass after the handshake")
	}
	return h.id
}

func TestSRTLimits(t *testing.T) {
	r, l := srtTestRelay(t)
	now, view := time.Now(), srtPacket(srtConclusion, 5, "read:live/open")
	n := 0
	for i := range maxSRTFlowsIP + 5 {
		if srtCall(t, r, l[8890], netip.AddrPortFrom(netip.MustParseAddr("10.1.1.9"), uint16(2000+i)), now, view) != "refused" {
			n++
		}
	}
	if n != maxSRTFlowsIP {
		t.Errorf("%d connections from one address", n)
	}
	from := netip.MustParseAddrPort("10.1.1.10:1")
	for _, cookie := range []string{"\x00\x00\x00\x00", "junk"} { // an address that is forged never sees the right one
		copy(field(view, atCookie), cookie)
		if up, _ := r.called(l[8890], from, nil, view, now); up != nil {
			t.Error("a caller with an unproven address got a connection")
		}
	}
	if r.arrived(l[8890], from, make([]byte, 1316), now) != nil || len(l[8890].flows) != maxSRTFlowsIP {
		t.Error("a stranger's data must not open a connection")
	}
	for i := range 3 * maxSRTCallersIP {
		srtCall(t, r, l[8890], from, now, srtPacket(srtConclusion, 5, fmt.Sprint("id", i)))
	}
	srtCall(t, r, l[8891], netip.MustParseAddrPort("10.1.1.52:9"), now, srtPacket(srtConclusion, 5, ""))
	if list := r.present(now); len(list) != maxSRTCallersIP+1 || list[len(list)-1].URL != "srtin://8891" || !list[0].Local {
		t.Errorf("one address must not fill the list: %d", len(list))
	}
}

func TestSRTComesBack(t *testing.T) {
	r, l := srtTestRelay(t, Channel{ID: "own", Enabled: true, URL: "srtin://8891"})
	from, now := netip.MustParseAddrPort("10.1.1.52:7000"), time.Now()
	call := func() string { return srtCall(t, r, l[8891], from, now, srtPacket(srtConclusion, 5, "")) }
	call()
	first := l[8891].flows[from]
	r.arrived(l[8891], from, append([]byte{0x80, 5}, make([]byte, 14)...), now) // the sender stops and starts at once, from the same port
	if len(r.present(now)) != 0 {
		t.Error("a stream that ended is listed")
	}
	if call() == "refused" || l[8891].flows[from] == first || len(r.present(now)) != 1 {
		t.Error("the new connection must be one of its own")
	}
	// The engine refuses somebody.
	if _, pass := r.said(l[8891].flows[from], srtPacket(1002, 5, "")); !pass || !l[8891].flows[from].over {
		t.Error("the caller must hear that it is refused")
	}
	// It loses its power and calls again from the same port.
	call()
	first = l[8891].flows[from]
	again := srtPacket(srtConclusion, 5, "")
	copy(field(again, atSocket), "next")
	if srtCall(t, r, l[8891], from, now, again) == "refused" || l[8891].flows[from] == first {
		t.Error("a sender that starts anew must not be taken for the one before")
	}
	l[8891].over = true
	if call() != "refused" {
		t.Error("a port that is closed took a connection")
	}
}

func TestSRTPortConflict(t *testing.T) {
	for addr, want := range map[string]int{"udp://0.0.0.0:8893": 8893, "udp://239.1.1.1:8893": 0, "srt://0.0.0.0:8894?mode=listener": 8894, "srt://10.1.1.5:8894": 0, "omt://PC (vMix)": 0, "srtin://8891": 0} {
		if got := unicastPort(addr); got != want {
			t.Errorf("%s: %d", addr, got)
		}
	}
	a, b := Channel{Name: "A", URL: "srtin://8893"}, Channel{Name: "B", URL: "udp://0.0.0.0:8893"}
	if checkSRT([]Channel{a, b}) == nil {
		t.Error("two channels need the same port in different ways")
	}
	if err := (&srtRelay{}).stepAside([]Channel{a}, []string{"udp://10.1.1.5:8892", "udp://10.1.1.5:8893"}); err == nil {
		t.Error("a search must not take the port of a channel")
	}
	b.URL = "udp://0.0.0.0:8894"
	if err := checkSRT([]Channel{a, b, a}); err != nil {
		t.Error(err)
	}
}

func TestSRTPublish(t *testing.T) {
	cfg := Config{Role: "master", EngineSecret: "s", Channels: []Channel{{ID: "a", Enabled: true, URL: "srtin://8891"}, {ID: "b", URL: "srtin://8892"}}}
	for source, want := range map[string]bool{"srtin://8891": true, "srtin://8892": false, "srtin://8893": false} {
		key, _ := pushedKey(cfg, source)
		if got := mayUse(cfg, authRequest{Action: "publish", Path: "in/" + key, Protocol: "srt", IP: "127.0.0.1"}); got != want {
			t.Errorf("%s: %v", source, got)
		}
	}
	internal := authRequest{User: engineUser, Password: "s", IP: "127.0.0.1", Action: "read", Path: "live/a"}
	if !mayUse(cfg, internal) {
		t.Error("the server's own programs must get in")
	}
	if internal.Protocol = "srt"; mayUse(cfg, internal) {
		t.Error("SRT always seems to come from this machine, so the internal password must not count there")
	}
}

func FuzzSRTHello(f *testing.F) {
	f.Add(srtPacket(srtConclusion, 5, "publish:in/x", srtKeyMaterial))
	f.Add(srtPacket(srtInduction, 4, ""))
	f.Fuzz(func(t *testing.T, p []byte) {
		if h, ok := readSRTHello(p); ok && h.version >= 5 {
			if again, ok := readSRTHello(withSRTID(p, "new")); !ok || again.id != "new" || again.encrypted != h.encrypted {
				t.Errorf("%x", p)
			}
		}
		srtShutdown(p)
	})
}

func TestUDPBuffer(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rmem_max")
	for text, want := range map[string]int{"": 0, "nonsense": 0, "212992\n": 212992, "16777216\n": 8 << 20} {
		os.WriteFile(file, []byte(text), 0o600)
		if got := udpBuffer(file); got != want {
			t.Errorf("%q: %d, want %d", text, got, want)
		}
	}
	if udpBuffer(file+"-missing") != 0 {
		t.Error("without a limit to read the size must stay the system's")
	}
}
