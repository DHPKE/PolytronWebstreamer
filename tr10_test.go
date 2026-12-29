package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestTR10Format(t *testing.T) {
	for _, x := range []struct {
		set  string
		p    Program
		want string
	}{
		{"", Program{Width: 1920, Height: 1080, FPS: 60}, "1920x1080@60"},
		{"", Program{Width: 1920, Height: 1080, FPS: 59.94}, "1920x1080@60000/1001"},
		{"", Program{Width: 720, Height: 576, FPS: 25}, "1280x720@25"},
		{"", Program{Width: 3840, Height: 2160, FPS: 29.97}, "3840x2160@30000/1001"},
		{"", Program{Width: 1024, Height: 768}, "1920x1080@24000/1001"},
		{"1280x720@50", Program{Width: 1920, Height: 1080, FPS: 60}, "1280x720@50"},
	} {
		if got := tr10FormatOf(TR10Output{Format: x.set}, x.p).String(); got != x.want {
			t.Errorf("%q %+v: %s, want %s", x.set, x.p, got, x.want)
		}
	}
	for _, bad := range []string{"1920x1080", "x@", "1921x1080@50", "1920x1080@50/3", "1920x1080@500", "99999x1080@50", "a", "1920x1080@50/"} {
		if _, err := parseTR10Format(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestTR10Channels(t *testing.T) {
	list := []Channel{
		{ID: "a", Name: "A", URL: "udp://239.255.40.1:5004", TR10: TR10Output{Video: "jxs", Audio: true}},
		{ID: "b", Name: "B", URL: "udp://239.1.1.1:1234", TR10: TR10Output{Video: "raw", Format: "1280x720@30"}},
	}
	if err := checkChannels(list); err != nil {
		t.Fatal(err)
	}
	if list[0].TR10.VideoGroup != "239.255.40.2:5004" || list[0].TR10.AudioGroup != "239.255.50.1:5004" || list[1].TR10.VideoGroup != "239.255.40.3:5004" {
		t.Errorf("groups: %+v %+v", list[0].TR10, list[1].TR10)
	}
	cfg := Config{MulticastIP: "192.0.2.1"}
	v, a := tr10Describe(cfg, list[0], tr10Format{1920, 1080, 60, 1}, tr10Facts{ppih: 0x4a40, plev: 0x1008, kbit: 513000})
	if v.Profile != "High444.12" || v.Level != "2k-1" || v.Sublevel != "Sublev6bpp" || a.Codec != "L24" {
		t.Errorf("%+v %+v", v, a)
	}
	// Another channel may receive it, the channel itself may not.
	in := TR10Input{Video: TR10Receive{SDP: buildSDP(*v)}, Audio: TR10Receive{SDP: buildSDP(*a)}}
	c := Channel{ID: "c", Name: "C", URL: tr10Scheme, TR10In: in}
	if err := checkChannels(append(slices.Clone(list), c)); err != nil {
		t.Error(err)
	}
	c.TR10 = list[0].TR10
	if err := tr10Loop([]Channel{c}); err == nil {
		t.Error("a channel may receive its own output")
	}
	c.TR10In.Audio = in.Video
	if err := checkTR10(&c); err == nil {
		t.Error("a picture was accepted as sound")
	}
	s, err := in.Video.stream("video")
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(tr10StreamArgs(s), " ")
	if args != "--video jxs --video-group 239.255.40.2:5004 --video-pt 96 --video-source 192.0.2.1 --size 1920x1080 --rate 60/1 --sampling YCbCr-4:2:2" {
		t.Error(args)
	}
	for _, bad := range []TR10Output{{Video: "h263"}, {Video: "h264", Mbit: 500}, {BPP: 20}, {Format: "big"}, {VideoGroup: "10.0.0.1:5004"}} {
		if checkChannels([]Channel{{Name: "X", TR10: bad}}) == nil {
			t.Errorf("%+v was accepted", bad)
		}
	}
}

func TestTR10Descriptions(t *testing.T) {
	var m Manager
	cfg := Config{MulticastIP: "192.0.2.1"}
	c := Channel{ID: "a", Name: "A", TR10: TR10Output{Video: "jxs", VideoGroup: "239.255.40.1:5004", Audio: true, AudioGroup: "239.255.50.1:5005"}}
	if v, a := m.tr10.describe(cfg, c); v != nil || a != nil {
		t.Error("nothing is known before the channel had an input")
	}
	m.tr10Source("a", Program{Height: 1080, FPS: 50})
	v, a := m.tr10.describe(cfg, c)
	// What the helper reports for this picture (measured).
	if v.BitrateKbit != 427505 || v.Level != "2k-1" || v.Sublevel != "Sublev4bpp" || a.Port != 5005 {
		t.Errorf("%+v %+v", v, a)
	}
	if w, _ := m.tr10.describe(cfg, c); w.SessionVersion != v.SessionVersion || w.SessionVersion == 0 {
		t.Error("the version must stay when nothing changed")
	}
	c.TR10.Format = "1280x720@50"
	if w, b := m.tr10.describe(cfg, c); w.SessionVersion == v.SessionVersion || w.Level != "1k-1" || b.SessionVersion != a.SessionVersion {
		t.Errorf("only the picture changed: %+v", w)
	}
	// The helper measures a little more than was worked out; for uncompressed pictures the text does not say it.
	c.TR10.Video = "raw"
	v, _ = m.tr10.describe(cfg, c)
	text := buildSDP(*v)
	s := m.tr10.get("a")
	s.of = tr10Of(c.TR10, tr10FormatOf(c.TR10, *s.input))
	s.facts = tr10Facts{kbit: v.BitrateKbit + 7}
	if w, _ := m.tr10.describe(cfg, c); buildSDP(*w) != text || w.BitrateKbit != v.BitrateKbit+7 {
		t.Errorf("%+v", w)
	}
}

func TestTR10Picture(t *testing.T) {
	f := tr10Format{1920, 1080, 60, 1}
	wide := &Program{Video: "h264", PixFmt: "yuv420p", Width: 1920, Height: 1080, FPS: 60}
	if b, v, _ := tr10Picture("vaapi", wide, true, f); b[0] != "-hwaccel" || !strings.HasPrefix(v, "scale_vaapi=w=1920:h=1080") {
		t.Error(b, v)
	}
	for _, hw := range []string{"vaapi", "nvidia", "intel", ""} {
		if _, v, pix := tr10Picture(hw, wide, true, f); !strings.HasSuffix(v, ",format="+pix) {
			t.Error(hw, v)
		}
	}
	narrow := &Program{Video: "h264", PixFmt: "yuv420p", Width: 1440, Height: 1080, FPS: 60}
	if b, v, _ := tr10Picture("vaapi", narrow, true, f); b[0] == "-hwaccel" || !strings.Contains(v, "pad=1920:1080") {
		t.Error(b, v)
	}
	if _, v, _ := tr10Picture("", &Program{Video: "h264", Interlaced: true}, false, f); !strings.HasPrefix(v, "bwdif") {
		t.Error(v)
	}
}

func TestTR10PictureQuality(t *testing.T) {
	f := tr10Format{1920, 1080, 50, 1}
	for _, x := range []struct {
		p         Program
		converted bool
		pix, has  string
		hasNot    string
	}{
		{Program{Video: "h264", PixFmt: "yuv420p", Height: 1080}, true, "yuv420p", "in_color_matrix=bt709", ""},
		{Program{Video: "h264", PixFmt: "yuv420p", Height: 1080, Colour: "bt709"}, true, "yuv420p", "out_color_matrix=bt709", "in_color"},
		{Program{Video: "mpeg2video", PixFmt: "yuv420p", Height: 576, Interlaced: true}, false, "yuv420p", "in_color_matrix=bt601", "setfield"},
		{Program{Video: "hevc", PixFmt: "yuv420p10le", Height: 1080}, false, "yuv422p10le", "in_color_matrix=bt709", ""},
		{Program{Video: "hevc", PixFmt: "yuv420p10le", Height: 1080}, true, "yuv420p", "", ""}, // from the finished stream
		{Program{Video: "rawvideo", PixFmt: "uyvy422", Height: 1080, Interlaced: true, ndi: true}, false, "yuv422p", "setfield=tff,bwdif", ""},
		{Program{Video: "rawvideo", PixFmt: "bgra", Height: 1080, ndi: true}, false, "yuv422p", "", "in_color"},
		{Program{Video: "rawvideo", PixFmt: "yuv422p10le", Height: 1080, Colour: "bt2020nc", ndi: true}, false, "yuv422p10le", "in_color_matrix=bt2020", ""},
	} {
		_, v, pix := tr10Picture("", &x.p, x.converted, f)
		if pix != x.pix || !strings.HasSuffix(v, "format="+pix) || !strings.Contains(v, x.has) || x.hasNot != "" && strings.Contains(v, x.hasNot) {
			t.Errorf("%+v: %s %s", x.p, pix, v)
		}
	}
}

func TestTR10Direct(t *testing.T) {
	defer func(old bool) { ndiNested = old }(ndiNested)
	ndiNested = true
	for url, want := range map[string]bool{"udp://239.1.1.1:1234": true, "rtp://224.2.2.1:5000": true, "udp://0.0.0.0:5000": false, "tr10://": true,
		"push://0123": true, "ndi://PC (Cam)": true, "srt://server:9000": false, "https://a/b.m3u8": false, "rtsp://camera/1": false} {
		if tr10Direct(Channel{URL: url}) != want {
			t.Error(url)
		}
	}
	ndiNested = false
	if tr10Direct(Channel{URL: "ndi://PC (Cam)"}) {
		t.Error("an old NDI helper would mix up the pipes")
	}
}

func TestTR10Settings(t *testing.T) {
	for _, bad := range []TR10Config{{Port: 80}, {Registry: "host"}, {Registry: "a b:80"}, {Browse: "x"}, {Registry: "h:99999"}} {
		if bad.check() == nil {
			t.Errorf("%+v was accepted", bad)
		}
	}
	good := TR10Config{Enabled: true, Port: 8060, Registry: " 192.168.1.20:8010 ", Browse: "dns"}
	if err := good.check(); err != nil || good.Registry != "192.168.1.20:8010" {
		t.Error(err, good)
	}
}

// Descriptions the helper would refuse must be refused when they are entered.
func TestTR10StreamLimits(t *testing.T) {
	video := func(port, pt int, more string) string {
		return fmt.Sprintf("v=0\r\no=- 1 1 IN IP4 192.0.2.1\r\ns=A\r\nt=0 0\r\nm=video %d RTP/AVP %d\r\nc=IN IP4 239.1.1.1/8\r\na=rtpmap:%d raw/90000\r\na=fmtp:%d sampling=YCbCr-4:2:2; depth=10; %s\r\n", port, pt, pt, pt, more)
	}
	good := "width=1920; height=1080; exactframerate=60000/1001"
	if _, err := tr10Stream(video(5004, 96, good), "video"); err != nil {
		t.Error(err)
	}
	for _, bad := range []string{video(80, 96, good), video(65535, 96, good), video(5004, 33, good),
		video(5004, 96, "width=1921; height=1080; exactframerate=50"), video(5004, 96, "width=32; height=32; exactframerate=50"),
		video(5004, 96, "width=1920; height=1080; exactframerate=250"), video(5004, 96, "width=1920; height=1080; exactframerate=100000/2000")} {
		if _, err := tr10Stream(bad, "video"); err == nil {
			t.Errorf("accepted: %s", bad)
		}
	}
	audio := func(channels int, ptime string) string {
		return fmt.Sprintf("v=0\r\no=- 1 1 IN IP4 192.0.2.1\r\ns=A\r\nt=0 0\r\nm=audio 5004 RTP/AVP 97\r\nc=IN IP4 239.1.1.2/8\r\na=rtpmap:97 L24/48000/%d\r\na=ptime:%s\r\n", channels, ptime)
	}
	for _, x := range []struct {
		channels int
		ptime    string
		ok       bool
	}{{2, "1", true}, {8, "1", true}, {16, "1", false}, {16, "0.125", true}} {
		if _, err := tr10Stream(audio(x.channels, x.ptime), "audio"); (err == nil) != x.ok {
			t.Errorf("%+v: %v", x, err)
		}
	}
}
