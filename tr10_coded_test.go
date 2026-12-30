package main

import (
	"io"
	"slices"
	"strings"
	"testing"
)

func TestTR10Levels(t *testing.T) {
	for _, x := range []struct {
		codec string
		f     tr10Format
		kbit  int
		want  string
	}{
		{"h264", tr10Format{1920, 1080, 60, 1}, 12000, "4.2"},
		{"h264", tr10Format{1920, 1080, 30, 1}, 12000, "4"},
		{"h264", tr10Format{1920, 1080, 30, 1}, 40000, "4.1"},
		{"h264", tr10Format{1280, 720, 50, 1}, 5000, "3.2"},
		{"h264", tr10Format{3840, 2160, 60000, 1001}, 50000, "5.2"},
		{"h265", tr10Format{1920, 1080, 60, 1}, 8000, "4.1"},
		{"h265", tr10Format{1920, 1080, 25, 1}, 4000, "4"},
		{"h265", tr10Format{3840, 2160, 60, 1}, 30000, "5.1"},
	} {
		if got := codedLevelName(x.codec, tr10Level(x.codec, x.f, x.kbit)); got != x.want {
			t.Errorf("%+v: %s", x, got)
		}
	}
}

func TestTR10CodedNames(t *testing.T) {
	for id, want := range map[string]string{"42E01F": "BaselineConstrained 3.1", "4D0028": "Main 4", "640028": "High 4", "640C2A": "HighConstrained 4.2",
		"7A0028": "High-422 4", "42F00B": "BaselineConstrained 1b", "xyz": " ", "": " "} {
		s := StreamInfo{Codec: "h264", ProfileLevelID: id}
		if nameCoded(&s); s.Profile+" "+s.Level != want {
			t.Errorf("%s: %s %s", id, s.Profile, s.Level)
		}
	}
	s := StreamInfo{Codec: "h265", ProfileID: 2, Tier: 1, LevelID: 153}
	if nameCoded(&s); s.Profile != "Main10" || s.Level != "High-5.1" {
		t.Error(s)
	}
}

func TestTR10Coded(t *testing.T) {
	cfg := Config{MulticastIP: "192.0.2.1"}
	f := tr10Format{1920, 1080, 60, 1}
	for _, codec := range []string{"h264", "h265"} {
		c := Channel{ID: "a", Name: "A", TR10: TR10Output{Video: codec, VideoGroup: "239.255.40.1:5004"}}
		if err := checkTR10(&c); err != nil {
			t.Error(err)
		}
		v := tr10Describe(cfg, c, f, tr10Expect(c.TR10, f))["video"]
		if v.Depth != 8 || v.Sampling != "YCbCr-4:2:0" || v.Profile == "" || v.BitrateKbit != tr10Kbit(c.TR10, f) || codestreamKbit(*v) != tr10CodedKbit(c.TR10, f) {
			t.Errorf("%+v", v)
		}
		s, err := tr10Stream(buildSDP(*v), "video")
		if err != nil {
			t.Fatal(err)
		}
		if ok, _, what := keeps(s, receiverSets(NMOSReceiver{Kind: "video"})); !ok {
			t.Errorf("our receiver refuses our own %s stream: %s", codec, what)
		}
		args := strings.Join(tr10StreamArgs(s), " ")
		if !strings.Contains(args, "--video "+codec) || !strings.HasSuffix(args, "--size 1920x1080 --rate 60/1 --sampling YCbCr-4:2:0") {
			t.Error(args)
		}
		for _, hw := range []string{"cpu", "vaapi", "nvidia", "intel"} {
			e := tr10Encoder(hw, codec, f, 12000, tr10Look(Program{}))
			if i := slices.Index(e, "-bf"); i < 0 || e[i+1] != "0" || e[len(e)-2] != "flv" {
				t.Error(e)
			}
		}
	}
	// A camera of another maker: no size, parameter sets only in the description.
	const camera = "v=0\r\no=- 1 1 IN IP4 10.0.0.9\r\ns=Cam\r\nt=0 0\r\nm=video 5000 RTP/AVP 98\r\nc=IN IP4 239.1.1.9/16\r\na=rtpmap:98 H264/90000\r\n" +
		"a=fmtp:98 packetization-mode=1; profile-level-id=42E01F; sprop-parameter-sets=Z0LgH5Y=,aM4G4g==,\r\n"
	s, err := tr10Stream(camera, "video")
	if err != nil {
		t.Fatal(err)
	}
	if args := strings.Join(tr10StreamArgs(s), " "); !strings.Contains(args, "--params 6742e01f96,68ce06e2 ") {
		t.Error(args)
	}
	if _, err := tr10Stream(strings.Replace(camera, "Z0LgH5Y=", "Z0L", 1), "video"); err == nil {
		t.Error("broken parameter sets were accepted")
	}
	p := Program{Video: "h264", PixFmt: "yuv420p", audioIndex: 1, split: true}
	if mapAudio(p) != "1:a:0" || needsConvert(Channel{}, p) {
		t.Error("H.264 passes through, its sound is a second input")
	}
}

// The test at start counts only when its source ends the normal way.
func TestZeros(t *testing.T) {
	if n, err := io.Copy(io.Discard, &zeros{left: 100000}); n != 100000 || err != nil {
		t.Error(n, err)
	}
}
