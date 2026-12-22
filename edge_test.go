package main

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"os"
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
	c.heard("busy", "1.1.1.1", map[string]map[string]int{"a": {"hls": 9}})
	c.heard("idle", "1.1.1.2", map[string]map[string]int{"a": {"hls": 2}})
	c.heard("gone", "1.1.1.3", nil)
	c.edges["gone"].seen = time.Now().Add(-time.Minute)
	got := c.pick(cfg, "")
	if len(got) != 2 || got[0] != "http://idle" || got[1] != "http://busy" {
		t.Fatalf("got %v", got)
	}
	// Each new viewer counts, so a crowd is spread instead of landing on one edge.
	seen := map[string]int{}
	for range 14 {
		seen[c.pick(cfg, "")[0]]++
	}
	if seen["http://idle"] != 10 || seen["http://busy"] != 4 {
		t.Errorf("viewers were spread as %v", seen)
	}
	if got := c.pick(cfg, "idle"); len(got) != 1 || got[0] != "http://busy" {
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

func TestPairCodeIncludesCertificate(t *testing.T) {
	if pairCode("e1", "k", "pin-a") == pairCode("e1", "k", "pin-b") && pairCode("e1", "k", "pin-a") == pairCode("e1", "k", "pin-c") {
		t.Error("a different certificate should change the code")
	}
	if c := pairCode("e1", "k", "p"); len(c) != 4 || c != pairCode("e1", "k", "p") {
		t.Errorf("code %q", c)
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
