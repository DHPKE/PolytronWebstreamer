package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func (b quietBackend) SetSound(to map[string]map[int]int) error { return b.tr10Backend.SetSound(to) }

func soundSDP(channels int) string {
	s := sampleStreams()["audio"]
	s.Channels = channels
	return buildSDP(s)
}

func soundNode(t *testing.T) (*NMOS, *Manager) {
	n, m := testNMOS(t)
	sounds = soundFiles{}
	t.Cleanup(func() { sounds = soundFiles{} })
	t.Setenv("RUNTIME_DIRECTORY", t.TempDir())
	if err := sounds.setup(""); err != nil {
		t.Fatal(err)
	}
	m.store.update(func(c *Config) error {
		c.Channels[1].TR10In.Audio.SDP = soundSDP(8)
		c.Channels[1].TR10 = TR10Output{Audio: true, AudioGroup: "239.255.50.2:5004"}
		return nil
	})
	m.tr10Source("in", Program{Height: 1080, FPS: 50})
	sounds.write(m.store)
	n.refresh()
	return n, m
}

func soundFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(sounds.dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func TestSoundRoute(t *testing.T) {
	for _, x := range []struct {
		set      [2]int
		channels int
		to       [2]int
	}{{[2]int{}, 2, [2]int{1, 2}}, {[2]int{}, 1, [2]int{1, 1}}, {[2]int{}, 8, [2]int{1, 2}}, {[2]int{7, -1}, 8, [2]int{7, 0}},
		{[2]int{7, 1}, 2, [2]int{0, 1}}, {[2]int{2, 1}, 2, [2]int{2, 1}}, {[2]int{0, 1}, 2, [2]int{1, 1}}} {
		if to := route(x.set, x.channels); to != x.to {
			t.Errorf("%v of %d: %v", x.set, x.channels, to)
		}
	}
	for _, x := range []struct {
		set               [2]int
		side, n, channels int
		want              [2]int
	}{{[2]int{3, 8}, 0, 1, 2, [2]int{0, 8}}, {[2]int{}, 0, 0, 1, [2]int{-1, 0}}, {[2]int{5, 6}, 1, 2, 8, [2]int{5, 0}}, {[2]int{}, 1, 1, 1, [2]int{}},
		{[2]int{-1, 0}, 0, 4, 8, [2]int{4, 0}}} {
		if choose(&x.set, x.side, x.n, x.channels); x.set != x.want {
			t.Errorf("%+v: %v", x, x.set)
		}
	}
	for _, s := range []SoundMap{{In: [2]int{65, 1}}, {Out: [2]int{1, 3}}, {In: [2]int{0, -2}}} {
		if s.check() == nil {
			t.Error("accepted:", s)
		}
	}
}

func TestSoundMapping(t *testing.T) {
	n, m := soundNode(t)
	get := func(path string, v any) {
		t.Helper()
		if code, body := ask(t, n, "GET", nmosMapping+path, ""); code != 200 || json.Unmarshal([]byte(body), v) != nil {
			t.Fatal(path, code, body)
		}
	}
	var list []string
	get("/outputs/", &list)
	if !reflect.DeepEqual(list, []string{"programme-in/", "sent-cam/", "sent-in/"}) {
		t.Error(list)
	}
	var io struct {
		Inputs, Outputs map[string]struct {
			Parent   struct{ ID, Type *string }
			SourceID *string `json:"source_id"`
			Channels []obj
			Caps     struct {
				Inputs []*string `json:"routable_inputs"`
			}
		}
	}
	get("/io", &io)
	if in := io.Inputs["received-in"]; len(in.Channels) != 8 || *in.Parent.ID != nmosID(n.cfg.NodeID, "receiver/in/audio") || *in.Parent.Type != "receiver" {
		t.Errorf("%+v", in)
	}
	between := *io.Outputs["programme-in"].SourceID
	if p := io.Inputs["programme-in"].Parent; p.ID == nil || *p.ID != between || *p.Type != "source" || n.resources[between] == nil {
		t.Error("the sound between the two places is not one source")
	}
	if io.Inputs["programme-cam"].Parent.ID != nil || len(n.programmes()) != 1 {
		t.Error("a source for a channel that receives nothing over TR-10")
	}
	if f := soundFile(t, "in.in") + "|" + soundFile(t, "in.out") + "|" + soundFile(t, "cam.out"); f != "1 2|1 2|1 2" {
		t.Error("files:", f)
	}

	post := func(body string) (int, string) { return ask(t, n, "POST", nmosMapping+"/map/activations", body) }
	device, source := n.resources[n.deviceID()].version, n.resources[between].version
	code, body := post(`{"activation":{"mode":"activate_immediate"},"action":{"programme-in":{"1":{"input":"received-in","channel_index":6}},"sent-in":{"0":{"input":null,"channel_index":null}}}}`)
	if code != 200 || !strings.Contains(body, `"activation_time":"`) {
		t.Fatal(code, body)
	}
	if f := soundFile(t, "in.in") + "|" + soundFile(t, "in.out"); f != "1 7|0 2" {
		t.Error("files:", f)
	}
	if c := m.store.get().Channels[1].SoundMap; c != (SoundMap{In: [2]int{0, 7}, Out: [2]int{-1, 0}}) {
		t.Error("settings:", c)
	}
	if n.resources[n.deviceID()].version == device || n.resources[between].version == source {
		t.Error("no new version")
	}
	var active struct {
		Activation activation
		Map        map[string]map[string]soundRoute
	}
	get("/map/active/programme-in", &active)
	if x := active.Map["programme-in"]; len(active.Map) != 1 || *x["0"].Index != 0 || *x["1"].Index != 6 || *active.Activation.Mode != "activate_immediate" {
		t.Errorf("%+v", active)
	}
	get("/map/active", &active)
	if active.Map["sent-in"]["0"].Input != nil {
		t.Error("silence is not null")
	}

	// The source changes to one with fewer channels and back.
	set := func(channels int) {
		m.store.update(func(c *Config) error { c.Channels[1].TR10In.Audio.SDP = soundSDP(channels); return nil })
		sounds.write(m.store)
		n.refresh()
	}
	set(2)
	get("/map/active", &active)
	if active.Map["programme-in"]["1"].Input != nil || soundFile(t, "in.in") != "1 0" {
		t.Error("a channel that is not there is not silent")
	}
	set(8)
	if soundFile(t, "in.in") != "1 7" {
		t.Error("the choice was forgotten")
	}

	// The other side keeps what somebody else chose a moment ago, also when it is not there now.
	set(2)
	m.store.update(func(c *Config) error { c.Channels[1].SoundMap.In = [2]int{3, 8}; return nil })
	if code, _ := post(`{"activation":{"mode":"activate_immediate"},"action":{"programme-in":{"0":{"input":"received-in","channel_index":1}}}}`); code != 200 || m.store.get().Channels[1].SoundMap.In != [2]int{2, 8} {
		t.Error("the other side:", m.store.get().Channels[1].SoundMap)
	}
	m.store.update(func(c *Config) error { c.Channels[1].SoundMap.In = [2]int{1, 7}; return nil })
	set(8)

	for _, bad := range []string{``, `null`, `{}`, `{"activation":{"mode":"activate_immediate"}}`, `{"activation":{"mode":null},"action":{"sent-in":{}}}`,
		`{"activation":{"mode":"activate_immediate"},"action":{}}`,
		`{"activation":{"mode":"activate_later"},"action":{"sent-in":{}}}`,
		`{"activation":{"mode":"activate_scheduled_relative"},"action":{"sent-in":{}}}`,
		`{"activation":{"mode":"activate_immediate"},"action":{"nothing":{}}}`,
		`{"activation":{"mode":"activate_immediate"},"action":{"sent-in":null,"sent-in ":{}}}`,
		`{"activation":{"mode":"activate_immediate"},"action":{"sent-in":{"0":null}}}`,
		`{"activation":{"mode":"activate_immediate"},"action":{"sent-in":{"0":{"input":null}}}}`,
		`{"activation":{"mode":"activate_immediate"},"action":{"sent-in":{"0":{"input":null,"channel_index":1}}}}`,
		`{"activation":{"mode":"activate_immediate"},"action":{"sent-in":{"0":{"input":"programme-in","channel_index":null}}}}`,
		`{"activation":{"mode":"activate_immediate"},"action":{"sent-in":{"0":{"input":"programme-in","channel_index":2}}}}`,
		`{"activation":{"mode":"activate_immediate"},"action":{"sent-in":{"0":{"input":"programme-in","channel_index":-1}}}}`,
		`{"activation":{"mode":"activate_immediate"},"action":{"sent-in":{"0":{"input":"programme-in","channel_index":0.5}}}}`,
		`{"activation":{"mode":"activate_immediate"},"action":{"sent-in":{"2":{"input":"programme-in","channel_index":0}}}}`,
		`{"activation":{"mode":"activate_immediate"},"action":{"sent-in":{"0":{"input":"received-in","channel_index":0}}}}`,
		`{"activation":{"mode":"activate_immediate"},"action":{"programme-in":{"0":{"input":"received-in","channel_index":3}},"sent-in":{"0":{"input":"programme-cam","channel_index":0}}}}`} {
		if code, body := post(bad); code != http.StatusBadRequest {
			t.Error(bad, code, body)
		}
	}
	if soundFile(t, "in.in") != "1 7" {
		t.Error("a refused request changed something")
	}
}

func TestSoundPlanned(t *testing.T) {
	n, m := soundNode(t)
	post := func(body string) (int, string) { return ask(t, n, "POST", nmosMapping+"/map/activations/", body) }
	at := func(mode, when, output, input string, index string) string {
		return `{"activation":{"mode":"` + mode + `","requested_time":` + when + `},"action":{"` + output + `":{"0":{"input":"` + input + `","channel_index":` + index + `}}}}`
	}
	code, body := post(at("activate_scheduled_relative", `"100:0"`, "programme-in", "received-in", "4"))
	var plans map[string]struct{ Activation activation }
	if json.Unmarshal([]byte(body), &plans); code != 202 || len(plans) != 1 {
		t.Fatal(code, body)
	}
	id := ""
	for k := range plans {
		id = k
	}
	if code, _ := post(at("activate_immediate", "null", "programme-in", "received-in", "1")); code != http.StatusLocked {
		t.Error("a planned output is not locked:", code)
	}
	if code, _ := post(at("activate_immediate", "null", "sent-in", "programme-in", "1")); code != 200 {
		t.Error("another output is locked:", code)
	}
	if code, body := ask(t, n, "GET", nmosMapping+"/map/activations/"+id, ""); code != 200 || !strings.Contains(body, `"channel_index":4`) {
		t.Error(code, body)
	}
	if code, _ := ask(t, n, "DELETE", nmosMapping+"/map/activations/"+id, ""); code != http.StatusNoContent {
		t.Error("not called off:", code)
	}
	for _, method := range []string{"GET", "DELETE"} {
		if code, _ := ask(t, n, method, nmosMapping+"/map/activations/"+id, ""); code != 404 {
			t.Error(method, "still there:", code)
		}
	}
	if code, _ := post(at("activate_scheduled_relative", `"0:100000000"`, "programme-in", "received-in", "4")); code != 202 || soundFile(t, "in.in") != "1 2" {
		t.Error("not planned:", code)
	}
	for end := time.Now().Add(3 * time.Second); soundFile(t, "in.in") != "5 2"; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("a planned activation did not happen")
		}
	}
	if code, body := ask(t, n, "GET", nmosMapping+"/map/activations", ""); code != 200 || strings.TrimSpace(body) != "{}" {
		t.Error(body)
	}

	// An output that goes takes its plans with it.
	post(at("activate_scheduled_relative", `"100:0"`, "sent-in", "programme-in", "0"))
	m.store.update(func(c *Config) error { c.Channels[1].TR10.Audio = false; return nil })
	n.refresh()
	if len(n.sound.plans) != 0 || len(n.programmes()) != 0 {
		t.Error("the plan of an output that is gone is still there")
	}
	if code, _ := ask(t, n, "GET", nmosMapping+"/map/active/sent-in", ""); code != 404 {
		t.Error(code)
	}
}

func TestSoundFailsWhole(t *testing.T) {
	n, _ := soundNode(t)
	err := n.backend.SetSound(map[string]map[int]int{nmosID(n.cfg.NodeID, "sender/in/audio"): {0: 2, 1: 1}, "unknown": {0: 1}})
	if err == nil || errors.Is(err, os.ErrNotExist) || soundFile(t, "in.out") != "1 2" {
		t.Error("half of it was done:", err)
	}
}
