package main

// Buffers even out a connection that delivers unevenly, for the price of a
// longer delay. Each one sits where it can help:
//
//   - Input: between the network and everything else, so every output profits.
//     The server holds the stream (pacer). For SRT it is mainly the protocol's
//     own latency, in which lost packets are sent again.
//   - WebRTC and HLS: in the player (player.js).
//   - SRT output: the latency of the viewer's connection.
//
// RTMP and RTSP viewers set it in their own player; NDI, OMT, TR-10 and
// multicast have no place for it besides the input's.

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strings"
	"sync"
	"time"
)

// Buffers of a channel in milliseconds, 0 is the usual: none for the input,
// 200 for WebRTC (see player.js), two segments for HLS, what the player asks
// for with SRT.
type Buffers struct {
	Input  int `json:"input,omitempty"`
	WebRTC int `json:"webrtc,omitempty"`
	HLS    int `json:"hls,omitempty"`
	SRT    int `json:"srt,omitempty"`
}

func (b Buffers) check() error {
	for _, v := range []struct {
		name          string
		ms, low, high int
	}{{"the input", b.Input, 20, 5000}, {"WebRTC", b.WebRTC, 20, 1000}, {"HLS", b.HLS, 2000, 8000}, {"SRT", b.SRT, 20, 5000}} {
		if v.ms != 0 && (v.ms < v.low || v.ms > v.high) {
			return fmt.Errorf("the buffer for %s must be between %d and %d ms", v.name, v.low, v.high)
		}
	}
	return nil
}

// viewers leaves out what only the master needs to know.
func (b Buffers) viewers() Buffers {
	b.Input = 0
	return b
}

// ---- SRT ----

// withSRTWait sets the latency an SRT address of FFmpeg asks for.
func withSRTWait(addr string, ms int) string {
	if ms == 0 || !strings.HasPrefix(addr, "srt://") || strings.Contains(addr, "latency=") {
		return addr
	}
	mark := "?"
	if strings.Contains(addr, "?") {
		mark = "&"
	}
	return addr + mark + fmt.Sprintf("latency=%d", ms*1000)
}

const extHello = 1 // the handshake extension with version, flags and the two latencies

// raiseSRTWait raises the latencies in a caller's last handshake packet. Both
// sides then take the larger one of what each asks for, so the engine's answer
// brings it to the caller too.
func raiseSRTWait(p []byte, ms int) {
	eachSRTExtension(p, func(kind uint16, ext []byte) {
		if kind != extHello || len(ext) < 16 {
			return
		}
		for _, w := range [][]byte{ext[12:14], ext[14:16]} { // receiving, sending
			if int(binary.BigEndian.Uint16(w)) < ms {
				binary.BigEndian.PutUint16(w, uint16(ms))
			}
		}
	})
}

// srtWait gives the buffer that belongs to a connection: of the channel a
// stream goes to, or of the channel a viewer asks for.
func srtWait(cfg Config, source, id string) int {
	action, path := srtRequest(id)
	for _, c := range cfg.Channels {
		if source != "" {
			if c.Enabled && c.URL == source {
				return c.Buffers.Input
			}
		} else if action == "read" && path == mainPath(c.ID) {
			return c.Buffers.SRT
		}
	}
	return 0
}

// srtEnd makes the packet that ends a connection.
func srtEnd(socket uint32) []byte {
	p := make([]byte, srtHead+4)
	p[0], p[1] = 0x80, 5
	binary.BigEndian.PutUint32(p[12:], socket)
	return p
}

// ---- the input ----

// hold tells how long the server itself holds the input back. SRT bridges what
// the network does, but repeats the sender's own rhythm exactly, and MPEG-TS
// can come in lumps of 0.3 s. So a part is needed there too.
func (c Channel) hold() int {
	if strings.HasPrefix(c.URL, srtScheme) || strings.HasPrefix(c.URL, "srt://") {
		return min(c.Buffers.Input, 400)
	}
	return c.Buffers.Input
}

// paceClock works out when a picture or sound goes on. The sender's clock and
// ours differ a little and there is no common time, so what counts is how
// early the earliest packets of the last seconds came.
type paceClock struct {
	wait    float64 // ms
	started bool
	began   float64
	now     float64
	stamp   float64
	base    float64 // our time minus the stream's, for a packet that came without delay
	turn    float64 // when low began
	low     float64 // the earliest since then, and in the time before
	before  float64
}

const (
	paceSettle = 2000.  // ms in which an input may still deliver what it had waiting
	paceWindow = 15000. // ms
	paceSlew   = .003   // how much faster or slower the stream runs to come back to its delay
)

func (c *paceClock) set(off, now float64) {
	c.base, c.low, c.before, c.turn = off, off, off, now
}

// due gives the time for a packet with this stamp that arrived now.
func (c *paceClock) due(stamp, now float64) float64 {
	off := now - stamp
	step := (now - c.now) * paceSlew
	if d := stamp - c.stamp; !c.started || d < -1000 || d > 10000 {
		c.started, c.began = true, now
		c.set(off, now)
	}
	c.stamp, c.now = stamp, now
	if now-c.turn > paceWindow {
		c.before, c.low, c.turn = c.low, off, now
	}
	c.low = math.Min(c.low, off)
	switch {
	case off > c.base+c.wait+20:
		// The pause was longer than the buffer. Fill it again in the same
		// pause, instead of a second one or none until the next trouble.
		c.set(off, now)
		c.began = now - paceSettle
	case now-c.began < paceSettle:
		c.base = math.Min(c.base, off)
	default:
		c.base += math.Max(-step, math.Min(step, math.Min(c.low, c.before)-c.base))
	}
	return c.base + stamp + c.wait
}

// pacer stands between FFmpeg and the engine on the way of one RTMP
// connection. It passes every byte on unchanged, only later.
type pacer struct {
	clock paceClock
	zero  time.Time

	mu    sync.Mutex
	queue []paced
	bytes int
	wake  chan struct{}
}

type paced struct {
	raw []byte
	due float64
}

// maxPaced is how much one channel may hold: 5 s at 80 Mbit/s.
const maxPaced = 50 << 20

// startPacer listens until ctx ends and gives the port FFmpeg sends to.
func startPacer(ctx context.Context, wait int, engine string) (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	context.AfterFunc(ctx, func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				up, err := net.DialTimeout("tcp", engine, 5*time.Second)
				if err != nil {
					conn.Close()
					return
				}
				both := func() { conn.Close(); up.Close() }
				stop := context.AfterFunc(ctx, both)
				defer stop()
				defer both()
				go func() { io.Copy(conn, up); both() }()
				p := &pacer{clock: paceClock{wait: float64(wait)}, zero: time.Now(), wake: make(chan struct{}, 1)}
				done := make(chan struct{})
				defer close(done)
				go func() { p.send(up, done); both() }()
				p.read(bufio.NewReaderSize(conn, 64<<10))
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// paceOutput sends the stream of an input through a pacer.
func paceOutput(ctx context.Context, c Channel, args []string) error {
	engine := fmt.Sprintf("127.0.0.1:%d", portRTMP)
	for i, a := range args {
		if rest, ok := strings.CutPrefix(a, "rtmp://"+engine+"/"); ok {
			port, err := startPacer(ctx, c.hold(), engine)
			if err != nil {
				return err
			}
			args[i] = fmt.Sprintf("rtmp://127.0.0.1:%d/%s", port, rest)
			return nil
		}
	}
	if needsStream(Config{}, c) {
		calmLog.print(c.ID+" input", "the buffer works only with H.264 and H.265, set Video conversion to Automatic")
	}
	return nil
}

func (p *pacer) ms() float64 { return float64(time.Since(p.zero)) / 1e6 }

func (p *pacer) add(raw []byte, due float64) {
	p.mu.Lock()
	p.queue = append(p.queue, paced{raw, due})
	p.bytes += len(raw)
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *pacer) send(up net.Conn, done chan struct{}) {
	timer := time.NewTimer(time.Hour)
	for {
		p.mu.Lock()
		var wait float64 = 3.6e6
		var raw []byte
		if len(p.queue) > 0 {
			if wait = p.queue[0].due - p.ms(); wait <= 0 || p.bytes > maxPaced {
				raw = p.queue[0].raw
				p.queue[0].raw = nil
				p.queue = p.queue[1:]
				p.bytes -= len(raw)
			}
		}
		p.mu.Unlock()
		if raw != nil {
			up.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if _, err := up.Write(raw); err != nil {
				return
			}
			continue
		}
		timer.Reset(time.Duration(wait * 1e6))
		select {
		case <-done:
			return
		case <-timer.C:
		case <-p.wake:
		}
	}
}

// read takes the connection apart into RTMP messages, whose time decides.
func (p *pacer) read(r *bufio.Reader) error {
	for _, n := range []int{1537, 1536} { // the handshake
		b := make([]byte, n)
		if _, err := io.ReadFull(r, b); err != nil {
			return err
		}
		p.add(b, 0)
	}
	s := rtmpReader{r: r, chunk: 128, streams: map[int]*rtmpStream{}}
	var stamp int64 // does not wrap
	var last uint32
	for {
		raw, kind, at, err := s.next()
		if err != nil {
			return err
		}
		due := 0. // commands follow what came before them
		if kind == 8 || kind == 9 {
			stamp += int64(int32(at - last))
			last = at
			due = p.clock.due(float64(stamp), p.ms())
		}
		p.add(raw, due)
	}
}

type rtmpStream struct {
	length, got int
	kind        byte
	stamp, step uint32
	long        bool // its time does not fit into three bytes
}

type rtmpReader struct {
	r       *bufio.Reader
	chunk   int
	streams map[int]*rtmpStream
}

var errRTMP = errors.New("not an RTMP stream")

// next gives the bytes of the next message (or of several that are mixed),
// with the kind and time of the one that ended last.
func (s *rtmpReader) next() (raw []byte, kind byte, stamp uint32, err error) {
	take := func(n int) []byte {
		at := len(raw)
		raw = append(raw, make([]byte, n)...)
		if err == nil {
			_, err = io.ReadFull(s.r, raw[at:])
		}
		return raw[at:]
	}
	for open := 0; ; {
		first := take(1)[0]
		id := int(first & 63)
		switch id {
		case 0:
			id = 64 + int(take(1)[0])
		case 1:
			b := take(2)
			id = 64 + int(b[0]) + int(b[1])<<8
		}
		c := s.streams[id]
		if c == nil {
			if first>>6 != 0 || len(s.streams) > 64 {
				return raw, 0, 0, errors.Join(err, errRTMP)
			}
			c = &rtmpStream{}
			s.streams[id] = c
		}
		size := [4]int{11, 7, 3, 0}[first>>6]
		h := take(size)
		if size >= 3 {
			c.step = uint32(h[0])<<16 | uint32(h[1])<<8 | uint32(h[2])
			c.long = c.step == 0xffffff
		}
		if size >= 7 {
			c.length, c.kind = int(h[3])<<16|int(h[4])<<8|int(h[5]), h[6]
		}
		if c.long {
			if b := take(4); size >= 3 {
				c.step = binary.BigEndian.Uint32(b)
			}
		}
		if c.got == 0 {
			open++
			if first>>6 == 0 {
				c.stamp = c.step
			} else {
				c.stamp += c.step
			}
		}
		n := min(s.chunk, c.length-c.got)
		if err != nil || n < 0 {
			return raw, 0, 0, errors.Join(err, errRTMP)
		}
		body := take(n)
		if err != nil {
			return raw, 0, 0, err
		}
		if c.kind == 1 && c.got == 0 && n >= 4 {
			if s.chunk = int(binary.BigEndian.Uint32(body) & 0x7fffffff); s.chunk == 0 {
				return raw, 0, 0, errRTMP
			}
		}
		if c.got += n; c.got == c.length {
			c.got = 0
			open--
		}
		if open == 0 {
			return raw, c.kind, c.stamp, nil
		}
	}
}
