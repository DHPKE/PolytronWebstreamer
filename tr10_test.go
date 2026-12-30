package main

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func pair(list map[string]*StreamInfo) (video, audio *StreamInfo) {
	return list["video"], list["audio"]
}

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
	if err := checkChannels(list, false); err != nil {
		t.Fatal(err)
	}
	if list[0].TR10.VideoGroup != "239.255.40.2:5004" || list[0].TR10.AudioGroup != "239.255.50.1:5004" || list[1].TR10.VideoGroup != "239.255.40.3:5004" {
		t.Errorf("groups: %+v %+v", list[0].TR10, list[1].TR10)
	}
	cfg := Config{MulticastIP: "192.0.2.1"}
	v, a := pair(tr10Describe(cfg, list[0], tr10Format{1920, 1080, 60, 1}, tr10Facts{ppih: 0x4a40, plev: 0x1008, kbit: 513000}))
	if v.Profile != "High444.12" || v.Level != "2k-1" || v.Sublevel != "Sublev6bpp" || a.Codec != "L24" {
		t.Errorf("%+v %+v", v, a)
	}
	// Another channel may receive it, the channel itself may not.
	in := TR10Input{Video: TR10Receive{SDP: buildSDP(*v)}, Audio: TR10Receive{SDP: buildSDP(*a)}}
	c := Channel{ID: "c", Name: "C", URL: tr10Scheme, TR10In: in}
	if err := checkChannels(append(slices.Clone(list), c), false); err != nil {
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
		if checkChannels([]Channel{{Name: "X", TR10: bad}}, false) == nil {
			t.Errorf("%+v was accepted", bad)
		}
	}
}

func TestTR10Descriptions(t *testing.T) {
	var m Manager
	cfg := Config{MulticastIP: "192.0.2.1"}
	c := Channel{ID: "a", Name: "A", TR10: TR10Output{Video: "jxs", VideoGroup: "239.255.40.1:5004", Audio: true, AudioGroup: "239.255.50.1:5005"}}
	if v, a := pair(m.tr10.describe(cfg, c)); v != nil || a != nil {
		t.Error("nothing is known before the channel had an input")
	}
	m.tr10Source("a", Program{Height: 1080, FPS: 50})
	v, a := pair(m.tr10.describe(cfg, c))
	// What the helper reports for this picture (measured).
	if v.BitrateKbit != 427505 || v.Level != "2k-1" || v.Sublevel != "Sublev4bpp" || a.Port != 5005 {
		t.Errorf("%+v %+v", v, a)
	}
	if w := m.tr10.describe(cfg, c)["video"]; w.SessionVersion != v.SessionVersion || w.SessionVersion == 0 {
		t.Error("the version must stay when nothing changed")
	}
	c.TR10.Format = "1280x720@50"
	if w, b := pair(m.tr10.describe(cfg, c)); w.SessionVersion == v.SessionVersion || w.Level != "1k-1" || b.SessionVersion != a.SessionVersion {
		t.Errorf("only the picture changed: %+v", w)
	}
	// The helper measures a little more than was worked out; for uncompressed pictures the text does not say it.
	c.TR10.Video = "raw"
	v = m.tr10.describe(cfg, c)["video"]
	text := buildSDP(*v)
	s := m.tr10.get("a")
	s.of = tr10Of(c.TR10, tr10FormatOf(c.TR10, *s.input))
	s.facts = tr10Facts{kbit: v.BitrateKbit + 7}
	if w := m.tr10.describe(cfg, c)["video"]; buildSDP(*w) != text || w.BitrateKbit != v.BitrateKbit+7 {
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
		{Program{Video: "rawvideo", PixFmt: "yuv422p10le", Height: 1080, Colour: "bt2020nc", ndi: true}, false, "yuv422p10le", "in_color_matrix=bt2020:out_color_matrix=bt2020:", ""},
		{Program{Video: "hevc", PixFmt: "yuv420p10le", Height: 1080, Colour: "bt2020nc", Transfer: "PQ"}, false, "yuv422p10le", ":out_color_matrix=bt2020:", "in_color"},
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

// Encrypted streams are refused where a description comes in. One that is
// already saved must not keep anything else from being changed.
func TestProtectedStreams(t *testing.T) {
	good := buildSDP(sampleStreams()["jxs"])
	hkep := "a=hkep:5000 IN IP4 192.168.1.10 01234567-89ab-cdef-0123-456789abcdef 00-00-00-00-01\r\n"
	locked := map[string]string{"media level": good + hkep, "session level": strings.Replace(good, "m=video", hkep+"m=video", 1),
		"empty": good + "a=hkep:\r\n", "bare": good + "a=hkep\r\n", "privacy": good + "a=privacy:protocol=RTP\r\n", "empty privacy": good + "a=privacy:\r\n"}
	for name, text := range locked {
		if s, err := tr10Stream(text, "video"); err != nil || s.refused(false, nil) == nil {
			t.Errorf("%s: %v %v", name, err, s)
		}
	}
	if s, err := tr10Stream(good+"a=privacyx:1\r\na=x-hkep:1\r\n", "video"); err != nil || s.refused(false, nil) != nil {
		t.Error("a stream without protection was refused", err)
	}

	n, m := testNMOS(t)
	recv := nmosConnect + "/single/receivers/" + nmosID(n.cfg.NodeID, "receiver/in/video") + "/staged"
	bad := locked["media level"]
	q, _ := json.Marshal(obj{"master_enable": true, "transport_file": obj{"data": bad, "type": "application/sdp"}})
	if code, b := ask(t, n, "PATCH", recv, string(q)); code != 400 || !strings.Contains(b, "HDCP") {
		t.Error("over NMOS:", code, b)
	}
	put := func(body string) (int, string) {
		r := httptest.NewRequest("PUT", "/", strings.NewReader(body))
		r.SetPathValue("id", "in")
		w := httptest.NewRecorder()
		(&Server{store: m.store, manager: m}).changeChannel(w, r)
		return w.Code, w.Body.String()
	}
	q, _ = json.Marshal(obj{"convert": "auto", "tr10In": TR10Input{Video: TR10Receive{SDP: bad}}})
	if code, b := put(string(q)); code != 400 || !strings.Contains(b, "HDCP") {
		t.Error("in the interface:", code, b)
	}
	m.store.update(func(c *Config) error { c.Channels[1].TR10In.Video = TR10Receive{SDP: bad}; return nil })
	n.refresh()
	if code, b := put(`{"name":"Another name","convert":"auto"}`); code != 200 {
		t.Error("a saved description blocks other changes:", code, b)
	}
	if code, b := ask(t, n, "PATCH", recv, `{"master_enable":true,"activation":{"mode":"activate_immediate"}}`); code != 400 {
		t.Error("activated:", code, b)
	}
	if code, b := ask(t, n, "PATCH", recv, `{"master_enable":false,"activation":{"mode":"activate_immediate"}}`); code != 200 {
		t.Error("switched off:", code, b)
	}
	if !m.store.get().Channels[1].TR10In.Video.Off {
		t.Error("it is still on")
	}
}

// HDR and BT.2020 pictures keep their numbers, so they must be announced as what they are.
func TestTR10Colorimetry(t *testing.T) {
	for _, x := range []struct {
		space, transfer, colorimetry, tcs, trc string
	}{
		{"bt2020nc", "smpte2084", "BT2100", "PQ", "smpte2084"},
		{"bt2020nc", "arib-std-b67", "BT2100", "HLG", "arib-std-b67"},
		{"bt2020nc", "bt2020-10", "BT2020", "SDR", "bt2020-10"},
		{"bt709", "bt709", "BT709", "SDR", "bt709"},
		{"smpte170m", "smpte170m", "BT709", "SDR", "bt709"},
		{"unknown", "unknown", "BT709", "SDR", "bt709"},
	} {
		p, _ := describe([]probeStream{{CodecType: "video", Height: 576, ColorSpace: x.space, Transfer: x.transfer}})
		if c, tcs := tr10Colorimetry(p); c != x.colorimetry || tcs != x.tcs || tr10Look(p).transfer != x.trc {
			t.Errorf("%s %s: %s %s %+v", x.space, x.transfer, c, tcs, tr10Look(p))
		}
	}
	m := &Manager{}
	m.tr10.get("a").input = &Program{Height: 1080, FPS: 50, Colour: "bt2020nc", Transfer: "HLG"}
	v := m.tr10.describe(Config{MulticastIP: "192.0.2.1"}, Channel{ID: "a", Name: "A", TR10: TR10Output{Video: "jxs", VideoGroup: "239.1.1.1:5004"}})["video"]
	if s, err := tr10Stream(buildSDP(*v), "video"); err != nil || s.Colorimetry != "BT2100" || tr10Transfer(s) != "HLG" {
		t.Errorf("%+v %v", s, err)
	}
	rgb := Program{Height: 1080, FPS: 50, PixFmt: "gbrp", Colour: "bt709", ndi: true}
	if a := videoArgs("cpu", rgb, 0); !strings.Contains(a[1], ":out_color_matrix=bt709:") {
		t.Error("RGB:", a)
	}
}

// A server sends JPEG XS or receives it, never both.
func TestJXSOneWay(t *testing.T) {
	_, m := testNMOS(t)
	was := tr10JXS
	tr10JXS = true
	defer func() { tr10JXS = was }()
	sdp := func(codec string) string {
		cfg, f := m.store.get(), tr10Format{1920, 1080, 50, 1}
		c := cfg.Channels[0]
		c.TR10.Video, c.TR10.VideoGroup = codec, "239.1.2.3:5004"
		v := tr10Describe(cfg, c, f, tr10Expect(c.TR10, f))["video"]
		return buildSDP(*v)
	}
	set := func(video string, off bool, in string) error {
		return m.store.update(func(c *Config) error {
			was := slices.Clone(c.Channels)
			c.Channels[0].TR10.Video, c.Channels[0].TR10.VideoOff = video, off
			c.Channels[1].TR10In.Video = TR10Receive{SDP: in}
			return checkChange(c, was)
		})
	}
	jxs, h264 := sdp("jxs"), sdp("h264")
	if s, err := tr10Stream(jxs, "video"); err != nil || s.Codec != "jxs" {
		t.Fatal(s, err)
	}
	for _, x := range []struct {
		video string
		off   bool
		in    string
		ok    bool
	}{{"jxs", false, "", true}, {"jxs", false, h264, true}, {"jxs", false, jxs, false}, {"jxs", true, jxs, true}, {"jxs", false, jxs, false}, {"h264", false, jxs, true}, {"jxs", false, jxs, false}, {"raw", false, jxs, true}, {"jxs", false, "", true}} {
		if err := set(x.video, x.off, x.in); (err == nil) != x.ok {
			t.Errorf("%s off %v, receiving %d bytes: %v", x.video, x.off, len(x.in), err)
		}
	}
	b := tr10Backend{m, "node"}
	offers := func() bool {
		return strings.Contains(string(must(json.Marshal(receiverCaps(b.Receivers()[0])))), "jxsv")
	}
	info := must(tr10Stream(jxs, "video"))
	if offers() || b.Receivers()[0].refuses(info) == nil {
		t.Error("JPEG XS is offered to receive while the server sends it")
	}
	set("h264", false, "")
	if !offers() || b.Receivers()[0].refuses(info) != nil {
		t.Error("JPEG XS cannot be received although nothing sends it")
	}
	// A controller had the sender changed to JPEG XS.
	id := b.sender(m.store.get().Channels[0], "video")
	m.tr10.mu.Lock()
	s := m.tr10.get("cam")
	s.kind, s.format, s.instead = "jxs", "1920x1080@50", tr10Choice(m.store.get().Channels[0].TR10)
	m.tr10.mu.Unlock()
	if m.jxsSender(m.store.get()) == "" || offers() {
		t.Error("a sender changed by a controller does not count")
	}
	m.tr10.mu.Lock()
	s.kind = ""
	m.tr10.mu.Unlock()
	kinds := func() (list []string) {
		for _, f := range b.Formats(id) {
			list = append(list, f.Codec)
		}
		return list
	}
	if !slices.Contains(kinds(), "jxs") {
		t.Error("JPEG XS is not offered to send: ", kinds())
	}
	set("h264", false, jxs)
	if slices.Contains(kinds(), "jxs") {
		t.Error("JPEG XS is offered to send while the server receives it")
	}
	// Settings from before the rule block nothing.
	m.store.update(func(c *Config) error { c.Channels[0].TR10.Video = "jxs"; return nil })
	if err := m.store.update(func(c *Config) error {
		was := slices.Clone(c.Channels)
		c.Channels[0].Name = "New name"
		return checkChange(c, was)
	}); err != nil {
		t.Error(err)
	}
}
