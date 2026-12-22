package main

import (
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
	c := newCluster(nil, nil, nil, "8080")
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
