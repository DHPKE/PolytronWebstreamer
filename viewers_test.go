package main

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

var annasKey = strings.Repeat("a", 32)

func loginStore(t *testing.T) *Store {
	t.Helper()
	st, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	all := Outputs{HLS: true, WebRTC: true, RTMP: true, SRT: true, RTSP: true}
	st.update(func(c *Config) error {
		c.Role, c.EngineSecret = "master", "engine-secret"
		c.Channels = []Channel{{ID: "open", Name: "Open", Enabled: true, Outputs: all}, {ID: "shut", Name: "Shut", Enabled: true, Login: true, Outputs: all}}
		c.Viewers = []Viewer{{Name: "Anna", Salt: "00", Hash: "x", Key: annasKey}}
		return nil
	})
	return st
}

func TestMayWatch(t *testing.T) {
	cfg := loginStore(t).get()
	for _, protocol := range []string{"hls", "webrtc", "rtmp", "srt", "rtsp", "rtsps"} {
		path := map[bool]string{true: "rtc/", false: "live/"}[protocol == "webrtc"]
		for _, c := range []struct {
			id, query string
			want      bool
		}{
			{"open", "", true}, {"open", "key=nonsense", true}, {"gone", "key=" + annasKey, false},
			{"shut", "", false}, {"shut", "key=", false}, {"shut", "key=" + strings.Repeat("b", 32), false},
			{"shut", "key=" + annasKey[1:], false}, {"shut", "x=1&key=" + annasKey, true}, {"shut", "key=" + cfg.ownKey(), true},
			{"shut/x", "key=" + annasKey, false},
		} {
			if got := mayUse(cfg, authRequest{Action: "read", IP: "10.0.0.9", Protocol: protocol, Path: path + c.id, Query: c.query}); got != c.want {
				t.Errorf("%s %s?%s: %v", protocol, c.id, c.query, got)
			}
		}
	}
	// An edge fetches the channel with its own key, as before.
	cfg.Edges = []Edge{{ID: "e1", Key: "edge-key"}}
	if !mayUse(cfg, authRequest{User: "edge-e1", Password: "edge-key", Action: "read", Protocol: "rtsps", Path: "live/shut"}) {
		t.Error("the edge must get the channel")
	}
	if (Config{EngineSecret: "s"}).knowsKey("") {
		t.Error("no key is no key")
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDropForbidden(t *testing.T) {
	st := loginStore(t)
	st.update(func(c *Config) error { c.Edges = []Edge{{ID: "e1", Key: "k"}}; return nil })
	lists := map[string][]viewer{
		"/hls/sessions": {{ID: "h1", Path: "live/shut", Query: "direct=&key=" + annasKey}, {ID: "h2", Path: "live/shut"}, {ID: "h3", Path: "live/open"}},
		"/rtspsessions": {{ID: "own", Path: "live/shut", State: "read", RemoteAddr: "127.0.0.1:5"}, {ID: "r2", Path: "live/shut", State: "read", RemoteAddr: "10.0.0.1:5"}},
		"/rtspssessions": {{ID: "edge", Path: "live/shut", State: "read", User: "edge-e1", RemoteAddr: "10.0.0.2:5"},
			{ID: "s2", Path: "live/shut", State: "read", User: "edge-e2", RemoteAddr: "10.0.0.3:5"}},
		"/srt/conns": {{ID: "t1", Path: "live/shut", State: "read", Query: "key=" + annasKey}},
	}
	var kicked []string
	e := newEngine(st, nil, "")
	fresh := true
	e.checksLogins = func(edge string) bool { return fresh && edge == "e1" }
	e.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		path := strings.TrimPrefix(r.URL.Path, "/v3")
		if _, id, ok := strings.Cut(path, "/kick/"); ok {
			kicked = append(kicked, id)
			return nil, errors.New("lost")
		}
		b, _ := json.Marshal(map[string]any{"pageCount": 1, "items": lists[strings.TrimSuffix(path, "/list")]})
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
	})
	want := func(ids ...string) {
		t.Helper()
		kicked = nil
		e.dropForbidden(t.Context())
		if slices.Sort(kicked); !slices.Equal(kicked, ids) {
			t.Errorf("disconnected %v, want %v", kicked, ids)
		}
	}
	want("h2", "r2", "s2")
	want("h2", "r2", "s2") // as long as they are there
	fresh = false
	want("edge", "h2", "r2", "s2") // it cannot know who was removed
	fresh = true
	st.update(func(c *Config) error {
		c.Viewers = append(c.Viewers, Viewer{Name: "B", Key: strings.Repeat("b", 32)})
		return nil
	})
	want("h2", "r2", "s2") // a new viewer disconnects nobody
	st.update(func(c *Config) error { c.Viewers[0].Key = strings.Repeat("c", 32); return nil })
	want("h1", "h2", "r2", "s2", "t1")
	st.update(func(c *Config) error { c.Channels[1].Login = false; return nil })
	fresh = false
	want()
}

// What a removed edge or an old session of the owner knows ends with it.
func TestWatchKeyIsRenewed(t *testing.T) {
	st := loginStore(t)
	hash, _ := hashPassword("old-password", "salt")
	st.update(func(c *Config) error {
		c.PasswordSalt, c.PasswordHash, c.Edges = "salt", hash, []Edge{{ID: "e1", Key: "k"}}
		return nil
	})
	s := &Server{store: st, sessions: map[string]time.Time{}, cluster: newCluster(st, newEngine(st, nil, ""), nil, nil, "8080", "")}
	keys := []string{st.get().ownKey()}
	s.removeEdge(httptest.NewRecorder(), "e1")
	keys = append(keys, st.get().ownKey())
	s.changePassword(httptest.NewRecorder(), httptest.NewRequest("PUT", "/", strings.NewReader(`{"current":"old-password","new":"new-password"}`)))
	keys = append(keys, st.get().ownKey())
	if slices.Sort(keys); len(slices.Compact(keys)) != 3 {
		t.Error("the key must change each time")
	}
	if !viewerKeyForm.MatchString(keys[0]) {
		t.Error(keys[0])
	}
}

func TestChecksLogins(t *testing.T) {
	c := newCluster(nil, nil, nil, nil, "8080", "")
	c.heard("new", "10.0.0.1", nil, true)
	c.heard("old", "10.0.0.2", nil, false)
	c.heard("lost", "10.0.0.3", nil, true)
	c.edges["lost"].seen = time.Now().Add(-3 * time.Minute)
	if !c.checksLogins("new") || c.checksLogins("old") || c.checksLogins("lost") || c.checksLogins("unknown") {
		t.Error("only an edge that knows the present viewers gets the channels with login")
	}
}

// One address cannot keep the others from signing in.
func TestGate(t *testing.T) {
	var g gate
	hold, held := make(chan bool), make(chan bool, 10)
	for range 3 {
		go func() { g.check("10.0.0.1", func() bool { return <-hold }); held <- true }()
	}
	for waiting := 0; waiting < 3; time.Sleep(time.Millisecond) {
		g.mu.Lock()
		waiting = len(g.waiting)
		g.mu.Unlock()
	}
	if _, err := g.check("10.0.0.1", func() bool { return true }); err == nil {
		t.Error("too many from one address")
	}
	go func() { g.check("10.0.0.2", func() bool { return true }); held <- true }()
	for range 3 {
		hold <- true
	}
	for range 4 {
		<-held
	}
	if len(g.waiting) != 0 {
		t.Error(g.waiting)
	}
}

func TestViewerAccounts(t *testing.T) {
	st := loginStore(t)
	m := newManager(t.Context(), st, newEngine(st, nil, ""), "")
	s := &Server{store: st, manager: m, cluster: newCluster(st, nil, m, nil, "8080", ""), sessions: map[string]time.Time{}}
	st.update(func(c *Config) error { c.Channels[0].Enabled, c.Channels[1].Enabled = false, false; return nil }) // nothing to run
	call := func(h http.HandlerFunc, name, body string) *httptest.ResponseRecorder {
		w, r := httptest.NewRecorder(), httptest.NewRequest("POST", "/", strings.NewReader(body))
		r.SetPathValue("name", name)
		h(w, r)
		return w
	}
	for body, want := range map[string]int{`{"name":" Max Müller ","password":"long-enough"}`: 200, `{"name":"ANNA","password":"long-enough"}`: 400,
		`{"name":"Eve","password":"short"}`: 400, `{"name":"","password":"long-enough"}`: 400, `{"name":"a/b","password":"long-enough"}`: 400} {
		if w := call(s.addViewer, "", body); w.Code != want {
			t.Errorf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	key := func(name string) string { c := st.get(); return c.Viewers[c.findViewer(name)].Key }
	first := key("max müller")
	in := func(body string) *httptest.ResponseRecorder { return call(s.viewerSignIn, "", body) }
	for _, body := range []string{`{"name":"Max Müller","password":"wrong"}`, `{"name":"Nobody","password":"long-enough"}`, `{"name":"","password":""}`} {
		if w := in(body); w.Code != http.StatusForbidden || w.Header().Get("Set-Cookie") != "" {
			t.Errorf("%s: %d", body, w.Code)
		}
	}
	w := in(`{"name":"max müller","password":"long-enough"}`)
	if c := w.Header().Get("Set-Cookie"); w.Code != 200 || !strings.Contains(c, first) || !strings.Contains(c, "HttpOnly") {
		t.Fatal(w.Code, c)
	}

	// The key opens the channel from the cookie and from the address.
	st.update(func(c *Config) error { c.Channels[1].Enabled = true; return nil })
	watch := func(query, cookie string) (int, string) {
		w, r := httptest.NewRecorder(), httptest.NewRequest("GET", "/api/watch/shut"+query, nil)
		r.SetPathValue("id", "shut")
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: viewerHTTP, Value: cookie})
		}
		s.watchInfo(w, r)
		var a struct{ Key string }
		json.Unmarshal(w.Body.Bytes(), &a)
		return w.Code, a.Key
	}
	for _, c := range []struct {
		query, cookie string
		code          int
		key           string
	}{{"", "", 401, ""}, {"?key=x", "", 401, ""}, {"?key=" + first, "", 200, first}, {"", first, 200, first}, {"?key=" + annasKey, first, 200, annasKey}} {
		if code, key := watch(c.query, c.cookie); code != c.code || key != c.key {
			t.Errorf("%q %q: %d %s", c.query, c.cookie, code, key)
		}
	}
	st.update(func(c *Config) error { c.Channels[1].Enabled = false; return nil })

	if w := call(s.changeViewer, "Max Müller", `{}`); w.Code != 200 || key("Max Müller") == first || in(`{"name":"Max Müller","password":"long-enough"}`).Code != 200 {
		t.Error("new addresses must keep the password", w.Code)
	}
	second := key("Max Müller")
	if w := call(s.changeViewer, "Max Müller", `{"password":"another-one"}`); w.Code != 200 || key("Max Müller") == second || in(`{"name":"Max Müller","password":"long-enough"}`).Code != 403 {
		t.Error("a new password ends the old one", w.Code)
	}
	if w := call(s.deleteViewer, "Max Müller", ``); w.Code != 200 || len(st.get().Viewers) != 1 {
		t.Error(w.Code)
	}
	if w := call(s.deleteViewer, "", ``); w.Code != 400 {
		t.Error("nobody has no name")
	}
}

func TestLoginOnEdges(t *testing.T) {
	st := loginStore(t)
	st.update(func(c *Config) error { c.Edges = []Edge{{ID: "e1", Key: "k", URL: "http://edge"}}; return nil })
	s := &Server{store: st, cluster: newCluster(st, nil, newManager(t.Context(), st, nil, ""), nil, "8080", "")}
	sync := func(body string, secure bool) (q fromMaster) {
		w, r := httptest.NewRecorder(), httptest.NewRequest("POST", "/api/edge/sync", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer e1:k")
		if secure {
			r.TLS = &tls.ConnectionState{}
		}
		s.edgeSync(w, r)
		if err := json.Unmarshal(w.Body.Bytes(), &q); err != nil {
			t.Fatal(w.Code, w.Body)
		}
		return q
	}
	// An older edge, or one without encryption, gets neither the channel nor its viewers.
	for _, q := range []fromMaster{sync(`{}`, true), sync(`{"logins":true}`, false)} {
		if len(q.Channels) != 1 || q.Channels[0].ID != "open" || q.Logins != nil {
			t.Errorf("%+v", q)
		}
		if cfg := st.get(); len(s.cluster.pick(cfg, "", true)) != 0 || len(s.cluster.pick(cfg, "", false)) != 1 {
			t.Error("viewers with a login must not go there")
		}
	}
	q := sync(`{"logins":true}`, true)
	if len(q.Channels) != 2 || !q.Channels[1].Login || len(s.cluster.pick(st.get(), "", true)) != 1 {
		t.Fatalf("%+v", q)
	}

	edge, _ := openStore(t.TempDir())
	edge.update(func(c *Config) error { c.Role, c.EdgeID, c.Master = "edge", "e1", &MasterLink{Key: "k"}; return nil })
	q.Logins = append(q.Logins, Viewer{Name: "Bad", Key: "short"})
	e := newEngine(edge, nil, "")
	e.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) { return nil, errors.New("off") })
	m := newManager(t.Context(), edge, e, "")
	m.ctx = canceled
	c := newCluster(edge, e, m, nil, "8080", "")
	c.keep(&q)
	cfg := edge.get()
	if len(cfg.Viewers) != 2 || !cfg.knowsKey(annasKey) || cfg.ownKey() != st.get().ownKey() {
		t.Errorf("%+v", cfg.Viewers)
	}
	if mayWatch(cfg, "live/shut", "hls", "") || !mayWatch(cfg, "live/shut", "hls", "key="+annasKey) || !mayWatch(cfg, "live/open", "hls", "") {
		t.Error("the edge must decide as its master does")
	}

	// As a master of its own it knows nobody.
	edge.update(func(c *Config) error { c.Master = nil; return nil })
	(&Server{store: edge, manager: m}).becomeMaster(httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil))
	if cfg := edge.get(); cfg.Role != "master" || cfg.Viewers != nil {
		t.Errorf("%s %v", cfg.Role, cfg.Viewers)
	}
}

func TestBalanceWithLogin(t *testing.T) {
	st := loginStore(t)
	st.update(func(c *Config) error { c.Edges = []Edge{{ID: "e1", Key: "k", URL: "http://edge"}}; return nil })
	s := &Server{store: st, cluster: newCluster(st, nil, nil, nil, "8080", "")}
	h := s.balance(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("here")) }))
	get := func(url string) string {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", url, nil))
		return w.Header().Get("Location")
	}
	shut := "/live/shut/index.m3u8?key=" + annasKey
	s.cluster.heard("e1", "10.0.0.5", nil, false)
	if get(shut) != "" || get("/live/open/index.m3u8") != "http://edge/live/open/index.m3u8" {
		t.Error("an older edge takes only channels without login")
	}
	s.cluster.heard("e1", "10.0.0.5", nil, true)
	if get(shut) != "http://edge"+shut || get(shut+"&direct") != "" {
		t.Error("the key goes along to the edge")
	}
}

func TestKeyNotInLogs(t *testing.T) {
	if got := viewerKeyText.ReplaceAllString("[SRT] read:live/a:::key="+annasKey+" x", "key=***"); strings.Contains(got, annasKey) {
		t.Error(got)
	}
}
