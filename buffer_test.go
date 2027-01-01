package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"strings"
	"testing"
	"time"
)

func TestBufferSettings(t *testing.T) {
	for b, good := range map[Buffers]bool{{}: true, {Input: 5000, WebRTC: 1000, HLS: 8000, SRT: 5000}: true, {Input: 5001}: false,
		{Input: -1}: false, {WebRTC: 1001}: false, {HLS: 500}: false, {SRT: 70000}: false} {
		if (b.check() == nil) != good {
			t.Errorf("%+v: %v", b, b.check())
		}
	}
	c := Channel{Buffers: Buffers{Input: 500, HLS: 6000}}
	if json.Unmarshal([]byte(`{"buffers":{"input":0}}`), &c); c.Buffers != (Buffers{HLS: 6000}) {
		t.Error("fields that are missing must keep their value:", c.Buffers)
	}
	for addr, want := range map[string]string{"srt://a:1": "srt://a:1?latency=500000", "srt://a:1?mode=caller": "srt://a:1?mode=caller&latency=500000",
		"srt://a:1?latency=90": "srt://a:1?latency=90", "udp://1.2.3.4:5": "udp://1.2.3.4:5"} {
		if got := withSRTWait(addr, 500); got != want {
			t.Error(got)
		}
	}
	for url, want := range map[string]int{"srtin://8891": 400, "srt://a:1": 400, "udp://1.2.3.4:5": 2000, "push://x": 2000, "ndi://A (B)": 2000} {
		if c := (Channel{URL: url, Buffers: Buffers{Input: 2000}}); c.hold() != want || (Channel{URL: url}).hold() != 0 {
			t.Error(url)
		}
	}
}

func TestSRTWait(t *testing.T) {
	hello := func(recv, send uint16) []byte {
		e := []byte{0, extHello, 0, 3, 0, 1, 4, 1, 0, 0, 0, 0xbf}
		return binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(e, recv), send)
	}
	for _, v := range []struct{ recv, send, wait, r, s int }{{120, 200, 400, 400, 400}, {0, 500, 400, 400, 500}, {120, 120, 0, 120, 120}} {
		p := srtPacket(srtConclusion, 5, "x", hello(uint16(v.recv), uint16(v.send)))
		raiseSRTWait(p, v.wait)
		n := 0
		eachSRTExtension(p, func(kind uint16, ext []byte) {
			if kind == extHello {
				n++
				if r, s := binary.BigEndian.Uint16(ext[12:]), binary.BigEndian.Uint16(ext[14:]); int(r) != v.r || int(s) != v.s {
					t.Error(v, r, s)
				}
			}
		})
		if n != 1 {
			t.Fatal("the packet has no hello")
		}
	}
	cfg := Config{Channels: []Channel{{ID: "a", Enabled: true, URL: "srtin://8891", Buffers: Buffers{Input: 300, SRT: 700}}}}
	if srtWait(cfg, "srtin://8891", "") != 300 || srtWait(cfg, "", "read:live/a:::key=x") != 700 || srtWait(cfg, "", "publish:live/a") != 0 || srtWait(cfg, "srtin://8892", "") != 0 {
		t.Error("the wrong buffer")
	}
}

// pacePlay runs a stream of 50 pictures a second through the clock; arrive
// gives when a picture comes. It returns the pauses on the way out over 60 ms,
// and the delay at the end.
func pacePlay(wait float64, n int, arrive func(i int) float64) (pauses []float64, delay float64) {
	c := paceClock{wait: wait}
	out, now := 0., 0.
	for i := range n {
		now = math.Max(now, arrive(i))
		next := math.Max(math.Max(out, c.due(float64(i)*20, now)), now)
		if i > 0 && next-out > 60 {
			pauses = append(pauses, math.Round(next-out))
		}
		out = next
	}
	return pauses, out - arrive(n-1)
}

func TestPaceClock(t *testing.T) {
	at := func(i int) float64 { return float64(i) * 20 }
	// A pause in which the network holds everything back and then delivers it at once.
	held := func(from, ms float64) func(int) float64 {
		return func(i int) float64 {
			if t := at(i); t >= from && t < from+ms {
				return from + ms
			} else {
				return t
			}
		}
	}
	if p, d := pacePlay(1000, 3000, held(20000, 800)); len(p) != 0 || math.Abs(d-1000) > 30 {
		t.Error("a pause shorter than the buffer must not show:", p, d)
	}
	if p, d := pacePlay(1000, 3000, held(20000, 1200)); len(p) != 1 || p[0] > 1300 || d < 1000 || d > 2250 {
		t.Error("a longer one shows once:", p, d)
	}
	// The sender itself stood still and goes on where it was.
	if p, d := pacePlay(1000, 3000, func(i int) float64 {
		if at(i) >= 20000 {
			return at(i) + 1200
		}
		return at(i)
	}); len(p) != 1 || math.Abs(d-1000) > 30 {
		t.Error("the buffer must be full again after one pause:", p, d)
	}
	// Uneven all the time, and for ten hours with clocks that differ by 0.01 %.
	// Packets keep their order, so even the earliest ones are late by something.
	r := rand.New(rand.NewPCG(1, 2))
	for _, drift := range []float64{0, .0001, -.0001} {
		p, d := pacePlay(500, 50*3600*10, func(i int) float64 { return at(i)*(1+drift) + r.Float64()*400 })
		if len(p) != 0 || d < 50 || d > 850 {
			t.Error("drift", drift, len(p), d)
		}
	}
	// The beginning comes faster than it plays, as with HLS.
	if p, d := pacePlay(500, 6000, func(i int) float64 { return math.Max(0, at(i)-6000) }); len(p) != 0 || d > 560 {
		t.Error("what was waiting at the start must not stay as a delay:", p, d)
	}
	// The stream's time jumps.
	c := paceClock{wait: 300}
	for i := range 200 {
		c.due(at(i), at(i))
	}
	for _, jump := range []float64{5e7, 100} {
		if d := c.due(jump, 5000); math.Abs(d-5300) > 1 {
			t.Error("after a jump", d)
		}
	}
}

// rtmpBytes makes a stream as FFmpeg sends it: chunks of a size that changes,
// short headers and times that need four bytes.
func rtmpBytes(start uint32, n int) (raw []byte, stamps []uint32) {
	b := bytes.Repeat([]byte{7}, 1537+1536)
	chunk := 128
	msg := func(format, id byte, kind byte, stamp uint32, body []byte) {
		b = append(b, format<<6|id)
		three := min(stamp, 0xffffff)
		if format < 3 {
			b = append(b, byte(three>>16), byte(three>>8), byte(three))
		}
		if format < 2 {
			b = append(b, byte(len(body)>>16), byte(len(body)>>8), byte(len(body)), kind)
		}
		if format == 0 {
			b = append(b, 1, 0, 0, 0)
		}
		for i := 0; ; i++ {
			if stamp >= 0xffffff {
				b = binary.BigEndian.AppendUint32(b, stamp)
			}
			part := min(chunk, len(body))
			b = append(b, body[:part]...)
			if body = body[part:]; len(body) == 0 {
				return
			}
			b = append(b, 3<<6|id)
		}
	}
	msg(0, 3, 20, 0, make([]byte, 300))
	msg(0, 2, 1, 0, []byte{0, 0, 0xea, 0x60})
	chunk = 60000
	msg(0, 4, 18, 0, make([]byte, 200))
	for i := range n {
		at := start + uint32(i)*20
		stamps = append(stamps, at)
		if i == 0 {
			msg(0, 6, 9, at, make([]byte, 150000))
		} else {
			msg(1, 6, 9, 20, make([]byte, 1000+i*700))
		}
		if i == 0 {
			msg(0, 5, 8, at, make([]byte, 90))
		} else if i == 1 {
			msg(1, 5, 8, 20, make([]byte, 90))
		} else {
			msg(3, 5, 8, 0, make([]byte, 90))
		}
		stamps = append(stamps, at)
	}
	return b, stamps
}

func TestRTMPReader(t *testing.T) {
	for _, start := range []uint32{0, 0xfffff0, 0xffffff00} {
		raw, want := rtmpBytes(start, 120)
		s := rtmpReader{r: bufio.NewReader(bytes.NewReader(raw[3073:])), chunk: 128, streams: map[int]*rtmpStream{}}
		var got []byte
		var stamps []uint32
		for {
			b, kind, at, err := s.next()
			if err != nil {
				break
			}
			got = append(got, b...)
			if kind == 8 || kind == 9 {
				stamps = append(stamps, at)
			}
		}
		if !bytes.Equal(got, raw[3073:]) || len(stamps) != len(want) {
			t.Fatal(start, len(got), len(raw)-3073, len(stamps), len(want))
		}
		for i := range want {
			if stamps[i] != want[i] {
				t.Fatal(start, i, stamps[i], want[i])
			}
		}
	}
}

func FuzzRTMPReader(f *testing.F) {
	raw, _ := rtmpBytes(0xfffff0, 3)
	f.Add(raw[3073:])
	f.Fuzz(func(t *testing.T, p []byte) {
		s := rtmpReader{r: bufio.NewReader(bytes.NewReader(p)), chunk: 128, streams: map[int]*rtmpStream{}}
		for got := []byte{}; ; {
			b, _, _, err := s.next()
			if err != nil {
				return
			}
			if got = append(got, b...); !bytes.HasPrefix(p, got) {
				t.Fatal("bytes were changed")
			}
		}
	})
}

// Everything arrives unchanged, later by the buffer, and the connection ends on both sides.
func TestPacer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := Channel{ID: "a", URL: "push://x", Buffers: Buffers{Input: 400}}
	args := []string{"-f", "flv", "rtmp://127.0.0.1:1935/live/a?user=u"}
	if err := paceOutput(ctx, c, args); err != nil || !strings.HasSuffix(args[2], "/live/a?user=u") || strings.Contains(args[2], ":1935/") {
		t.Fatal(err, args)
	}
	port, err := startPacer(ctx, 400, ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", (&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}).String())
	if err != nil {
		t.Fatal(err)
	}
	up, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := rtmpBytes(0, 20)
	began := time.Now()
	go conn.Write(raw)
	up.SetReadDeadline(time.Now().Add(10 * time.Second))
	head := make([]byte, 3073+300)
	if _, err := io.ReadFull(up, head); err != nil || time.Since(began) > 300*time.Millisecond {
		t.Fatal("commands must not wait", err, time.Since(began))
	}
	rest := make([]byte, len(raw)-len(head))
	if _, err := io.ReadFull(up, rest); err != nil || !bytes.Equal(append(head, rest...), raw) {
		t.Fatal("not the same bytes", err)
	}
	if d := time.Since(began); d < 380*time.Millisecond || d > 2*time.Second {
		t.Error("the stream came after", d)
	}
	up.Write([]byte("answer"))
	back := make([]byte, 6)
	if _, err := io.ReadFull(conn, back); err != nil || string(back) != "answer" {
		t.Error(err)
	}
	cancel()
	if _, err := up.Read(back); err == nil {
		t.Error("the connection to the engine must end")
	}
}
