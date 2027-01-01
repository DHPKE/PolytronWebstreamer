package main

// SRT that arrives. MediaMTX takes an SRT stream only with the exact stream ID
// "publish:<path>" and closes every other connection without a word. So the
// ports belong to this relay: it reads the stream ID in the caller's
// handshake, lists the streams no channel uses yet, like the NDI and OMT
// sources, and gives the others the ID the engine wants. Everything else goes
// through as it is, viewers too; lost packets, delay and encryption stay a
// matter between the caller and the engine.

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	engineSRT = "127.0.0.1:8887"
	// On the first port the stream ID tells the streams apart, on the ports
	// after it the port alone does: one stream each, whatever its ID is.
	lastSRT   = 8899
	srtScheme = "srtin://" // srtin://8891 or srtin://8890/<stream ID>
)

const (
	maxSRTFlows     = 1024 // connections at a time on one port
	maxSRTFlowsIP   = 128  // of them from one address
	maxSRTCallers   = 100  // streams in the list
	maxSRTCallersIP = 20   // of them from one address
	maxSRTID        = 512
	srtCalling      = 15 * time.Second // a caller tries again every few seconds
	srtSilent       = 3 * time.Second  // a sender says something every second
	srtShaking      = 5 * time.Second  // the engine must have answered a caller
)

// normalizeSRTIn checks the part after srtin://.
func normalizeSRTIn(s string) (string, error) {
	port, id, _ := strings.Cut(s, "/")
	n, err := strconv.Atoi(port)
	if err != nil || n < portSRT || n > lastSRT {
		return "", fmt.Errorf("SRT streams arrive on the ports %d to %d", portSRT, lastSRT)
	}
	if len(id) > maxSRTID {
		return "", errors.New("this SRT stream ID is too long")
	}
	return srtSource(n, id), nil
}

// srtSource names a stream that arrives, as a channel's address.
func srtSource(port int, id string) string {
	if port != portSRT || id == "" {
		return srtScheme + strconv.Itoa(port)
	}
	return srtScheme + strconv.Itoa(port) + "/" + id
}

// pushedKey gives the key of the engine path in/<key> for channels something
// sends to. For SRT streams the relay found, only this server can work it out.
func pushedKey(cfg Config, addr string) (string, bool) {
	if key, ok := strings.CutPrefix(addr, pushScheme); ok {
		return key, true
	}
	if strings.HasPrefix(addr, srtScheme) {
		m := hmac.New(sha256.New, []byte(cfg.EngineSecret))
		m.Write([]byte(addr))
		return hex.EncodeToString(m.Sum(nil)[:12]), true
	}
	return "", false
}

// ---- the handshake (draft-sharabayko-srt, section 3.2.1) ----

const (
	srtHead       = 16 // of every packet
	srtHandshake  = 48 // of a handshake, without its extensions
	srtInduction  = 1
	srtConclusion = 0xffffffff

	extKey = 3 // the sender encrypts
	extID  = 5
)

// srtHandshakeType tells the kind of a handshake packet, 0 for all others.
func srtHandshakeType(p []byte) uint32 {
	if len(p) < srtHead+srtHandshake || p[0] != 0x80 || p[1] != 0 {
		return 0
	}
	return binary.BigEndian.Uint32(field(p, atType))
}

// field is one of the numbers of a handshake, by its place.
func field(p []byte, at int) []byte { return p[srtHead+at:][:4] }

const (
	atVersion = 0
	atKind    = 4 // encryption and extension field
	atFirst   = 8 // the first packet's number
	atType    = 20
	atSocket  = 24
	atCookie  = 28
)

// srtCookie is what a caller must repeat to show that it gets the answers
// sent to its address. Nothing is remembered before that.
func (r *srtRelay) cookie(from netip.AddrPort, now time.Time) uint32 {
	m := hmac.New(sha256.New, r.secret)
	fmt.Fprint(m, from, now.Unix()/64)
	return binary.BigEndian.Uint32(m.Sum(nil)) | 1
}

func (r *srtRelay) knows(from netip.AddrPort, p []byte, now time.Time) bool {
	c := binary.BigEndian.Uint32(field(p, atCookie))
	return c == r.cookie(from, now) || c == r.cookie(from, now.Add(-64*time.Second))
}

// welcome answers a caller's first packet.
func (r *srtRelay) welcome(from netip.AddrPort, p []byte, now time.Time) []byte {
	out := slices.Clone(p[:srtHead+srtHandshake])
	copy(out[12:16], field(p, atSocket)) // to whom
	binary.BigEndian.PutUint32(field(out, atVersion), 5)
	binary.BigEndian.PutUint32(field(out, atKind), 0x4a17) // "this is SRT"
	clear(field(out, atSocket))
	binary.BigEndian.PutUint32(field(out, atCookie), r.cookie(from, now))
	return out
}

// srtFirst makes the first packet to the engine from the last one of a caller.
func srtFirst(p []byte) []byte {
	out := slices.Clone(p[:srtHead+srtHandshake])
	binary.BigEndian.PutUint32(field(out, atVersion), 4)
	binary.BigEndian.PutUint32(field(out, atKind), 2)
	binary.BigEndian.PutUint32(field(out, atType), srtInduction)
	clear(field(out, atCookie))
	return out
}

func srtShutdown(p []byte) bool { return len(p) >= srtHead && p[0] == 0x80 && p[1] == 5 }

// srtHello is what the last handshake packet of a caller says.
type srtHello struct {
	caller    [2]uint32 // its number and where it begins to count: new for each connection
	version   uint32
	id        string
	encrypted bool
}

func readSRTHello(p []byte) (h srtHello, ok bool) {
	if srtHandshakeType(p) != srtConclusion {
		return h, false
	}
	h.caller = [2]uint32{binary.BigEndian.Uint32(field(p, atSocket)), binary.BigEndian.Uint32(field(p, atFirst))}
	h.version = binary.BigEndian.Uint32(p[srtHead:])
	if h.version < 5 {
		return h, true // older ones have no extensions
	}
	ok = eachSRTExtension(p, func(kind uint16, ext []byte) {
		switch kind {
		case extKey:
			h.encrypted = true
		case extID:
			id := slices.Clone(ext[4:])
			swapWords(id)
			h.id = strings.TrimRight(string(id), "\x00")
		}
	})
	return h, ok
}

// eachSRTExtension calls fn with every extension, its header included.
func eachSRTExtension(p []byte, fn func(kind uint16, ext []byte)) bool {
	rest := p[srtHead+srtHandshake:]
	for len(rest) > 0 {
		if len(rest) < 4 {
			return false
		}
		n := 4 + 4*int(binary.BigEndian.Uint16(rest[2:]))
		if n > len(rest) {
			return false
		}
		fn(binary.BigEndian.Uint16(rest), rest[:n])
		rest = rest[n:]
	}
	return true
}

// swapWords turns the text of a stream ID, which travels in words of four
// bytes that are the wrong way round.
func swapWords(b []byte) {
	for ; len(b) >= 4; b = b[4:] {
		b[0], b[1], b[2], b[3] = b[3], b[2], b[1], b[0]
	}
}

// withSRTID gives a caller's last handshake packet another stream ID.
func withSRTID(p []byte, id string) []byte {
	out := slices.Clone(p[:srtHead+srtHandshake])
	eachSRTExtension(p, func(kind uint16, ext []byte) {
		if kind != extID {
			out = append(out, ext...)
		}
	})
	text := make([]byte, (len(id)+3)/4*4)
	copy(text, id)
	swapWords(text)
	out = binary.BigEndian.AppendUint16(out, extID)
	out = binary.BigEndian.AppendUint16(out, uint16(len(text)/4))
	out = append(out, text...)
	out[srtHead+7] |= 4 // the extension field says that there is an ID
	return out
}

// srtRequest reads a stream ID as the engine does: what is asked for, and the
// path. Empty for one that the engine does not understand.
func srtRequest(id string) (action, path string) {
	if rest, ok := strings.CutPrefix(id, "#!::"); ok {
		action = "request"
		for _, kv := range strings.Split(rest, ",") {
			switch k, v, _ := strings.Cut(kv, "="); k {
			case "m":
				action = v
			case "r":
				path = v
			}
		}
		if action == "request" {
			action = "read"
		}
		return action, path
	}
	part := strings.SplitN(id, ":", 3)
	if len(part) < 2 || part[0] != "read" && part[0] != "publish" {
		return "", ""
	}
	return part[0], part[1]
}

// ---- the relay ----

type srtRelay struct {
	store  *Store
	ready  func(ctx context.Context, path string) bool
	secret []byte

	mu      sync.Mutex
	ports   map[int]*srtListener
	callers map[string]*srtCaller // by source and address
	trials  map[string]time.Time  // sources somebody looks at although no channel uses them
	aside   map[int]time.Time     // ports the search needs for something else
}

// srtCaller is a stream that wants to come in and may not, or not yet.
type srtCaller struct {
	source, ip, problem string
	at                  time.Time
}

type srtListener struct {
	conn  *net.UDPConn
	port  int
	over  bool
	flows map[netip.AddrPort]*srtFlow // guarded by srtRelay.mu
}

// srtFlow is one connection, from the caller's last handshake packet on.
type srtFlow struct {
	up     *net.UDPConn
	reply  []byte // see replyFrom
	hello  []byte // the caller's last handshake packet as the engine gets it
	cookie []byte // the engine's, once it has answered
	asked  srtHello
	source string // of a stream the relay found
	used   string // the channel a stream key belongs to
	wait   int    // the buffer the channel had then, see buffer.go
	engine uint32 // the engine's number of this connection
	live   bool   // the engine has taken it
	began  time.Time
	last   time.Time
	over   bool
}

var srtNet = &srtRelay{}

func (r *srtRelay) start(store *Store, ready func(context.Context, string) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.store, r.ready, r.secret = store, ready, []byte(randomHex(16))
	r.ports, r.callers, r.trials = map[int]*srtListener{}, map[string]*srtCaller{}, map[string]time.Time{}
	r.aside = map[int]time.Time{}
}

func (r *srtRelay) run(ctx context.Context) {
	for tick := time.NewTicker(time.Second); ; {
		r.sweep(time.Now())
		select {
		case <-ctx.Done():
			tick.Stop()
			r.mu.Lock()
			for _, l := range r.ports {
				l.close()
			}
			clear(r.ports)
			r.mu.Unlock()
			return
		case <-tick.C:
		}
	}
}

// unicastPort gives the port on which a channel's own program waits for a
// stream. Multicast does not need the port for itself.
func unicastPort(addr string) int {
	u, err := url.Parse(addr)
	if err != nil {
		return 0
	}
	switch u.Scheme {
	case "udp", "rtp":
		if net.ParseIP(u.Hostname()).IsMulticast() {
			return 0
		}
	case "srt":
		if u.Query().Get("mode") != "listener" {
			return 0
		}
	default:
		return 0
	}
	n, _ := strconv.Atoi(u.Port())
	return n
}

// srtPorts are those the relay listens on. An edge only has viewers.
func srtPorts(cfg Config) []int {
	list := []int{portSRT}
	if cfg.Role != "master" {
		return list
	}
	taken := map[int]bool{}
	for _, c := range cfg.Channels {
		taken[unicastPort(c.URL)] = true
	}
	for p := portSRT + 1; p <= lastSRT; p++ {
		if !taken[p] {
			list = append(list, p)
		}
	}
	return list
}

// checkSRT refuses two channels that need the same port in different ways.
func checkSRT(channels []Channel) error {
	for _, c := range channels {
		port := unicastPort(c.URL)
		if port < portSRT || port > lastSRT {
			continue
		}
		for _, o := range channels {
			if o.URL == srtSource(port, "") {
				return fmt.Errorf("%s and %s need the same port %d, one for SRT and one for something else", o.Name, c.Name, port)
			}
		}
	}
	return nil
}

// stepAside leaves ports to the search for a while, but not those of channels.
func (r *srtRelay) stepAside(channels []Channel, addrs []string) error {
	for _, a := range addrs {
		if err := checkSRT(append([]Channel{{Name: "the search", URL: a}}, channels...)); unicastPort(a) != 0 && err != nil {
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, a := range addrs {
		port := unicastPort(a)
		if l := r.ports[port]; l != nil && port != portSRT {
			r.aside[port] = time.Now().Add(time.Minute)
			l.close()
			delete(r.ports, port)
		}
	}
	return nil
}

func (r *srtRelay) sweep(now time.Time) {
	cfg := r.store.get()
	want := srtPorts(cfg)
	r.mu.Lock()
	defer r.mu.Unlock()
	for port, l := range r.ports {
		if !slices.Contains(want, port) {
			l.close()
			delete(r.ports, port)
		}
	}
	for _, port := range want {
		if r.ports[port] != nil || now.Before(r.aside[port]) {
			continue
		}
		conn, err := listenSRT(port)
		if err != nil {
			calmLog.print("SRT", err.Error())
			continue
		}
		l := &srtListener{conn: conn, port: port, flows: map[netip.AddrPort]*srtFlow{}}
		r.ports[port] = l
		go r.serve(l)
	}
	for s, until := range r.trials {
		if now.After(until) {
			delete(r.trials, s)
		}
	}
	for k, c := range r.callers {
		if now.Sub(c.at) > srtCalling {
			delete(r.callers, k)
		}
	}
	for _, l := range r.ports {
		for from, f := range l.flows {
			quiet := now.Sub(f.last)
			if f.over && quiet > time.Second || quiet > 10*time.Second || !f.live && now.Sub(f.began) > srtShaking ||
				f.source != "" && !r.wanted(cfg, f.source) {
				l.drop(from)
			} else if f.live && f.source != "" && srtWait(cfg, f.source, "") != f.wait {
				// Both sides agreed on the latency at the start, so the sender has to call again.
				l.conn.WriteMsgUDPAddrPort(srtEnd(f.asked.caller[0]), f.reply, from)
				f.up.Write(srtEnd(f.engine))
				l.drop(from)
			}
		}
	}
}

func listenSRT(port int) (*net.UDPConn, error) {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) (err error) {
		e := c.Control(func(fd uintptr) {
			// Each packet tells which address of this server was called. Without IPv6 the older option does.
			if err = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IPV6, syscall.IPV6_RECVPKTINFO, 1); err != nil {
				err = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_PKTINFO, 1)
			}
			// A multicast input on such a port has an address of its own. On the
			// first port a second server must notice that this one is there.
			if err == nil && port != portSRT {
				err = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
			}
		})
		return cmp.Or(e, err)
	}}
	pc, err := lc.ListenPacket(context.Background(), "udp", ":"+strconv.Itoa(port))
	if err != nil {
		return nil, err
	}
	conn := pc.(*net.UDPConn)
	conn.SetReadBuffer(8 << 20) // as much as the system allows
	conn.SetWriteBuffer(4 << 20)
	return conn, nil
}

// replyFrom makes the note that lets an answer leave from the address that was
// called: a caller ignores one from another address of this server.
func replyFrom(note []byte) []byte {
	list, err := syscall.ParseSocketControlMessage(note)
	if err != nil || len(list) != 1 {
		return nil
	}
	port := -1 // where the number of the network port stands; the routing table chooses it
	switch d := list[0].Data; {
	case len(d) == syscall.SizeofInet6Pktinfo && !net.IP(d[:16]).IsLinkLocalUnicast():
		port = 16
	case len(d) == syscall.SizeofInet4Pktinfo:
		port = 0
	}
	note = slices.Clone(note)
	if port >= 0 {
		clear(note[syscall.CmsgLen(0)+port:][:4])
	}
	return note
}

func (l *srtListener) close() {
	l.over = true
	l.conn.Close()
	for from := range l.flows {
		l.drop(from)
	}
}

func (l *srtListener) drop(from netip.AddrPort) {
	if f := l.flows[from]; f != nil {
		f.up.Close()
		delete(l.flows, from)
	}
}

// serve passes on what comes from outside.
func (r *srtRelay) serve(l *srtListener) {
	buf, note := make([]byte, 2048), make([]byte, 128)
	for {
		n, m, _, from, err := l.conn.ReadMsgUDPAddrPort(buf, note)
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			time.Sleep(10 * time.Millisecond) // it may stay, and must not use up a processor
			continue
		}
		p, now := buf[:n], time.Now()
		switch srtHandshakeType(p) {
		case srtInduction:
			l.conn.WriteMsgUDPAddrPort(r.welcome(from, p, now), replyFrom(note[:m]), from)
		case srtConclusion:
			if up, p := r.called(l, from, note[:m], p, now); up != nil {
				up.Write(p)
			}
		default:
			if up := r.arrived(l, from, p, now); up != nil {
				up.Write(p)
			}
		}
	}
}

// arrived tells where a packet goes that is not part of the handshake.
func (r *srtRelay) arrived(l *srtListener, from netip.AddrPort, p []byte, now time.Time) *net.UDPConn {
	r.mu.Lock()
	defer r.mu.Unlock()
	f := l.flows[from]
	if f == nil || !f.live {
		return nil
	}
	f.last = now
	if srtShutdown(p) {
		f.over = true
	}
	return f.up
}

// called decides about a caller, which says all about itself in the last
// packet of its handshake, and gives the packet for the engine.
func (r *srtRelay) called(l *srtListener, from netip.AddrPort, note, p []byte, now time.Time) (*net.UDPConn, []byte) {
	if !r.knows(from, p, now) {
		return nil, nil
	}
	hello, ok := readSRTHello(p)
	if !ok {
		return nil, nil
	}
	cfg := r.store.get() // before the lock: it waits while settings are written to the disk
	r.mu.Lock()
	defer r.mu.Unlock()
	if l.over {
		return nil, nil
	}
	if f := l.flows[from]; f != nil && !f.over && f.asked == hello {
		// It came again, because the answer is late or was lost.
		f.last = now
		if f.cookie == nil {
			return f.up, srtFirst(p)
		}
		return f.up, f.hello
	}
	l.drop(from)
	if !l.room(from) {
		return nil, nil
	}
	f := &srtFlow{reply: replyFrom(note), asked: hello, began: now, last: now, hello: slices.Clone(p)}
	id, ok := r.admit(cfg, l, from, f, now)
	if !ok {
		return nil, nil
	}
	if id != "" {
		f.hello = withSRTID(p, id)
	}
	f.wait = srtWait(cfg, f.source, hello.id)
	raiseSRTWait(f.hello, f.wait)
	up, err := net.Dial("udp", engineSRT)
	if err != nil {
		calmLog.print("SRT", err.Error())
		return nil, nil
	}
	f.up = up.(*net.UDPConn)
	f.up.SetReadBuffer(4 << 20)
	l.flows[from] = f
	go r.answer(l, from, f)
	return f.up, srtFirst(p)
}

// said handles what the engine says to a caller: a packet for the engine, or
// whether the caller gets it.
func (r *srtRelay) said(f *srtFlow, p []byte) (back []byte, pass bool) {
	kind := srtHandshakeType(p)
	if kind == 0 {
		return nil, true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch kind {
	case srtInduction: // the caller had its welcome long ago
		if f.cookie == nil {
			f.cookie = slices.Clone(field(p, atCookie))
			copy(field(f.hello, atCookie), f.cookie)
		}
		return f.hello, false
	case srtConclusion:
		f.live, f.engine = true, binary.BigEndian.Uint32(field(p, atSocket))
	default: // the engine refuses it
		f.over = true
	}
	return nil, true
}

func (l *srtListener) room(from netip.AddrPort) bool {
	if len(l.flows) >= maxSRTFlows {
		return false
	}
	same := 0
	for other := range l.flows {
		if other.Addr() == from.Addr() {
			same++
		}
	}
	return same < maxSRTFlowsIP
}

// admit decides whether a caller comes in, and with which stream ID (empty: its
// own). A stream no channel uses is written down.
func (r *srtRelay) admit(cfg Config, l *srtListener, from netip.AddrPort, f *srtFlow, now time.Time) (id string, ok bool) {
	hello := f.asked
	if l.port == portSRT {
		action, path := srtRequest(hello.id)
		if action == "read" || cfg.Role != "master" {
			return "", true // the engine asks who may watch
		}
		if action != "publish" {
			path = pushPath(hello.id) // perhaps only the stream key was entered
			id = "publish:" + path
		}
		if f.used = pushedChannel(cfg, path); f.used != "" {
			return id, true
		}
	}
	source, ip := srtSource(l.port, hello.id), plainIP(from)
	c := &srtCaller{source: source, ip: ip, at: now}
	switch {
	case len(hello.id) > maxSRTID || hasControl(hello.id) || strings.ToValidUTF8(hello.id, "") != hello.id:
		return "", false // no channel could be set to it
	case hello.version < 5:
		c.problem = "its SRT version is too old"
	case hello.encrypted:
		c.problem = "it is encrypted, remove the passphrase at the sender"
	case l.sending(source, now):
		c.problem = "another stream arrives in the same way, give each one a port or a stream ID of its own"
	case r.wanted(cfg, source):
		key, _ := pushedKey(cfg, source)
		f.source = source
		delete(r.callers, source+" "+ip)
		return "publish:" + pushPath(key), true
	}
	if r.callers[source+" "+ip] == nil {
		same := 0
		for _, o := range r.callers {
			if o.ip == ip {
				same++
			}
		}
		if len(r.callers) >= maxSRTCallers || same >= maxSRTCallersIP {
			return "", false
		}
	}
	r.callers[source+" "+ip] = c
	return "", false
}

func plainIP(a netip.AddrPort) string { return a.Addr().Unmap().WithZone("").String() }

// sending tells whether a stream is there already, so that two senders do not
// push each other out again and again.
func (l *srtListener) sending(source string, now time.Time) bool {
	for _, f := range l.flows {
		if f.live && !f.over && f.source == source && now.Sub(f.last) < srtSilent {
			return true
		}
	}
	return false
}

// wanted tells whether a channel receives a stream, or somebody looks at it.
func (r *srtRelay) wanted(cfg Config, source string) bool {
	if _, ok := r.trials[source]; ok {
		return true
	}
	return slices.ContainsFunc(cfg.Channels, func(c Channel) bool { return c.Enabled && c.URL == source })
}

// answer passes on what the engine says to one caller.
func (r *srtRelay) answer(l *srtListener, from netip.AddrPort, f *srtFlow) {
	buf := make([]byte, 2048)
	for {
		n, err := f.up.Read(buf)
		if err != nil {
			// The engine is away. The caller notices the silence and calls again.
			f.up.Close()
			r.mu.Lock()
			if l.flows[from] == f {
				delete(l.flows, from)
			}
			r.mu.Unlock()
			return
		}
		back, pass := r.said(f, buf[:n])
		if back != nil {
			f.up.Write(back)
		}
		if !pass {
			continue
		}
		l.conn.WriteMsgUDPAddrPort(buf[:n], f.reply, from)
	}
}

// ---- the list of streams ----

type srtFound struct {
	URL     string `json:"url"`
	From    string `json:"from"`  // the sender's name, if known, and address
	Local   bool   `json:"local"` // on a private network
	Problem string `json:"problem,omitempty"`
}

// sources lists the streams that arrive, used or not.
func (r *srtRelay) sources(ctx context.Context) []srtFound {
	deadline := time.Now().Add(4 * time.Second) // callers may just be pausing
	for {
		list := r.present(time.Now())
		if len(list) > 0 || ctx.Err() != nil || time.Now().After(deadline) {
			return list
		}
		select {
		case <-ctx.Done():
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func (r *srtRelay) present(now time.Time) []srtFound {
	list := []srtFound{}
	r.mu.Lock()
	for _, l := range r.ports {
		for from, f := range l.flows {
			if !f.live || f.over || now.Sub(f.last) > srtSilent {
				continue
			}
			if f.source != "" {
				list = append(list, srtFound{URL: f.source, From: plainIP(from)})
			} else if f.used != "" {
				list = append(list, srtFound{URL: srtSource(l.port, f.asked.id), From: plainIP(from), Problem: "the channel " + f.used + " receives it already, as an encoder"})
			}
		}
	}
	for _, c := range r.callers {
		if now.Sub(c.at) < srtCalling {
			list = append(list, srtFound{URL: c.source, From: c.ip, Problem: c.problem})
		}
	}
	r.mu.Unlock()
	for i, s := range list {
		ip, _ := netip.ParseAddr(s.From)
		list[i].Local = ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
		if name := omtNet.machine(s.From); name != "" {
			list[i].From = name + " (" + s.From + ")"
		}
	}
	slices.SortFunc(list, func(a, b srtFound) int {
		return cmp.Or(strings.Compare(a.URL, b.URL), strings.Compare(a.Problem, b.Problem), strings.Compare(a.From, b.From))
	})
	return list
}

// why tells what keeps a stream out that a channel waits for.
func (r *srtRelay) why(source string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.callers {
		if c.source == source && c.problem != "" && time.Since(c.at) < srtCalling {
			return "the SRT stream from " + c.ip + " cannot be used: " + c.problem
		}
	}
	return "waiting for the SRT stream, it does not arrive"
}

// look lets a stream in for a while although no channel uses it, so that the
// search can show its picture, and gives the engine path it arrives on.
func (r *srtRelay) look(ctx context.Context, source string) (string, error) {
	key, _ := pushedKey(r.store.get(), source)
	r.mu.Lock()
	r.trials[source] = time.Now().Add(time.Minute)
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	for !r.ready(ctx, pushPath(key)) {
		select {
		case <-ctx.Done():
			return "", errors.New("no signal")
		case <-time.After(300 * time.Millisecond):
		}
	}
	return pushPath(key), nil
}

// looksAt lets the engine take a stream the search looks at.
func (r *srtRelay) looksAt(cfg Config, key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for s := range r.trials {
		if k, _ := pushedKey(cfg, s); k == key {
			return true
		}
	}
	return false
}
