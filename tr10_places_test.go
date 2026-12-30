package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A controller switches, moves and activates streams while the sender goes on.
func TestSwitchedWhileRunning(t *testing.T) {
	_, m := testPEP(t)
	bridge := filepath.Join(t.TempDir(), "bridge")
	if err := os.WriteFile(bridge, []byte("#!/bin/sh\nexec sleep 60\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	defer func(path string, ready, jxs bool) { *tr10BridgePath, tr10Ready, tr10JXS = path, ready, jxs }(*tr10BridgePath, tr10Ready, tr10JXS)
	*tr10BridgePath, tr10Ready, tr10JXS = bridge, true, false
	m.store.cfg.EngineSecret = "engine-secret"
	m.ctx, m.engine = t.Context(), newEngine(m.store, nil, t.TempDir())
	m.engine.ready, m.engine.readyAt = map[string]bool{mainPath("cam"): true}, time.Now().Add(time.Hour)
	r := &running{live: true, info: &Program{Video: "h264", Width: 1280, Height: 720, FPS: 50, audioIndex: 1}}
	m.channels["cam"] = r
	defer func() {
		if r.tr10 != nil {
			r.tr10.stop()
		}
	}()
	change := func(fn func(c *Config)) {
		m.store.update(func(c *Config) error { fn(c); return nil })
		cfg := m.store.get()
		m.applyTR10(cfg, cfg.Channels[0], r)
	}
	out := func(fn func(o *TR10Output)) { change(func(c *Config) { fn(&c.Channels[0].TR10) }) }
	lines := func() (video, audio []string) {
		t.Helper()
		b, err := os.ReadFile(placesFile("cam"))
		l := strings.Split(string(b), "\n")
		if err != nil || len(l) != 3 {
			t.Fatalf("%q %v", b, err)
		}
		return strings.Fields(l[0]), strings.Fields(l[1])
	}
	started := func() { t.Helper(); waitFor(t, "start", func() bool { return r.tr10.age() > 0 }) }

	out(func(*TR10Output) {})
	started()
	sender, pid := r.tr10, r.tr10.pid
	video, audio := lines()
	if strings.Join(video[:5], " ") != "video 0 on 239.255.40.1:5004 -" || strings.Join(audio[:5], " ") != "audio 0 on 239.255.50.1:5004 -" || video[5] == audio[5] {
		t.Fatal(video, audio)
	}
	for _, x := range []struct {
		name       string
		do         func()
		field      int
		want       string // empty: another one than before
		key, sound bool   // what else changes: the key of the picture, the sound
	}{
		{name: "off", do: func() { out(func(o *TR10Output) { o.VideoOff = true }) }, field: 2, want: "off"},
		{name: "on", do: func() { out(func(o *TR10Output) { o.VideoOff = false }) }, field: 2, want: "on", key: true},
		{name: "moved", do: func() { out(func(o *TR10Output) { o.VideoGroup = "239.7.7.7:6000" }) }, field: 3, want: "239.7.7.7:6000"},
		{name: "again", do: func() { m.tr10Again("cam", "video", false) }, field: 1, want: "1"},
		{name: "off and on at once", do: func() {
			m.store.update(func(c *Config) error { c.Channels[0].TR10.VideoOff = true; return nil })
			m.tr10.describe(m.store.get(), m.store.get().Channels[0]) // as the NMOS node does
			out(func(o *TR10Output) { o.VideoOff = false })
		}, field: 2, want: "on", key: true},
		{name: "another key", do: func() { change(func(c *Config) { c.TR10.Keys[0].Secret = strings.Repeat("02", 16) }) }, field: 5, key: true, sound: true},
	} {
		x.do()
		v, a := lines()
		if x.want != "" && v[x.field] != x.want || (v[5] != video[5]) != x.key || (strings.Join(a, " ") != strings.Join(audio, " ")) != x.sound {
			t.Error(x.name, video, v, audio, a)
		}
		if _, err := os.Stat(v[5]); err != nil {
			t.Error(x.name, err)
		}
		if r.tr10 != sender || r.tr10.pid != pid {
			t.Fatal(x.name, "started the sender anew")
		}
		video, audio = v, a
	}

	// A port that has become too slow does not end what is running, but is a reason not to begin.
	slow := func(speed int) {
		ports.Lock()
		defer ports.Unlock()
		ip := tr10IP(m.store.get())
		p := ports.of[ip]
		p.speed, p.at = speed, time.Now()
		ports.of = map[string]portInfo{ip: p}
	}
	slow(1)
	defer slow(0)
	if out(func(o *TR10Output) { o.AudioOff = true }); r.tr10.pid != pid || !strings.Contains(first(lines()), " on ") {
		t.Error("a slow port took the picture away")
	}
	slow(0)
	out(func(o *TR10Output) { o.AudioOff = false })

	// A real change starts it anew, with the present addresses.
	out(func(o *TR10Output) { o.FEC, o.VideoOff = true, true })
	if r.tr10 == sender {
		t.Error("other settings change nothing")
	}
	started()
	if v, _ := lines(); v[2] != "off" || v[3] != "239.7.7.7:6000" {
		t.Error(v)
	}
	// The key is gone: nothing goes on.
	change(func(c *Config) { c.TR10.Keys = nil })
	waitFor(t, "end", func() bool { on, why := r.tr10.status(); return !on && strings.Contains(why, "is not in the settings") })
	if _, err := os.Stat(placesFile("cam")); err == nil {
		t.Error("the addresses stay behind")
	}
	// A picture that cannot be sent does not keep the sound while it is off, and says why when it is switched on.
	out(func(o *TR10Output) { o.KeyID, o.FEC, o.Video = "", false, "jxs" })
	started()
	if b, _ := os.ReadFile(placesFile("cam")); string(b) != "audio 0 on 239.255.50.1:5004 - -\n" {
		t.Errorf("%s", b)
	}
	out(func(o *TR10Output) { o.VideoOff = false })
	waitFor(t, "reason", func() bool { on, why := r.tr10.status(); return !on && strings.Contains(why, "without JPEG XS") })
	// Without any stream there is no sender.
	if out(func(o *TR10Output) { o.VideoOff, o.AudioOff = true, true }); r.tr10 != nil {
		t.Error("it runs for nothing")
	}
}

func first(a, _ []string) string { return strings.Join(a, " ") }

// A stream that comes back while the sender runs is not reported as broken before it could begin.
func TestHealthOfSwitchedStream(t *testing.T) {
	h, place, at := &tr10Health{}, outputPlace("cam", "video"), time.Now()
	see := func(packets int64, want int) {
		t.Helper()
		at = at.Add(time.Second)
		h.report(place, tr10Event{Packets: packets, tr10PathEvent: tr10PathEvent{Works: [2]bool{true}}}, at)
		if flow, _, total := h.look(place, at); flow.level != want || total.Late != 0 {
			t.Error(packets, flow, total)
		}
	}
	h.begin(place, [2]bool{true, false}, at)
	see(100, healthGood)
	see(200, healthGood)
	h.turn(place, [2]bool{true, false}, at) // off
	for range 10 {
		see(0, map[bool]int{true: healthGood, false: healthBad}[at.Add(time.Second).Sub(h.get(place).began) < healthFirst])
	}
	h.turn(place, [2]bool{true, false}, at) // on
	if flow, _, _ := h.look(place, at); flow.level != healthGood {
		t.Error(flow)
	}
	see(0, healthGood)
	see(150, healthGood)
	see(150, healthBad)
}
