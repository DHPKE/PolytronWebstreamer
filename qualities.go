package main

// Several qualities of a channel for the player (the switch Channel.Qualities).
//
// A program of its own, the ladder, reads the finished stream and hands the
// engine smaller pictures of it, so whatever happens there never touches the
// channel's other outputs. It also passes on the stream itself: HLS players
// change the quality within one stream, which needs the same times in all of
// them, and only the outputs of one program have those. The engine's paths:
//
//	q0/<id>, q720/<id>, q480/<id>    for HLS, joined by the server below /multi/
//	rtc720/<id>, rtc480/<id>         for WebRTC, the best quality is rtc/<id>
//
// The quality is in front, so everything that asks for the channel of a path
// finds it as before.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// smaller are the qualities below the channel's own, with their kbit/s at up to 30 pictures a second.
var smaller = []struct{ height, kbit int }{{720, 2200}, {480, 850}}

func qualityPath(height int, id string) string    { return fmt.Sprintf("q%d/%s", height, id) }
func rtcQualityPath(height int, id string) string { return fmt.Sprintf("rtc%d/%s", height, id) }

// isRTC tells whether a path's kind is WebRTC, in any quality.
func isRTC(kind string) bool {
	return kind == "rtc" || slices.ContainsFunc(smaller, func(q struct{ height, kbit int }) bool { return kind == "rtc"+strconv.Itoa(q.height) })
}

func (c Channel) wantsQualities() bool { return c.Qualities && (c.Outputs.HLS || c.Outputs.WebRTC) }

// finished describes the stream of a channel as it leaves the converter.
func (r *running) finished(maxHeight int) Program {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.info == nil {
		return Program{audioIndex: -1}
	}
	p := *r.info
	p.ndi, p.split = false, false
	if r.converted {
		p.Video, p.PixFmt, p.Interlaced, p.BFrames = "h264", "yuv420p", false, false
		if maxHeight > 0 && p.Height > maxHeight {
			p.Height = maxHeight
		}
	}
	return p
}

// qualitiesOf lists the heights a stream is offered in, its own first. Only
// what is clearly smaller is worth it, and only H.264 plays in every browser.
func qualitiesOf(p Program) []int {
	if p.Video != "h264" {
		return nil
	}
	list := []int{p.Height}
	for _, q := range smaller {
		if q.height*5 <= p.Height*4 {
			list = append(list, q.height)
		}
	}
	if len(list) == 1 {
		return nil
	}
	return list
}

// qualities lists what the player can choose from now, the best first.
func (m *Manager) qualities(id string) []int {
	m.mu.Lock()
	r := m.channels[id]
	m.mu.Unlock()
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.heights)
}

func (m *Manager) applyQualities(cfg Config, c Channel, r *running) {
	set := func(p *proc, on bool, key string, spec func() procSpec) *proc {
		if p != nil && (!on || p.key != key) {
			p.stop()
			p = nil
		}
		if p == nil && on {
			p = startProc(m.ctx, spec())
		}
		return p
	}
	key := fmt.Sprint("ladder|", cfg.Encoder, "|", c.Height)
	r.ladder = set(r.ladder, c.wantsQualities(), key, func() procSpec { return m.ladderSpec(key, cfg, c, r) })
	if r.ladderRTC == nil {
		r.ladderRTC = map[int]*proc{}
	}
	for _, q := range smaller {
		r.ladderRTC[q.height] = set(r.ladderRTC[q.height], c.wantsQualities() && c.Outputs.WebRTC, "rtc", func() procSpec { return m.ladderRTCSpec("rtc", c.ID, q.height) })
	}
}

// ladderSpec makes the smaller pictures of a channel.
func (m *Manager) ladderSpec(key string, cfg Config, c Channel, r *running) procSpec {
	var began time.Time // set while the graphics chip works
	var heights []int
	return procSpec{
		key:   key,
		label: c.ID + " qualities",
		command: func(ctx context.Context) (string, []string, error) {
			var p Program
			for {
				if err := m.waitLive(ctx, c.ID, r); err != nil {
					return "", nil, err
				}
				p = r.finished(c.Height)
				if heights = qualitiesOf(p); heights != nil {
					break
				}
				select { // perhaps another picture comes later
				case <-ctx.Done():
					return "", nil, ctx.Err()
				case <-time.After(5 * time.Second):
				}
			}
			encoder := m.pickEncoder(cfg.Encoder)
			paused := r.gpu.paused() || r.ladderGPU.paused()
			r.ladderGPU.setCPU(encoder != "cpu" && paused)
			if began = (time.Time{}); encoder != "cpu" && paused {
				encoder = "cpu"
			} else if encoder != "cpu" {
				began = time.Now()
			}
			return *ffmpegPath, m.ladderArgs(c.ID, encoder, p, heights), nil
		},
		onStdout: func(rd io.Reader) string {
			return watchProgress(rd, stallTime, func() {
				r.mu.Lock()
				r.heights = heights
				r.mu.Unlock()
			}, nil)
		},
		onExit: func(detail string) {
			r.mu.Lock()
			r.heights = nil
			r.mu.Unlock()
			r.ladderGPU.setCPU(false)
			if !began.IsZero() {
				r.ladderGPU.result(time.Since(began), detail, c.ID+" qualities")
				began = time.Time{}
			}
		},
		redact: m.engine.redact,
	}
}

func (m *Manager) ladderArgs(id, encoder string, p Program, heights []int) []string {
	args := []string{"-v", "error", "-nostdin", "-progress", "pipe:1", "-stats_period", "1"}
	if gpuChain(encoder, p) {
		args = append(args, hwInputArgs(encoder)...)
	} else if encoder == "vaapi" {
		args = append(args, "-vaapi_device", vaapiDevice)
	}
	args = append(args, "-fflags", "nobuffer", "-analyzeduration", "1000000", "-rtsp_transport", "tcp", "-timeout", "8000000",
		"-i", m.engine.internalURL(mainPath(id)))
	out := func(path string, video ...string) {
		args = append(append(args, "-map", "0:v:0"), video...)
		if p.audioIndex >= 0 {
			args = append(args, "-map", "0:a:0", "-c:a", "aac", "-b:a", "160k", "-ac", "2", "-ar", "48000", "-af", "aresample=async=1000")
		}
		args = append(args, m.engine.publish(path, "h264")...)
	}
	out(qualityPath(0, id), "-c:v", "copy")
	for _, q := range smaller {
		if !slices.Contains(heights[1:], q.height) {
			continue
		}
		video := encodeArgs(encoder, p, q.height, q.kbit)
		// Players change the quality at a key picture, so all have them at the
		// same places: where the stream itself has them. -g is only the limit.
		video = append(video, "-g", strconv.Itoa(int(max(p.FPS, 25))*10), "-force_key_frames", "source")
		switch encoder {
		case "nvidia":
			video = append(video, "-forced-idr", "1")
		case "intel":
			video = append(video, "-forced_idr", "1")
		}
		out(qualityPath(q.height, id), video...)
	}
	return args
}

// ladderRTCSpec offers one of the smaller pictures with Opus sound, which
// WebRTC needs. Each has a program of its own: one program for both held a
// picture back until the other had come, up to half a second (measured).
func (m *Manager) ladderRTCSpec(key, id string, height int) procSpec {
	return procSpec{
		key:   key,
		label: fmt.Sprintf("%s %dp for WebRTC", id, height),
		command: func(ctx context.Context) (string, []string, error) {
			for !m.engine.pathReady(ctx, qualityPath(height, id)) {
				select {
				case <-ctx.Done():
					return "", nil, ctx.Err()
				case <-time.After(500 * time.Millisecond):
				}
			}
			return *ffmpegPath, []string{"-v", "error", "-nostdin", "-progress", "pipe:1", "-fflags", "nobuffer",
				"-analyzeduration", "1000000", "-rtsp_transport", "tcp", "-timeout", "8000000",
				"-i", m.engine.internalURL(qualityPath(height, id)), "-map", "0", "-c:v", "copy", "-c:a", "libopus", "-b:a", "128k",
				"-f", "rtsp", "-rtsp_transport", "tcp", m.engine.internalURL(rtcQualityPath(height, id))}, nil
		},
		onStdout: func(rd io.Reader) string { return watchProgress(rd, stallTime, func() {}, nil) },
		redact:   m.engine.redact,
	}
}

// ---- HLS in several qualities ----

// The engine makes a playlist for each path. /multi/<id>/index.m3u8 joins those
// of a channel, and the rest of the address says from which path a file comes.
// The engine's own sessions end when a player leaves a quality for half a
// minute, so the server asks as a content delivery network does, without them,
// and checks and counts the viewers itself.

var (
	jointFile  = regexp.MustCompile(`^[0-9a-zA-Z_-]{1,120}\.(m3u8|mp4|mp)$`)
	jointToken = regexp.MustCompile(`^[0-9a-f]{16}$`)
	errNoJoint = errors.New("this channel is not available in several qualities")
)

const (
	jointIdle = 30 * time.Second // a viewer who asked for nothing for so long is gone
	jointMost = 5000             // viewers of a channel that are counted
)

type jointChannel struct {
	seen map[string]time.Time // viewer: last request
	warm time.Time            // when all qualities were last asked for
}

// jointSeen notes that a viewer asked for something. It tells whether it is
// time to ask the engine for all qualities: it stops making the files of one
// that nobody asked for in a minute, and changing to it then took seconds.
func (e *Engine) jointSeen(id, token string, now time.Time) bool {
	e.jointMu.Lock()
	defer e.jointMu.Unlock()
	if e.joint == nil {
		e.joint = map[string]*jointChannel{}
	}
	c := e.joint[id]
	if c == nil {
		c = &jointChannel{seen: map[string]time.Time{}}
		e.joint[id] = c
	}
	if _, known := c.seen[token]; known || len(c.seen) < jointMost {
		c.seen[token] = now
	}
	if now.Sub(c.warm) < 20*time.Second {
		return false
	}
	c.warm = now
	return true
}

// jointViewers counts them per channel and forgets those that are gone.
func (e *Engine) jointViewers(now time.Time) map[string]int {
	e.jointMu.Lock()
	defer e.jointMu.Unlock()
	res := map[string]int{}
	for id, c := range e.joint {
		for token, at := range c.seen {
			if now.Sub(at) > jointIdle {
				delete(c.seen, token)
			}
		}
		if len(c.seen) == 0 {
			delete(e.joint, id)
			continue
		}
		res[id] = len(c.seen)
	}
	return res
}

func (s *Server) joint(proxy http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, q := r.PathValue("id"), r.URL.Query()
		heights := s.manager.qualities(id)
		if heights == nil || !mayWatch(s.store.get(), mainPath(id), "hls", r.URL.RawQuery) {
			if heights == nil {
				fail(w, http.StatusNotFound, errNoJoint)
			} else {
				w.WriteHeader(http.StatusUnauthorized)
			}
			return
		}
		pass := url.Values{"viewer": {q.Get("viewer")}}
		if key := q.Get("key"); key != "" {
			pass.Set("key", key)
		}
		w.Header().Set("Cache-Control", "no-cache") // stays for playlists
		quality, file := r.PathValue("quality"), r.PathValue("file")
		if quality == "" {
			token := randomHex(8)
			pass.Set("viewer", token)
			levels := append([]int{0}, heights[1:]...)
			if only, _ := strconv.Atoi(q.Get("only")); slices.Contains(heights, only) {
				// The choice of a viewer whose browser plays the playlist by itself.
				levels = levels[slices.Index(heights, only):][:1]
			}
			text, err := s.manager.engine.jointPlaylist(r.Context(), id, levels, pass.Encode())
			if err != nil {
				fail(w, http.StatusNotFound, errNoJoint)
				return
			}
			s.manager.engine.jointSeen(id, token, time.Now())
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			io.WriteString(w, text)
			return
		}
		h, err := strconv.Atoi(strings.TrimPrefix(quality, "q"))
		if err != nil || quality != "q"+strconv.Itoa(h) || h != 0 && !slices.Contains(heights[1:], h) || !jointFile.MatchString(file) || !jointToken.MatchString(q.Get("viewer")) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if s.manager.engine.jointSeen(id, q.Get("viewer"), time.Now()) {
			go s.manager.engine.jointPlaylist(context.Background(), id, append([]int{0}, heights[1:]...), "")
		}
		out := r.Clone(r.Context())
		out.URL = &url.URL{Path: "/" + qualityPath(h, id) + "/" + file, RawQuery: pass.Encode()}
		out.Header.Set("Authorization", "Bearer "+s.store.get().EngineSecret)
		proxy.ServeHTTP(&playlistWriter{ResponseWriter: w, fresh: strings.HasSuffix(file, ".m3u8")}, out)
	}
}

// playlistWriter keeps browsers from storing a playlist: the engine allows it
// for two seconds, and players then saw an old one.
type playlistWriter struct {
	http.ResponseWriter
	fresh bool
}

func (w *playlistWriter) WriteHeader(code int) {
	if w.fresh {
		w.Header().Set("Cache-Control", "no-cache")
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *playlistWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// jointPlaylist joins the playlists of a channel's qualities, 0 is its own. The
// sound comes from the first one always, so it does not change with the picture.
func (e *Engine) jointPlaylist(ctx context.Context, id string, levels []int, query string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// All at once: the engine begins with each when it is first asked for.
	texts, wait := make([]string, len(levels)), sync.WaitGroup{}
	for i, h := range levels {
		wait.Add(1)
		go func() {
			defer wait.Done()
			texts[i], _ = e.playlist(ctx, qualityPath(h, id))
		}()
	}
	wait.Wait()
	if texts[0] == "" {
		return "", errNoJoint
	}
	res := "#EXTM3U\n#EXT-X-VERSION:10\n#EXT-X-INDEPENDENT-SEGMENTS\n"
	for i, h := range levels {
		res += joinPlaylist(texts[i], fmt.Sprintf("q%d/", h), query, i == 0)
	}
	return res, nil
}

var playlistURI = regexp.MustCompile(`URI="([^"?]*)[^"]*"`)

// joinPlaylist takes the lines about the streams from an engine's playlist and
// lets their addresses begin with the folder.
func joinPlaylist(text, folder, query string, sound bool) string {
	res := ""
	for _, l := range strings.Split(strings.ReplaceAll(text, "\r", ""), "\n") {
		switch {
		case strings.HasPrefix(l, "#EXT-X-STREAM-INF:"):
			res += l + "\n"
		case strings.HasPrefix(l, "#EXT-X-MEDIA:") && sound:
			res += playlistURI.ReplaceAllString(l, `URI="`+folder+`${1}?`+query+`"`) + "\n"
		case l != "" && l[0] != '#':
			file, _, _ := strings.Cut(l, "?")
			res += folder + file + "?" + query + "\n"
		}
	}
	return res
}

func (e *Engine) playlist(ctx context.Context, path string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+engineHLS+"/"+path+"/index.m3u8", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+e.store.get().EngineSecret)
	res, err := http.DefaultClient.Do(req) // the context limits it: the first answer takes 4 to 6 s
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", errors.New("engine answered " + res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	return string(b), err
}
