package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestMayUse(t *testing.T) {
	key := "0123456789abcdef0123456789abcdef"
	cfg := Config{Role: "master", EngineSecret: "secret",
		Channels: []Channel{{ID: "a", Enabled: true, Outputs: Outputs{HLS: true}}, {ID: "b"}},
		Edges:    []Edge{{ID: "e1", Key: key}}}
	for _, c := range []struct {
		name string
		q    authRequest
		want bool
	}{
		{"internal from this machine", authRequest{User: "internal", Password: "secret", IP: "127.0.0.1", Action: "publish"}, true},
		{"internal from the network", authRequest{User: "internal", Password: "secret", IP: "10.0.0.9", Action: "publish"}, false},
		{"internal without address", authRequest{User: "internal", Password: "secret", Action: "publish"}, false},
		{"internal, wrong password", authRequest{User: "internal", Password: "x", IP: "127.0.0.1", Action: "publish"}, false},
		{"edge reads a channel", authRequest{User: "edge-e1", Password: key, IP: "10.0.0.9", Action: "read", Protocol: "rtsp", Path: "live/a"}, true},
		{"edge reads a switched off channel", authRequest{User: "edge-e1", Password: key, Action: "read", Protocol: "rtsp", Path: "live/b"}, false},
		{"edge reads the WebRTC path", authRequest{User: "edge-e1", Password: key, Action: "read", Protocol: "rtsp", Path: "rtc/a"}, false},
		{"edge with wrong key", authRequest{User: "edge-e1", Password: key[1:], Action: "read", Protocol: "rtsp", Path: "live/a"}, false},
		{"unknown edge", authRequest{User: "edge-e2", Password: key, Action: "read", Protocol: "rtsp", Path: "live/a"}, false},
		{"edge publishes", authRequest{User: "edge-e1", Password: key, Action: "publish", Protocol: "rtsp", Path: "live/a"}, false},
		{"stranger over RTSP", authRequest{Action: "read", Protocol: "rtsp", Path: "live/a"}, false},
		{"viewer over HLS", authRequest{Action: "read", Protocol: "hls", Path: "live/a"}, true},
		{"edge over RTSPS", authRequest{User: "edge-e1", Password: key, Action: "read", Protocol: "rtsps", Path: "live/a"}, true},
		{"stranger over RTSPS", authRequest{Action: "read", Protocol: "rtsps", Path: "live/a"}, false},
	} {
		if got := mayUse(cfg, c.q); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
	cfg.Role = "edge"
	if mayUse(cfg, authRequest{User: "edge-e1", Password: key, Action: "read", Protocol: "rtsp", Path: "live/a"}) {
		t.Error("an edge must not serve other edges")
	}
}

func TestPick(t *testing.T) {
	cfg := Config{Edges: []Edge{{ID: "busy", URL: "http://busy"}, {ID: "idle", URL: "http://idle"},
		{ID: "gone", URL: "http://gone"}, {ID: "new", URL: "http://new"}}}
	c := newCluster(nil, nil, nil, nil, "8080", "")
	c.heard("busy", "1.1.1.1", map[string]map[string]int{"a": {"hls": 9}}, true)
	c.heard("idle", "1.1.1.2", map[string]map[string]int{"a": {"hls": 2}}, true)
	c.heard("gone", "1.1.1.3", nil, true)
	c.edges["gone"].seen = time.Now().Add(-time.Minute)
	got := c.pick(cfg, "", false)
	if len(got) != 2 || got[0] != "http://idle" || got[1] != "http://busy" {
		t.Fatalf("got %v", got)
	}
	// Each new viewer counts, so a crowd is spread instead of landing on one edge.
	seen := map[string]int{}
	for range 14 {
		seen[c.pick(cfg, "", false)[0]]++
	}
	if seen["http://idle"] != 10 || seen["http://busy"] != 4 {
		t.Errorf("viewers were spread as %v", seen)
	}
	if got := c.pick(cfg, "idle", false); len(got) != 1 || got[0] != "http://busy" {
		t.Errorf("an edge must not get itself as failover: %v", got)
	}
}

func TestMasterURL(t *testing.T) {
	for in, want := range map[string]string{
		"10.0.0.5": "http://10.0.0.5:8080", "10.0.0.5:9000": "http://10.0.0.5:9000",
		"https://tv.example.com/": "https://tv.example.com", " http://host:8080/x ": "http://host:8080",
	} {
		if got, err := masterURL(in); err != nil || got != want {
			t.Errorf("%q: got %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "ftp://host", "http://"} {
		if _, err := masterURL(in); err == nil {
			t.Errorf("%q was accepted", in)
		}
	}
}

func TestPairCode(t *testing.T) {
	codes := map[string]bool{}
	for _, c := range [][4]string{{"e1", "k", "p", "n"}, {"e2", "k", "p", "n"}, {"e1", "l", "p", "n"}, {"e1", "k", "q", "n"}, {"e1", "k", "p", "m"}} {
		code := pairCode(c[0], c[1], c[2], c[3])
		if !regexp.MustCompile(`^\d{3} \d{3}$`).MatchString(code) {
			t.Errorf("code %q", code)
		}
		codes[code] = true
	}
	if len(codes) != 5 {
		t.Error("ID, key, certificate and nonce must each change the code")
	}
}

// The edge shows its key only after the master named its nonce, and nobody
// sees or can accept a request before that.
func TestPairing(t *testing.T) {
	st, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st.update(func(c *Config) error { c.Role = "master"; return nil })
	s := &Server{store: st, cluster: newCluster(st, nil, newManager(t.Context(), st, nil, ""), testCerts(t), "8080", "")}
	id, key := "0011223344556677", strings.Repeat("ab", 24)
	call := func(h http.HandlerFunc, body, auth string) (int, string) {
		r, w := httptest.NewRequest("POST", "/", strings.NewReader(body)), httptest.NewRecorder()
		r.SetPathValue("id", id)
		r.Header.Set("Authorization", "Bearer "+auth)
		h(w, r)
		return w.Code, w.Body.String()
	}
	join := func(promise string) (int, string) {
		return call(s.edgeJoin, `{"id":"`+id+`","name":"Edge","port":"8080","promise":"`+promise+`"}`, "")
	}
	seen := func() int { _, q := s.cluster.masterView(st.get()); return len(q) }

	if code, _ := call(s.edgeJoin, `{"id":"`+id+`","name":"Edge","port":"8080","key":"`+key+`"}`, ""); code != http.StatusConflict {
		t.Error("an older edge must be told to update", code)
	}
	code, first := join(keyPromise(id, key))
	if code != 200 || seen() != 0 {
		t.Fatal(code, seen())
	}
	if code, _ := call(s.acceptEdge, "", ""); code != http.StatusNotFound {
		t.Error("accepted without a key")
	}
	if code, _ := call(s.edgeSync, `{}`, id+":"+strings.Repeat("cd", 24)); code != http.StatusUnauthorized || seen() != 0 {
		t.Error("another key than the promised one", code)
	}
	if code, _ := call(s.edgeSync, `{}`, id+":"+key); code != http.StatusAccepted || seen() != 1 {
		t.Fatal(code, seen())
	}
	_, q := s.cluster.masterView(st.get())
	var a struct{ Nonce string }
	json.Unmarshal([]byte(first), &a)
	if q[0].Code != pairCode(id, key, s.cluster.certs.pinFor(httptest.NewRequest("GET", "/", nil)), a.Nonce) {
		t.Error("the edge would show another code")
	}
	if code, second := join(keyPromise(id, key)); code != 200 || second == first || seen() != 0 {
		t.Error("each request needs a nonce of its own")
	}
	call(s.edgeSync, `{}`, id+":"+key)
	if code, _ := call(s.acceptEdge, "", ""); code != 200 || st.get().Edges[0].Key != key {
		t.Error("not accepted")
	}
	if code, _ := call(s.edgeSync, `{}`, id+":"+key); code != 200 {
		t.Error("the accepted edge", code)
	}
	for range maxJoins {
		code, _ = join(keyPromise(id, key))
	}
	if code != http.StatusTooManyRequests {
		t.Error("requests must be limited, or one of them gets the wanted code", code)
	}
}

// The edge must talk only to the certificate it pinned, and the master must
// show its own certificate to edges even when browsers get an uploaded one.
func TestLinkPinning(t *testing.T) {
	master, err := loadCerts(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other, _ := loadCerts(t.TempDir())
	if err := master.setSite(string(pemOf(t, other, true)), string(pemOf(t, other, false))); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(master.pinFor(r)))
	}))
	srv.TLS = &tls.Config{GetCertificate: master.get}
	srv.StartTLS()
	defer srv.Close()

	saw := ""
	res, err := (&http.Client{Transport: &http.Transport{TLSClientConfig: linkTLS("", &saw)}}).Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if saw != master.selfPin {
		t.Fatal("the edge did not see the master's own certificate")
	}
	if _, err := (&http.Client{Transport: &http.Transport{TLSClientConfig: linkTLS(master.selfPin, nil)}}).Get(srv.URL); err != nil {
		t.Errorf("pinned certificate refused: %v", err)
	}
	if _, err := (&http.Client{Transport: &http.Transport{TLSClientConfig: linkTLS(other.selfPin, nil)}}).Get(srv.URL); err == nil {
		t.Error("a different certificate was accepted")
	}
	// Browsers get the uploaded certificate. (httptest adds its own certificate
	// for clients without a server name; the real server has none.)
	res, err = (&http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: "tv.example.com"}}}).Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if got := certPin(res.TLS.PeerCertificates[0].Raw); got != other.selfPin {
		t.Error("browsers did not get the uploaded certificate")
	}
}

func pemOf(t *testing.T, c *Certs, cert bool) []byte {
	crt, key := c.selfFiles()
	f := key
	if cert {
		f = crt
	}
	b, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSetSiteChecks(t *testing.T) {
	c, _ := loadCerts(t.TempDir())
	other, _ := loadCerts(t.TempDir())
	if err := c.setSite(string(pemOf(t, c, true)), string(pemOf(t, other, false))); err == nil {
		t.Error("a key that does not fit was accepted")
	}
	if err := c.setSite("junk", "junk"); err == nil || c.siteInfo() != nil {
		t.Error("junk was accepted")
	}
	if err := c.setSite(string(pemOf(t, other, true)), string(pemOf(t, other, false))); err != nil || c.siteInfo() == nil {
		t.Errorf("a good certificate was refused: %v", err)
	}
	if c.removeSite() != nil || c.siteInfo() != nil {
		t.Error("the certificate was not removed")
	}
}

func TestPublicHosts(t *testing.T) {
	for _, c := range []struct {
		cfg  Config
		want string
	}{
		{Config{Role: "master"}, "[]"},
		{Config{Role: "master", PublicHost: "tv.example.com"}, `["tv.example.com"]`},
		{Config{Role: "edge", PublicHost: "ignored"}, "[]"},
		{Config{Role: "edge", Master: &MasterLink{PublicHost: "203.0.113.5"}}, `["203.0.113.5"]`},
	} {
		if got := publicHosts(c.cfg); got != c.want {
			t.Errorf("%+v: got %s", c.cfg, got)
		}
	}
	for _, bad := range []string{"http://x", "x:80", "a b", "x/y"} {
		if hostPattern.MatchString(bad) {
			t.Errorf("%q was accepted as a host", bad)
		}
	}
}

func TestEdgeNewAddress(t *testing.T) {
	for _, c := range []struct {
		url, auto, ip string
		since         time.Duration
		wantURL, want string
	}{
		{"http://10.0.0.5:8080", "", "10.0.0.5", 0, "http://10.0.0.5:8080", "10.0.0.5"},                     // accepted by an older version
		{"http://10.0.0.5:8080", "10.0.0.5", "10.0.0.9", time.Second, "http://10.0.0.5:8080", "10.0.0.5"},   // not settled yet
		{"http://10.0.0.5:8080", "10.0.0.5", "10.0.0.9", time.Hour, "http://10.0.0.9:8080", "10.0.0.9"},     // a new address
		{"https://tv.example.com", "10.0.0.5", "10.0.0.9", time.Hour, "https://tv.example.com", "10.0.0.5"}, // entered by a person
		{"http://192.0.2.1:8080", "10.0.0.5", "10.0.0.9", time.Hour, "http://192.0.2.1:8080", "10.0.0.5"},   // entered by a person
		{"http://10.0.0.5:8080", "10.0.0.5", "fd00::7", time.Hour, "http://[fd00::7]:8080", "fd00::7"},      // IPv6
	} {
		if u, auto := (Edge{URL: c.url, AutoIP: c.auto}).newAddress(c.ip, c.since); u != c.wantURL || auto != c.want {
			t.Errorf("%+v: %s %s", c, u, auto)
		}
	}
	if u, auto := (Edge{URL: "http://10.0.0.5:8080", AutoIP: "10.0.0.5", Manual: true}).newAddress("10.0.0.9", time.Hour); u != "http://10.0.0.5:8080" || auto != "10.0.0.5" {
		t.Errorf("entered by a person: %s %s", u, auto)
	}
}

// A machine that announces itself and passes the connection on to the real
// master must not take its place.
func TestFollowMaster(t *testing.T) {
	certs, err := loadCerts(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	keys := make(chan string, 10)
	master := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys <- r.Header.Get("Authorization")
		reply(w, map[string]any{"name": "Master", "addresses": []string{"127.0.0.1"}})
	}))
	master.TLS = &tls.Config{GetCertificate: certs.get}
	master.StartTLS()
	defer master.Close()
	forwarder, err := net.Listen("tcp", "127.0.0.2:0")
	if err != nil {
		t.Skip(err)
	}
	defer forwarder.Close()
	go func() {
		for {
			in, err := forwarder.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", master.Listener.Addr().String())
			if err != nil {
				in.Close()
				continue
			}
			go func() { io.Copy(out, in); out.Close() }()
			go func() { io.Copy(in, out); in.Close() }()
		}
	}()
	old := "https://127.0.0.9:8443"
	st, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st.update(func(c *Config) error {
		c.Role, c.EdgeID = "edge", "0011223344556677"
		c.Master = &MasterLink{URL: old, Pin: certs.selfPin, Key: "secret"}
		return nil
	})
	ended, cancel := context.WithCancel(context.Background())
	cancel() // so that apply() starts nothing
	c := newCluster(st, nil, newManager(ended, st, nil, ""), certs, "8080", "")
	hear := func(u string) { c.found = map[string]foundMaster{u: {URL: u, seen: time.Now()}} }

	hear("https://" + forwarder.Addr().String())
	c.followMaster(st.get())
	if got := st.get().Master.URL; got != old {
		t.Fatalf("the edge follows a forwarder: %s", got)
	}
	if len(keys) != 1 {
		t.Error("the forwarder should have led to the master") // or this test tests nothing
	}
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the key was sent to a stranger") }))
	defer other.Close()
	hear(other.URL)
	c.followMaster(st.get())
	if got := st.get().Master.URL; got != old {
		t.Fatalf("the edge follows a stranger: %s", got)
	}
	hear(master.URL)
	c.followMaster(st.get())
	if got := st.get().Master.URL; got != master.URL {
		t.Errorf("the edge must find its master again: %s", got)
	}
}

func TestKnownEdgeAsksAgain(t *testing.T) {
	cfg := Config{Role: "master", Edges: []Edge{{ID: "e1", Key: "old"}}}
	if isNewRequest(cfg, &joinRequest{ID: "e1", Key: "old"}) {
		t.Error("accepted already")
	}
	if !isNewRequest(cfg, &joinRequest{ID: "e1", Key: "new"}) || !isNewRequest(cfg, &joinRequest{ID: "e2", Key: "x"}) {
		t.Error("a person must be asked")
	}
}

// An edge's new address is kept only when the edge names it itself, and saving
// the edge's dialog does not bring back the address it had when it was opened.
func TestFollowEdge(t *testing.T) {
	st, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id, key := "0011223344556677", "00112233445566778899aabbccddeeff"
	st.update(func(c *Config) error {
		c.Role = "master"
		c.Edges = []Edge{{ID: id, Name: "Edge", Key: key, URL: "http://10.0.0.5:8080", AutoIP: "10.0.0.5"}}
		return nil
	})
	s := &Server{store: st, cluster: newCluster(st, nil, newManager(t.Context(), st, nil, ""), nil, "8080", "")}
	sync := func(from, body string) {
		t.Helper()
		r := httptest.NewRequest("POST", "/api/edge/sync", strings.NewReader(body))
		r.RemoteAddr = from + ":4000"
		r.Header.Set("Authorization", "Bearer "+id+":"+key)
		w := httptest.NewRecorder()
		s.edgeSync(w, r)
		if w.Code != http.StatusOK {
			t.Fatal(w.Code, w.Body)
		}
		// As if the edge had reported from there for a while.
		s.cluster.edges[id].ipSince = time.Now().Add(-2 * time.Minute)
	}
	save := func(body string) {
		t.Helper()
		r := httptest.NewRequest("PUT", "/api/edges/"+id, strings.NewReader(body))
		r.SetPathValue("id", id)
		w := httptest.NewRecorder()
		s.changeEdge(w, r)
		if w.Code != http.StatusOK {
			t.Fatal(w.Code, w.Body)
		}
	}
	want := func(u string, manual bool) {
		t.Helper()
		if e := st.get().Edges[0]; e.URL != u || e.Manual != manual {
			t.Errorf("got %s %v, want %s %v", e.URL, e.Manual, u, manual)
		}
	}
	for range 2 {
		sync("10.0.0.66", `{"addresses": ["10.0.0.9"]}`) // somebody passes the connection on
	}
	want("http://10.0.0.5:8080", false)
	for range 2 {
		sync("10.0.0.66", `{}`)
	}
	want("http://10.0.0.5:8080", false)
	for range 2 {
		sync("10.0.0.9", `{"addresses": ["172.17.0.1", "10.0.0.9"]}`)
	}
	want("http://10.0.0.9:8080", false)

	save(`{"name": "Hall", "url": ""}`)
	want("http://10.0.0.9:8080", false)
	if n := st.get().Edges[0].Name; n != "Hall" {
		t.Error(n)
	}
	save(`{"name": "Hall", "url": "http://edge.example:8080"}`)
	for range 2 {
		sync("10.0.0.12", `{"addresses": ["10.0.0.12"]}`)
	}
	want("http://edge.example:8080", true)
}
