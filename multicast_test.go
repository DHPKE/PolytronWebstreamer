package main

import (
	"bytes"
	"net"
	"strings"
	"testing"
	"time"
)

func TestSplitGroup(t *testing.T) {
	good := []string{"239.255.20.1:5004", " 239.1.2.3:6000 ", "224.2.0.1:1024"}
	bad := []string{"239.255.20.1", "10.0.0.1:5004", "224.0.0.5:5004", "239.255.255.255:5004", "239.255.20.1:5005", "239.255.20.1:80", "x:5004"}
	for _, g := range good {
		if _, _, err := splitGroup(g, false); err != nil {
			t.Errorf("%q refused: %v", g, err)
		}
	}
	for _, g := range bad {
		if _, _, err := splitGroup(g, false); err == nil {
			t.Errorf("%q accepted", g)
		}
	}
}

func TestCheckMulticast(t *testing.T) {
	ch := []Channel{
		{ID: "a", Name: "A", URL: "udp://239.255.20.1:1234", Multicast: Multicast{Video: true, Audio: true}},
		{ID: "b", Name: "B", URL: "udp://224.2.2.1:1234", Multicast: Multicast{Video: true}},
		{ID: "c", Name: "C", URL: "udp://224.2.2.1:1236"},
	}
	if err := checkMulticast(ch, false); err != nil {
		t.Fatal(err)
	}
	// Automatic groups skip groups the server receives from or already sends to.
	if ch[0].Multicast.Group != "239.255.20.2:5004" || ch[1].Multicast.Group != "239.255.20.3:5004" {
		t.Errorf("groups %q %q", ch[0].Multicast.Group, ch[1].Multicast.Group)
	}
	if ch[0].Multicast.AudioGroup != "239.255.30.1:5004" || ch[2].Multicast.Group != "" {
		t.Errorf("audio %q, off channel %q", ch[0].Multicast.AudioGroup, ch[2].Multicast.Group)
	}
	// Groups stay as they are on the next check.
	if err := checkMulticast(ch, false); err != nil || ch[1].Multicast.Group != "239.255.20.3:5004" {
		t.Errorf("not stable: %v %q", err, ch[1].Multicast.Group)
	}
	// Like the Polytron: one group, several ports.
	ch[2].Multicast = Multicast{Video: true, Group: "239.255.20.3:5006"}
	if err := checkMulticast(ch, false); err != nil {
		t.Errorf("same group, other port: %v", err)
	}
	ch[2].Multicast.Group = "239.255.20.3:5004"
	if err := checkMulticast(ch, false); err == nil || !strings.Contains(err.Error(), "239.255.20.3:5004 is used by both B and C") {
		t.Errorf("an address used twice: %v", err)
	}
	// Sending to the input group on another port is fine, on the input port it loops.
	ch[2].Multicast.Group = "224.2.2.1:5004"
	if err := checkMulticast(ch, false); err != nil {
		t.Errorf("input group, other port: %v", err)
	}
	ch[2].Multicast.Group = "224.2.2.1:1234"
	if err := checkMulticast(ch, false); err == nil || !strings.Contains(err.Error(), "C sends to 224.2.2.1:1234, which B receives from") {
		t.Errorf("an input address: %v", err)
	}
	// RTCP takes the next port.
	ch[2].Multicast.Group = "224.2.2.1:1232"
	ch[1].URL = "udp://224.2.2.1:1233"
	if err := checkMulticast(ch, false); err == nil || !strings.Contains(err.Error(), "224.2.2.1:1233") {
		t.Errorf("the RTCP port: %v", err)
	}
	ch[1].URL = "udp://224.2.2.1:1234"
	ch[2].Multicast.Group = ""
	// A channel added later whose input is an output.
	added := append(ch[:3:3], Channel{ID: "d", Name: "D", URL: "udp://239.255.20.3:5004"})
	if err := checkMulticast(added, false); err == nil || !strings.Contains(err.Error(), "which D receives from") {
		t.Errorf("an input on an output: %v", err)
	}
}

func TestSAP(t *testing.T) {
	c := Channel{ID: "news", Name: "News", Multicast: Multicast{Video: true, Group: "239.255.20.1:5004", Audio: true, AudioGroup: "239.255.30.1:5004"}}
	v, err := sdpVideo(c, "server1", "10.0.0.5", 8)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"v=0\r\n", "s=News\r\n", "c=IN IP4 239.255.20.1/8\r\n", "m=video 5004 RTP/AVP 33\r\n", "a=rtpmap:33 MP2T/90000\r\n", " IN IP4 10.0.0.5\r\n"} {
		if !strings.Contains(v.sdp, line) {
			t.Errorf("video SDP lacks %q:\n%s", line, v.sdp)
		}
	}
	a, _ := sdpAudio(c, "server1", "10.0.0.5", 8, "")
	for _, line := range []string{"m=audio 5004 RTP/AVP 97\r\n", "a=rtpmap:97 L24/48000/2\r\n", "a=ptime:1\r\n", "a=ts-refclk:ptp=traceable\r\n", "a=mediaclk:direct=0\r\n"} {
		if !strings.Contains(a.sdp, line) {
			t.Errorf("audio SDP lacks %q:\n%s", line, a.sdp)
		}
	}
	a2, _ := sdpAudio(c, "server1", "10.0.0.5", 8, "00-1D-C1-FF-FE-12-34-56:0")
	if !strings.Contains(a2.sdp, "a=ts-refclk:ptp=IEEE1588-2008:00-1D-C1-FF-FE-12-34-56:0\r\n") {
		t.Errorf("PTP clock missing:\n%s", a2.sdp)
	}

	p := sapPacket(v, false)
	if p[0] != 0x20 || !bytes.Equal(p[4:8], net.IPv4(10, 0, 0, 5).To4()) || !bytes.HasPrefix(p[8:], []byte("application/sdp\x00v=0")) {
		t.Errorf("announcement header % x", p[:24])
	}
	if d := sapPacket(v, true); d[0] != 0x24 || !bytes.Equal(d[1:], p[1:]) {
		t.Errorf("deletion differs in more than the flag")
	}
	if sapAddress(v.group).String() != "239.255.255.255" {
		t.Errorf("announced to %s", sapAddress(v.group))
	}

	// Same session, same ID; a renamed channel gets a new version and hash.
	v2, _ := sdpVideo(c, "server1", "10.0.0.5", 8)
	c.Name = "News 2"
	v3, _ := sdpVideo(c, "server1", "10.0.0.5", 8)
	if v2.sdp != v.sdp || v3.sdp == v.sdp || !bytes.Equal(sapPacket(v2, false)[2:4], p[2:4]) || bytes.Equal(sapPacket(v3, false)[2:4], p[2:4]) {
		t.Errorf("hash or version not stable")
	}
	if strings.Fields(strings.Split(v3.sdp, "\r\n")[1])[1] != strings.Fields(strings.Split(v.sdp, "\r\n")[1])[1] {
		t.Errorf("session ID changed with the name")
	}
}

func TestPCMBuffer(t *testing.T) {
	b := &pcmBuffer{}
	out := make([]byte, aes67Packet)
	b.data = bytes.Repeat([]byte{1}, aes67Start-1)
	if !b.take(out) || b.playing || out[0] != 0 {
		t.Fatal("played before the buffer was filled")
	}
	b.data = append(b.data, 2)
	if !b.take(out) || !b.playing || out[0] != 1 {
		t.Fatal("did not start")
	}
	// A source a little too fast: after a second the extra is skipped, at most 1 %.
	b.data = make([]byte, 100*msBytes)
	b.low, b.packets = len(b.data), 0
	before := len(b.data)
	for range 2000 {
		b.data = append(b.data, make([]byte, aes67Packet)...)
		b.take(out)
	}
	// 480 frames in the second after the first check, and the first of the next.
	if got := (before - len(b.data)) / aes67Frame; got != aes67MaxFix+1 {
		t.Errorf("skipped %d sample frames", got)
	}
	// Far too much after a stall: jump.
	b.data = make([]byte, aes67TooMuch+1)
	b.take(out)
	if len(b.data) != aes67Start-aes67Packet || len(b.data)%aes67Frame != 0 {
		t.Errorf("after a jump %d bytes buffered", len(b.data))
	}
	b.done = true
	if b.take(out) {
		t.Error("kept going after the input ended")
	}
}

func TestTAIOffset(t *testing.T) {
	if d := taiNow().Sub(time.Now()); d < 36*time.Second || d > 38*time.Second {
		t.Errorf("TAI is %v ahead of UTC", d)
	}
}

func TestRTPTimestamp(t *testing.T) {
	tm := time.Date(2026, 12, 22, 12, 0, 0, 500_000_000, time.UTC)
	want := uint32((tm.Unix()*48000 + 24000) % (1 << 32))
	if got := rtpTimestamp(tm); got != want {
		t.Errorf("got %d, want %d", got, want)
	}
}
