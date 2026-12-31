package main

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestNormalizeInputKinds(t *testing.T) {
	for in, want := range map[string]string{
		"ndi://STUDIO (Camera 1)":         "ndi://STUDIO (Camera 1)",
		"NDI:// STUDIO (Camera 1)":        "ndi://STUDIO (Camera 1)",
		"push":                            "push://",
		"push://new":                      "push://new",
		"push://0123456789abcdef01234567": "push://0123456789abcdef01234567",
		"srt://encoder:9000":              "srt://encoder:9000",
	} {
		if got, err := normalizeInput(in); err != nil || got != want {
			t.Errorf("normalizeInput(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"ndi://", "ndi://   ", "push://nothex", "ftp://x"} {
		if got, err := normalizeInput(in); err == nil {
			t.Errorf("normalizeInput(%q) = %q, want an error", in, got)
		}
	}
}

func TestSettlePush(t *testing.T) {
	old := "push://0123456789abcdef01234567"
	fresh := settlePush("push://", "")
	if !strings.HasPrefix(fresh, pushScheme) || !pushKeyPattern.MatchString(strings.TrimPrefix(fresh, pushScheme)) {
		t.Fatalf("a new pushed input got %q", fresh)
	}
	if got := settlePush("push://", old); got != old {
		t.Errorf("the key changed on save: %q", got)
	}
	if got := settlePush(old, old); got != old {
		t.Errorf("the key changed when sent back: %q", got)
	}
	if got := settlePush("push://new", old); got == old || !strings.HasPrefix(got, pushScheme) {
		t.Errorf("a new key was asked for and got %q", got)
	}
	if got := settlePush("udp://224.2.2.1:1234", old); got != "udp://224.2.2.1:1234" {
		t.Errorf("another input was changed: %q", got)
	}
}

func TestPushDestinations(t *testing.T) {
	for _, ok := range []string{"rtmp://a/app/key", "srt://a:9000", "rtsp://a:8554/x", "udp://192.168.1.50:1234", "rtp://239.1.1.1:5004"} {
		if _, err := normalizePush(ok); err != nil {
			t.Errorf("normalizePush(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{"udp://192.168.1.50", "ftp://a/b", "rtmp://"} {
		if _, err := normalizePush(bad); err == nil {
			t.Errorf("normalizePush(%q) was accepted", bad)
		}
	}
	for dest, want := range map[string]string{
		"udp://192.168.1.50:1234":    "-f mpegts udp://192.168.1.50:1234?pkt_size=1316",
		"rtp://239.1.1.1:5004?ttl=4": "-f rtp_mpegts rtp://239.1.1.1:5004?ttl=4&pkt_size=1328",
		"rtsp://a:8554/x":            "-f rtsp -rtsp_transport tcp rtsp://a:8554/x",
		"srt://a:9000":               "-f mpegts srt://a:9000",
		"rtmp://a/app/key":           "-f flv rtmp://a/app/key",
	} {
		if got := strings.Join(pushFormat(dest), " "); got != want {
			t.Errorf("pushFormat(%q) = %q, want %q", dest, got, want)
		}
	}
}

func TestPublishAndRTSPViewers(t *testing.T) {
	key := "0123456789abcdef01234567"
	cfg := Config{Role: "master", Channels: []Channel{
		{ID: "cam", Enabled: true, URL: pushScheme + key, Outputs: Outputs{RTSP: true}},
		{ID: "off", Enabled: false, URL: pushScheme + "fedcba9876543210fedcba98"},
		{ID: "tv", Enabled: true, URL: "udp://224.2.2.1:1234", Outputs: Outputs{HLS: true}},
	}}
	cases := []struct {
		q    authRequest
		want bool
	}{
		{authRequest{Action: "publish", Path: "in/" + key, Protocol: "rtmp", IP: "192.168.1.9"}, true},
		{authRequest{Action: "publish", Path: "in/" + key, Protocol: "webrtc", IP: "192.168.1.9"}, true},
		{authRequest{Action: "publish", Path: "in/fedcba9876543210fedcba98", Protocol: "srt"}, false}, // channel off
		{authRequest{Action: "publish", Path: "in/aaaaaaaaaaaaaaaaaaaaaaaa", Protocol: "srt"}, false}, // wrong key
		{authRequest{Action: "publish", Path: "live/cam", Protocol: "rtmp"}, false},
		{authRequest{Action: "read", Path: "in/" + key, Protocol: "rtsp"}, false}, // viewers never see the input
		{authRequest{Action: "read", Path: "live/cam", Protocol: "rtsp", IP: "192.168.1.9"}, true},
		{authRequest{Action: "read", Path: "live/tv", Protocol: "rtsp", IP: "192.168.1.9"}, false}, // RTSP off
		{authRequest{Action: "read", Path: "live/tv", Protocol: "hls"}, true},
	}
	for _, c := range cases {
		if got := mayUse(cfg, c.q); got != c.want {
			t.Errorf("mayUse(%+v) = %v, want %v", c.q, got, c.want)
		}
	}
}

func TestNDIInput(t *testing.T) {
	host, _ := os.Hostname()
	loop := Channel{Name: "Studio", URL: ndiScheme + strings.ToUpper(host) + " (Studio)", Outputs: Outputs{NDI: true}}
	if ndiLoop(loop) == nil {
		t.Error("a channel receiving its own NDI output was accepted")
	}
	other := loop
	other.URL = ndiScheme + "OTHER-PC (Studio)"
	if err := ndiLoop(other); err != nil {
		t.Errorf("another machine's source was refused: %v", err)
	}
	if ndiShortName("STUDIO (Camera 1)") != "Camera 1" || ndiShortName("odd") != "odd" {
		t.Error("ndiShortName")
	}

	p := Program{Video: "rawvideo", PixFmt: "uyvy422", Width: 1920, Height: 1080, audioIndex: 1, ndi: true}
	if !needsConvert(Channel{Convert: "never"}, p) {
		t.Error("raw NDI pictures must always be encoded")
	}
	if mapAudio(p) != "1:a:0" || mapVideo(p) != "0:v:0" {
		t.Error("NDI sound is the second input")
	}
	path, args, _ := ffmpegCommand(context.Background(), ndiScheme+"STUDIO (Camera 1)", true, []string{"-i", ndiInput})
	if path != *ndiBridgePath || !slices.Equal(args[:5], []string{"receive", "--source", "STUDIO (Camera 1)", "--audio", "--"}) {
		t.Errorf("ffmpegCommand for NDI = %s %q", path, args)
	}
	if path, _, _ := ffmpegCommand(context.Background(), "udp://224.2.2.1:1234", true, nil); path != *ffmpegPath {
		t.Error("other inputs run FFmpeg directly")
	}
	if got := inputArgs(ndiScheme+"STUDIO (Camera 1)", ""); !slices.Equal(got, []string{ndiInput}) {
		t.Errorf("inputArgs for NDI = %q", got)
	}
}

func TestPlainUDPMulticast(t *testing.T) {
	c := Channel{ID: "tv", Name: "TV", Multicast: Multicast{Video: true, Plain: true, Group: "239.255.20.1:5004"}}
	s, err := sdpVideo(c, "server", "192.168.1.2", 8)
	if err != nil || !strings.Contains(s.sdp, "m=video 5004 udp 33\r\n") || strings.Contains(s.sdp, "RTP/AVP") {
		t.Errorf("plain UDP SDP: %v\n%s", err, s.sdp)
	}
	c.Multicast.Plain = false
	if s, _ := sdpVideo(c, "server", "192.168.1.2", 8); !strings.Contains(s.sdp, "m=video 5004 RTP/AVP 33\r\n") {
		t.Errorf("RTP SDP:\n%s", s.sdp)
	}
}

// The network port for inputs only applies to multicast: FFmpeg binds a
// unicast input to localaddr, which would shut out senders on other ports.
func TestInputPortOnlyForMulticast(t *testing.T) {
	has := func(addr string) bool {
		return strings.Contains(strings.Join(inputArgs(addr, "10.99.0.1"), " "), "localaddr=10.99.0.1")
	}
	if !has("udp://224.2.2.1:1234") || !has("rtp://239.1.1.1:5004") {
		t.Error("multicast inputs must join on the chosen port")
	}
	if has("udp://0.0.0.0:5000") || has("rtp://0.0.0.0:5004") {
		t.Error("unicast inputs must listen on every port")
	}
}

func TestNDIDiscovery(t *testing.T) {
	for in, want := range map[string]string{
		"":                           "",
		" 10.1.1.10 ":                "10.1.1.10",
		"10.1.1.10:5959, ndi-ds.lan": "10.1.1.10:5959,ndi-ds.lan",
		"10.1.1.10,,10.1.1.11":       "10.1.1.10,10.1.1.11",
	} {
		if got, err := normalizeNDIDiscovery(in); err != nil || got != want {
			t.Errorf("%q: got %q %v, want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"http://10.1.1.10", "10.1.1.10:99999", "a b", "10.1.1.10:x"} {
		if _, err := normalizeNDIDiscovery(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}

	dir := t.TempDir()
	t.Setenv("NDI_CONFIG_DIR", "")
	if err := setupNDIConfig(dir, Config{NDIDiscovery: "10.1.1.10"}); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("NDI_CONFIG_DIR") != ndiConfigDir {
		t.Error("NDI_CONFIG_DIR must point to the server's NDI folder")
	}
	read := func() string {
		data, err := os.ReadFile(ndiConfigDir + "/ndi-config.v1.json")
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(strings.Fields(string(data)), "")
	}
	if got := read(); got != `{"ndi":{"networks":{"discovery":"10.1.1.10"}}}` {
		t.Errorf("config with a server: %s", got)
	}
	writeNDIConfig(Config{})
	if got := read(); got != `{"ndi":{}}` {
		t.Errorf("config without a server: %s", got)
	}
	ndiConfigDir = ""
}

func TestPublishMain(t *testing.T) {
	st := &Store{cfg: Config{EngineSecret: "secret"}}
	e := &Engine{store: st}
	for video, want := range map[string]string{"h264": "rtmp://", "hevc": "rtmp://", "mpeg2video": "rtsp://", "vp8": "rtsp://"} {
		args := e.publish(mainPath("cam"), video)
		last := args[len(args)-1]
		if !strings.HasPrefix(last, want) || !strings.Contains(last, "live/cam") {
			t.Errorf("%s goes to %s, want %s", video, last, want)
		}
		if want == "rtmp://" && !slices.Contains(args, "-flush_packets") {
			t.Errorf("%s: the engine would get it in bursts", video)
		}
		if strings.Contains(e.redact(last), "secret") {
			t.Errorf("%s: the password would be in the log", video)
		}
	}
}

// Picture and sound that come as two inputs need both kept going, see ingestArgs.
func TestTwoInputsFlow(t *testing.T) {
	st := &Store{cfg: Config{EngineSecret: "secret"}}
	m := &Manager{store: st, engine: &Engine{store: st}}
	c := Channel{ID: "a", URL: omtScheme + "10.1.1.5:6400", Outputs: Outputs{HLS: true}}
	raw := Program{Video: "rawvideo", PixFmt: "uyvy422", Width: 1920, Height: 1080, FPS: 50, audioIndex: 1, ndi: true}
	both := func(c Channel, p Program) bool {
		args := m.ingestArgs(Config{Encoder: "cpu"}, c, c.URL, p, true)
		return slices.Contains(args, "setpts=PTS-60/TB") && slices.Contains(args, "asetpts=PTS-60/TB")
	}
	if !both(c, raw) {
		t.Error("the preview would hold up the sound")
	}
	// H.264 over TR-10 passes through, and only its key pictures are decoded.
	passed := Program{Video: "h264", PixFmt: "yuv420p", Width: 1920, Height: 1080, FPS: 50, audioIndex: 1, split: true}
	args := strings.Join(m.ingestArgs(Config{Encoder: "cpu"}, Channel{ID: "t", URL: tr10Scheme, Outputs: c.Outputs}, tr10Scheme, passed, false), " ")
	if !strings.Contains(args, "-c:v copy") || strings.Contains(args, "PTS-60/TB") || !strings.Contains(args, "scale=480:270,setpts=PTS+86400/TB") {
		t.Error(args)
	}
	silent := raw
	silent.audioIndex = -1
	if both(c, silent) || both(Channel{ID: "b", URL: "udp://239.1.1.1:5000", Outputs: c.Outputs}, Program{Video: "h264", PixFmt: "yuv420p", Height: 1080}) {
		t.Error("only two separate inputs need this")
	}
}
