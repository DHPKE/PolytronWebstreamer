package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func aes3SDP(channels int) string {
	s := sampleStreams()["audio"]
	s.Codec, s.Channels = "AM824", channels
	return buildSDP(s)
}

func TestAES3Description(t *testing.T) {
	text := aes3SDP(4)
	for _, want := range []string{"a=rtpmap:97 AM824/48000/4\r\n", "channel-order=SMPTE2110.(AES3,AES3); IPMX"} {
		if !strings.Contains(text, want) {
			t.Errorf("%q is missing in\n%s", want, text)
		}
	}
	for channels, ok := range map[int]bool{2: true, 3: false, 6: true, 8: false} { // 8 do not fit into a packet
		s, err := tr10Stream(aes3SDP(channels), "audio")
		if (err == nil) != ok || err == nil && (!s.aes3() || s.Channels != channels) {
			t.Errorf("%d channels: %+v %v", channels, s, err)
		}
	}
	s, _ := tr10Stream(text, "audio")
	args := strings.Join(tr10StreamArgs(s), " ")
	if !strings.Contains(args, "--audio AM824") || !strings.Contains(args, "--channels 4") {
		t.Error(args)
	}
}

// The first AC-3 track is found also behind another one, but not one with another rate.
func TestDolbyTrack(t *testing.T) {
	video, mpeg := probeStream{CodecType: "video", CodecName: "h264"}, probeStream{CodecType: "audio", CodecName: "mp2", SampleRate: "48000"}
	ac3, slow := probeStream{CodecType: "audio", CodecName: "ac3", SampleRate: "48000"}, probeStream{CodecType: "audio", CodecName: "ac3", SampleRate: "44100"}
	for _, x := range []struct {
		streams []probeStream
		dolby   int
	}{{[]probeStream{video, mpeg}, 0}, {[]probeStream{video, ac3, ac3}, 1}, {[]probeStream{mpeg, video, ac3}, 2}, {[]probeStream{video, slow}, 0}} {
		if p, _ := describe(x.streams); p.dolby != x.dolby {
			t.Errorf("%+v: %d", x.streams, p.dolby)
		}
	}
	if m := mapDolby(Program{Number: 7, dolby: 2}); m != "0:p:7:a:1" {
		t.Error(m)
	}
	if m := mapDolby(Program{dolby: 1}); m != "0:a:0" {
		t.Error(m)
	}
}

func TestBurstsFrom(t *testing.T) {
	in := Channel{URL: tr10Scheme}
	in.TR10In.Audio.SDP = aes3SDP(2)
	plain, off := in, in
	plain.TR10In.Audio.SDP = soundSDP(2)
	off.TR10In.Audio.Off = true
	for _, x := range []struct {
		c    Channel
		p    Program
		from string
	}{{in, Program{}, "helper"}, {plain, Program{}, ""}, {off, Program{}, ""}, {Channel{URL: "udp://239.1.1.1:1234"}, Program{dolby: 1}, "ts"}, {Channel{URL: "udp://239.1.1.1:1234"}, Program{}, ""}} {
		if from := x.c.sendsBursts(x.p); from != x.from {
			t.Errorf("%s: %q, not %q", x.c.URL, from, x.from)
		}
	}
}

func TestSoundKind(t *testing.T) {
	for line, silent := range map[string]bool{`{"undecoded":0,"decoded":true}`: false, `{"undecoded":1,"decoded":true}`: false, `{"undecoded":1,"decoded":false}`: true, `{"undecoded":28,"decoded":false}`: true} {
		var e tr10Event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatal(err)
		}
		if name, problem := e.soundKind(); name == "" || (problem != "") != silent {
			t.Errorf("%s: %q %q", line, name, problem)
		}
	}
}

// Controllers see AES3 as what it is, and cannot swap its channels.
func TestAES3Nodes(t *testing.T) {
	n, m := soundNode(t)
	stages := func() (list []string) {
		n.refresh()
		n.mu.Lock()
		defer n.mu.Unlock()
		for _, s := range n.sound.stages {
			list = append(list, s.output)
		}
		return list
	}
	if list := strings.Join(stages(), " "); !strings.Contains(list, "sent-in") {
		t.Fatal(list)
	}
	m.store.update(func(c *Config) error { c.Channels[1].TR10.AES3 = true; return nil })
	if list := strings.Join(stages(), " "); strings.Contains(list, "sent-in") || !strings.Contains(list, "programme-in") {
		t.Error(list)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, s := range n.senders {
		if s.Key != "in/audio" {
			continue
		}
		f := n.flow(s)
		if _, depth := f["bit_depth"]; f["media_type"] != "audio/AM824" || depth {
			t.Errorf("%v", f)
		}
		text, _ := json.Marshal(n.senderCaps(s))
		if strings.Contains(string(text), "sample_depth") || !strings.Contains(string(text), "audio/AM824") {
			t.Errorf("%s", text)
		}
	}
}
