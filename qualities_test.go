package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestQualitiesOf(t *testing.T) {
	for _, c := range []struct {
		video  string
		height int
		want   []int
	}{
		{"h264", 1080, []int{1080, 720, 480}}, {"h264", 2160, []int{2160, 720, 480}}, {"h264", 720, []int{720, 480}},
		{"h264", 576, nil}, {"h264", 480, nil}, {"h264", 0, nil}, {"hevc", 1080, nil}, {"", 1080, nil},
	} {
		if got := qualitiesOf(Program{Video: c.video, Height: c.height}); !slices.Equal(got, c.want) {
			t.Errorf("%s %d: %v, want %v", c.video, c.height, got, c.want)
		}
	}
}

func TestLadderArgs(t *testing.T) {
	st := loginStore(t)
	m := newManager(t.Context(), st, newEngine(st, nil, t.TempDir()), t.TempDir())
	p := Program{Video: "h264", PixFmt: "yuv420p", Height: 1080, FPS: 60, audioIndex: 1}
	args := strings.Join(m.ladderArgs("cam", "cpu", p, []int{1080, 720, 480}), " ")
	for _, want := range []string{"-map 0:v:0 -c:v copy -map 0:a:0", "/q0/cam?", "/q720/cam?", "/q480/cam?", "h=720", "h=480"} {
		if !strings.Contains(args, want) {
			t.Errorf("%q is missing in %s", want, args)
		}
	}
	if n := strings.Count(args, "-force_key_frames source"); n != 2 {
		t.Errorf("%d outputs take the key pictures from the stream, want 2", n)
	}
	p.audioIndex = -1
	args = strings.Join(m.ladderArgs("cam", "cpu", p, []int{720, 480}), " ")
	if strings.Contains(args, "/q720/") || strings.Contains(args, "0:a") {
		t.Errorf("a channel of 720 lines without sound got %s", args)
	}
}

func TestQualityPathsAreAllowed(t *testing.T) {
	cfg := loginStore(t).get()
	for _, on := range []bool{false, true} {
		cfg.Channels[0].Qualities = on
		if allowed(cfg, "rtc720/open", "webrtc") != on {
			t.Errorf("switched on %v: WebRTC in 720p is wrong", on)
		}
	}
	cfg.Channels[1].Qualities = true
	if mayWatch(cfg, "rtc480/shut", "webrtc", "") || !mayWatch(cfg, "rtc480/shut", "webrtc", "key="+annasKey) {
		t.Error("the smaller pictures need the same login")
	}
	for _, path := range []string{"q0/open", "q720/open", "rtc1/open", "rtc/open"} {
		for _, protocol := range []string{"hls", "rtmp", "srt", "rtsp"} {
			if allowed(cfg, path, protocol) {
				t.Errorf("%s over %s is allowed", path, protocol)
			}
		}
	}
	if allowed(cfg, "rtc1/open", "webrtc") {
		t.Error("a quality that does not exist is allowed")
	}
}

func TestJoinPlaylist(t *testing.T) {
	engine := "#EXTM3U\r\n#EXT-X-VERSION:10\r\n\r\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"audio\",URI=\"audio2_stream.m3u8?x=1\"\r\n" +
		"\r\n#EXT-X-STREAM-INF:BANDWIDTH=1,AUDIO=\"audio\"\r\nvideo1_stream.m3u8?x=1\r\n"
	media := "#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"audio\",URI=\"q0/audio2_stream.m3u8?viewer=1\"\n"
	video := "#EXT-X-STREAM-INF:BANDWIDTH=1,AUDIO=\"audio\"\nq0/video1_stream.m3u8?viewer=1\n"
	if got := joinPlaylist(engine, "q0/", "viewer=1", true); got != media+video {
		t.Errorf("got %s", got)
	}
	if got := joinPlaylist(engine, "q0/", "viewer=1", false); got != video {
		t.Errorf("the second quality brought its own sound: %s", got)
	}
}

func TestJointViewers(t *testing.T) {
	e, now := &Engine{}, time.Now()
	if !e.jointSeen("cam", "a", now) || e.jointSeen("cam", "b", now) || !e.jointSeen("cam", "b", now.Add(21*time.Second)) {
		t.Error("all qualities are asked for at the first request and every 20 s")
	}
	if n := e.jointViewers(now.Add(25 * time.Second))["cam"]; n != 2 {
		t.Errorf("%d viewers, want 2", n)
	}
	if n := e.jointViewers(now.Add(40 * time.Second))["cam"]; n != 1 {
		t.Errorf("%d viewers, want 1", n)
	}
	if n := e.jointViewers(now.Add(2 * time.Minute)); len(n) != 0 || len(e.joint) != 0 {
		t.Errorf("viewers who left stay: %v", n)
	}
	for i := range jointMost + 10 {
		e.jointSeen("cam", fmt.Sprint(i), now)
	}
	if n := len(e.joint["cam"].seen); n != jointMost {
		t.Errorf("%d viewers are remembered, want at most %d", n, jointMost)
	}
}

func TestJointAsksTheEngine(t *testing.T) {
	st := loginStore(t)
	e := newEngine(st, nil, t.TempDir())
	m := newManager(context.Background(), st, e, t.TempDir())
	m.channels["shut"] = &running{heights: []int{1080, 720, 480}}
	m.channels["open"] = &running{}
	e.joint = map[string]*jointChannel{"shut": {seen: map[string]time.Time{}, warm: time.Now()}} // no engine here
	var asked *http.Request
	h := (&Server{store: st, manager: m}).joint(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r
		w.Header().Set("Cache-Control", "max-age=2")
		w.WriteHeader(http.StatusOK)
	}))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /multi/{id}/index.m3u8", h)
	mux.HandleFunc("GET /multi/{id}/{quality}/{file}", h)
	viewer := "?viewer=0123456789abcdef"
	for _, c := range []struct {
		path string
		want int
	}{
		{"/multi/shut/q720/video1_stream.m3u8" + viewer + "&key=" + annasKey, 200},
		{"/multi/shut/q0/a_seg1.mp4" + viewer + "&key=" + annasKey, 200},
		{"/multi/shut/q720/video1_stream.m3u8" + viewer, 401},
		{"/multi/shut/index.m3u8", 401},
		{"/multi/shut/q720/video1_stream.m3u8?key=" + annasKey, 404},
		{"/multi/shut/q1080/video1_stream.m3u8" + viewer + "&key=" + annasKey, 404},
		{"/multi/shut/q0720/video1_stream.m3u8" + viewer + "&key=" + annasKey, 404},
		{"/multi/shut/q720/..%2Fsecret.m3u8" + viewer + "&key=" + annasKey, 404},
		{"/multi/shut/q720/index.html" + viewer + "&key=" + annasKey, 404},
		{"/multi/open/q720/video1_stream.m3u8" + viewer, 404},
		{"/multi/none/index.m3u8", 404},
	} {
		asked = nil
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", c.path, nil))
		if w.Code != c.want || (asked != nil) != (c.want == 200) {
			t.Errorf("%s: %d, want %d; the engine was asked: %v", c.path, w.Code, c.want, asked != nil)
		}
		if asked == nil {
			continue
		}
		if asked.Header.Get("Authorization") != "Bearer engine-secret" || !strings.Contains(asked.URL.Path, "/shut/") {
			t.Errorf("%s: the engine was asked for %s without its secret", c.path, asked.URL.Path)
		}
		if fresh := w.Header().Get("Cache-Control") == "no-cache"; fresh != strings.Contains(c.path, ".m3u8") {
			t.Errorf("%s: Cache-Control is %q", c.path, w.Header().Get("Cache-Control"))
		}
	}
	if n := e.jointViewers(time.Now())["shut"]; n != 1 {
		t.Errorf("%d viewers, want 1", n)
	}
}
