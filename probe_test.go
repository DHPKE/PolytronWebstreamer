package main

import "testing"

func TestExpandRange(t *testing.T) {
	for in, want := range map[string]int{
		"239.1.1.1:1234": 1, "239.1.1.1-20:1234": 20, "239.1.1-2.1-10:1234,5000-5001": 60,
		"rtp://@239.1.1.1:5004": 1, "srt://host:9000": 1,
	} {
		if got, err := expandRange(in); err != nil || len(got) != want {
			t.Errorf("%s: got %d addresses, %v", in, len(got), err)
		}
	}
	for _, in := range []string{"", "239.1.1.1", "239.1.1.20-1:1", "239.1.1.300:1", "0-255.0-255.0-255.0-255:1", "file:///etc/passwd", "239.1.1.1:0"} {
		if got, err := expandRange(in); err == nil {
			t.Errorf("%q was accepted: %v", in, got)
		}
	}
}

func TestAllowed(t *testing.T) {
	cfg := Config{Channels: []Channel{{ID: "a", Enabled: true, Outputs: Outputs{HLS: true}}, {ID: "b", Outputs: Outputs{HLS: true}}}}
	for _, c := range []struct {
		path, protocol string
		want           bool
	}{{"live/a", "hls", true}, {"live/a", "rtmp", false}, {"rtc/a", "hls", false}, {"rtc/a", "webrtc", false}, {"live/b", "hls", false}, {"live/a", "rtsp", false}} {
		if allowed(cfg, c.path, c.protocol) != c.want {
			t.Errorf("%s over %s should be %v", c.path, c.protocol, c.want)
		}
	}
}

func TestNeedsConvert(t *testing.T) {
	ok := Program{Video: "h264", PixFmt: "yuv420p", Height: 720}
	c := Channel{Convert: "auto", Outputs: Outputs{WebRTC: true}}
	if needsConvert(c, ok) {
		t.Error("a browser-ready stream should pass through")
	}
	for _, p := range []Program{{Video: "mpeg2video", PixFmt: "yuv420p"}, {Video: "h264", PixFmt: "yuv420p", Interlaced: true}, {Video: "h264", PixFmt: "yuv420p", BFrames: true}} {
		if !needsConvert(c, p) {
			t.Errorf("%+v should be converted", p)
		}
	}
}
