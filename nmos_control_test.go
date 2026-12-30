package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var healthy = NMOSHealth{Link: verdict{level: 1}, Flow: verdict{level: 1}, Essence: verdict{level: 1}, Source: ptr("internal")}

func (m *monitor) short() string {
	return fmt.Sprint(m.overall, " ", m.link.level, m.flow.level, m.sync.level, m.essence.level, " ", m.link.worse, m.flow.worse, m.sync.worse, m.essence.worse)
}

func TestMonitor(t *testing.T) {
	start := time.Unix(1000, 0)
	m := newMonitor()
	at := func(s float64) time.Time { return start.Add(time.Duration(s * float64(time.Second))) }
	look := func(s float64, h NMOSHealth, want string) {
		t.Helper()
		if m.see(h, at(s)); m.short() != want {
			t.Errorf("after %v s: %s, not %s", s, m.short(), want)
		}
	}
	message := func(p *string, want string) {
		t.Helper()
		if p == nil && want != "" || p != nil && *p != want {
			t.Errorf("message %v, not %q", p, want)
		}
	}
	lost, repaired := healthy, healthy
	lost.Flow = verdict{3, "packets are lost"}
	repaired.Flow = verdict{2, "repaired"}

	look(0, healthy, "0 1 0 0 0 0 0 0 0")
	look(1, lost, "0 1 0 0 0 0 0 0 0") // it is off
	m.activate(at(2))
	if m.short() != "1 1 1 0 1 0 0 0 0" {
		t.Error("no good start:", m.short())
	}
	look(2.5, lost, "1 1 1 0 1 0 0 0 0") // the quiet time
	look(4.9, lost, "1 1 1 0 1 0 0 0 0")
	look(5, lost, "3 1 3 0 1 0 1 0 0")
	message(m.message, "packets are lost")
	look(6, healthy, "3 1 3 0 1 0 1 0 0") // better, but does it last?
	look(8, lost, "3 1 3 0 1 0 1 0 0")
	look(9, repaired, "3 1 3 0 1 0 1 0 0")
	look(11, healthy, "3 1 3 0 1 0 1 0 0")
	look(12, healthy, "2 1 2 0 1 0 1 0 0") // never worse than partly for 3 seconds
	message(m.message, "repaired")
	look(14, healthy, "1 1 1 0 1 0 1 0 0")
	message(m.message, "Previously: repaired")
	message(m.flow.message, "Previously: repaired")
	look(15, repaired, "2 1 2 0 1 0 2 0 0") // at once, and counted
	look(16, lost, "3 1 3 0 1 0 3 0 0")

	m.reset()
	look(17, lost, "3 1 3 0 1 0 0 0 0")
	message(m.message, "") // taken back until there is another reason
	other := lost
	other.Flow.why = "no packets arrive"
	look(18, other, "3 1 3 0 1 0 0 0 0")
	message(m.message, "no packets arrive")

	m.activate(at(20)) // again, without having been off
	if m.short() != "1 1 1 0 1 0 0 0 0" || m.message != nil {
		t.Error("activating again:", m.short(), m.message)
	}
	look(21, lost, "1 1 1 0 1 0 0 0 0")
	m.deactivate() // straight to inactive
	if m.short() != "0 1 0 0 0 0 0 0 0" {
		t.Error("switched off:", m.short())
	}
	down := healthy
	down.Link = verdict{3, "eth0 is down"}
	look(22, down, "0 3 0 0 0 1 0 0 0") // the cable matters also then
	m.auto = false
	m.activate(at(23))
	if m.short() != "3 3 1 0 1 1 0 0 0" {
		t.Error("counters must stay:", m.short())
	}
	look(24, healthy, "3 3 1 0 1 1 0 0 0")
	look(27, healthy, "1 1 1 0 1 1 0 0 0")
	message(m.link.message, "Previously: eth0 is down")
	look(28, lost, "3 1 3 0 1 1 1 0 0")
	m.deactivate()
	m.activate(at(29)) // the counters stay, but the message is not about now
	message(m.flow.message, "Previously: packets are lost")
	message(m.message, "Previously: packets are lost")

	m = newMonitor() // the totals of a stream that had a monitor before
	m.activate(at(30))
	old := healthy
	old.Total.Lost = 500
	m.see(old, at(31))
	old.Total.Lost = 502
	if m.see(old, at(32)); m.counted().Lost != 2 {
		t.Error(m.counted())
	}
}

func TestMonitorClock(t *testing.T) {
	start := time.Unix(1000, 0)
	m := newMonitor()
	m.activate(start)
	clock := func(s int, level int, source *string, want string) {
		t.Helper()
		h := healthy
		h.Sync, h.Source = verdict{level: level}, source
		if m.see(h, start.Add(time.Duration(s)*time.Second)); m.short() != want {
			t.Errorf("after %d s: %s, not %s", s, m.short(), want)
		}
	}
	clock(4, 0, ptr("internal"), "1 1 1 0 1 0 0 0 0")
	clock(5, 1, ptr("a on eth0"), "1 1 1 1 1 0 0 0 0") // the first clock is no change for the worse
	clock(6, 1, ptr("b on eth0"), "2 1 1 2 1 0 0 1 0") // another one shows for the delay
	if *m.sync.message != "Source change from: a on eth0" {
		t.Error(*m.sync.message)
	}
	clock(7, 1, ptr("b on eth0"), "2 1 1 2 1 0 0 1 0")
	clock(10, 1, ptr("b on eth0"), "1 1 1 1 1 0 0 1 0")
	clock(11, 3, nil, "3 1 1 3 1 0 0 2 0")
	c := newMonitor() // the change shows, but the quiet time of the rest goes on
	c.see(healthy, start)
	c.activate(start)
	h := healthy
	h.Flow, h.Sync, h.Source = verdict{3, "x"}, verdict{level: 1}, ptr("a")
	c.see(h, start)
	h.Source = ptr("b")
	if c.see(h, start.Add(time.Second)); c.short() != "2 1 1 2 1 0 0 1 0" {
		t.Error(c.short())
	}
	if m.value(elementID{4, 10}).(*string) != nil {
		t.Error("a clock that is gone has a source")
	}
}

func TestStreamHealth(t *testing.T) {
	var h tr10Health
	now := time.Unix(1000, 0)
	see := func(place string, e tr10Event, flow, essence int) {
		t.Helper()
		now = now.Add(time.Second)
		h.report(place, e, now)
		if f, x, _ := h.look(place, now); f.level != flow || x.level != essence {
			t.Errorf("%+v: %v %v, not %d %d", e, f, x, flow, essence)
		}
	}
	in := inputPlace("c", "video")
	if f, _, _ := h.look(in, now); f.level != healthBad {
		t.Error("nothing runs, and all is well?")
	}
	h.begin(in, [2]bool{true, false}, now)
	see(in, tr10Event{Packets: 100}, 1, 1) // waits for the first picture
	see(in, tr10Event{Packets: 200, Good: 20}, 1, 1)
	see(in, tr10Event{Packets: 300, Good: 45, Repaired: 3}, 2, 1)
	see(in, tr10Event{Packets: 400, Good: 70, Repaired: 3, Lost: 2, Broken: 1}, 3, 2)
	see(in, tr10Event{Packets: 500, Good: 95, Repaired: 3, Lost: 2, Broken: 1, Late: 7}, 1, 1)
	see(in, tr10Event{Packets: 500, Good: 95, Repaired: 3, Lost: 2, Broken: 1, Late: 7}, 3, 3)
	for i := range 4 { // packets, but no pictures
		see(in, tr10Event{Packets: int64(600 + i), Good: 95, Repaired: 3, Lost: 2, Broken: 1, Late: 7}, 1, []int{1, 3, 3, 3}[i])
	}
	if _, _, n := h.look(in, now); n.Lost != 2 || n.Late != 7 {
		t.Errorf("%+v", n)
	}
	h.begin(in, [2]bool{true, false}, now) // a new program counts from 0
	see(in, tr10Event{Packets: 5, Lost: 1, Good: 1}, 1, 1)
	see(in, tr10Event{Packets: 9, Lost: 2, Good: 2}, 3, 1)
	see(in, tr10Event{Packets: 19, Lost: 2, Good: 3}, 1, 1)
	if _, _, n := h.look(in, now); n.Lost != 4 {
		t.Errorf("%+v", n)
	}
	h.ended(inputPlace("c", ""), "", now) // this server starts it anew
	if f, _, _ := h.look(in, now.Add(4*time.Second)); f.level != healthGood {
		t.Error("a short pause is a fault")
	}
	if f, _, _ := h.look(in, now.Add(6*time.Second)); f.level != healthBad {
		t.Error("a long pause is none")
	}
	h.ended(inputPlace("c", ""), "exit status 1: x | tr10-bridge: it broke | more", now)
	if f, _, _ := h.look(in, now); f != (verdict{healthBad, "it broke"}) {
		t.Error(f)
	}

	in = inputPlace("d", "audio")
	h.begin(in, [2]bool{true, true}, now)
	if f, _, _ := h.look(in, now); f != (verdict{healthBad, "waiting for the picture"}) {
		t.Error(f)
	}
	see(in, tr10Event{Packets: 100, PathPackets: [2]int64{100, 100}}, 1, 1)
	see(in, tr10Event{Packets: 200, PathPackets: [2]int64{200, 190}, PathLost: [2]int64{0, 10}}, 2, 1)
	see(in, tr10Event{Packets: 300, PathPackets: [2]int64{300, 290}, PathLost: [2]int64{0, 9}}, 1, 1) // one came late after all
	see(in, tr10Event{Packets: 400, PathPackets: [2]int64{300, 390}, PathLost: [2]int64{0, 9}}, 2, 1)

	out := outputPlace("c", "video")
	h.begin(out, [2]bool{true, true}, now)
	if f, _, _ := h.look(out, now.Add(healthFirst-time.Second)); f.level != healthGood {
		t.Error("an encoder that starts is a fault")
	}
	if f, _, _ := h.look(out, now.Add(healthFirst)); f.level != healthBad {
		t.Error("one that never starts is none")
	}
	works := tr10PathEvent{Works: [2]bool{true, true}}
	see(out, tr10Event{Packets: 100, tr10PathEvent: works}, 1, 1)
	see(out, tr10Event{Packets: 200, tr10PathEvent: works, Late: 1}, 2, 1)
	see(out, tr10Event{Packets: 300, tr10PathEvent: works, Late: 1, PathErrors: [2]int64{4, 0}}, 2, 1)
	see(out, tr10Event{Packets: 400, Late: 1, PathErrors: [2]int64{4, 0}}, 3, 1)
	see(out, tr10Event{Packets: 400, tr10PathEvent: works, Late: 1, PathErrors: [2]int64{4, 0}}, 3, 1)
	h.ended(outputPlace("c", ""), "no new picture", now)
	h.begin(out, [2]bool{false, true}, now) // the allowance for a start is not for one that failed
	if f, _, _ := h.look(out, now); f.level != healthBad {
		t.Error("a sender that failed is well again before it sends")
	}
	one := tr10PathEvent{Works: [2]bool{true, false}} // the only path is the helper's first one
	see(out, tr10Event{Packets: 100, tr10PathEvent: one}, 1, 1)
	see(out, tr10Event{Packets: 200, tr10PathEvent: one, PathErrors: [2]int64{7, 0}}, 3, 1)
	see(out, tr10Event{Packets: 300, PathErrors: [2]int64{7, 0}}, 3, 1)
	if _, _, n := h.look(out, now); n.Path != [2]uint64{4, 7} || n.Paths != [2]bool{false, true} {
		t.Errorf("%+v", n)
	}
	h.ended(outputPlace("c", ""), "rtsp://127.0.0.1/in/0123456789abcdef01234567: refused", now)
	if f, _, _ := h.look(out, now); strings.Contains(f.why, "0123") {
		t.Error("a stream key:", f.why)
	}
}

func TestHelperOutput(t *testing.T) {
	n := 0
	w := helperOutput{on: func(e tr10Event) { n += int(e.Packets) }}
	for _, x := range []string{"a\n{\"eve", "nt\":\"received_health\",\"packets\":3}\n{\"video\"", ":true}\n{\"event\":\"x\",\"packets\":4}\nlast"} {
		io.WriteString(&w, x)
	}
	if n != 7 || string(w.rest()) != "a\n{\"video\":true}\nlast" {
		t.Errorf("%d %q", n, w.rest())
	}
}

// ---- the device model ----

// command gives a result as a controller sees it.
func (c *control) try(t *testing.T, x *ncClient, oid, level, index int, arguments string) (status int, value any) {
	t.Helper()
	b := c.handle(x, []byte(fmt.Sprintf(`{"messageType":0,"commands":[{"handle":7,"oid":%d,"methodId":{"level":%d,"index":%d},"arguments":%s}]}`, oid, level, index, arguments)))
	var a struct {
		MessageType int
		Responses   []struct {
			Handle int
			Result struct {
				Status       int
				Value        any
				ErrorMessage string
			}
		}
	}
	if json.Unmarshal(b, &a) != nil || a.MessageType != 1 || len(a.Responses) != 1 || a.Responses[0].Handle != 7 {
		t.Fatalf("answer %s", b)
	}
	r := a.Responses[0].Result
	if (r.Status >= 400) != (r.ErrorMessage != "") {
		t.Errorf("answer %s", b)
	}
	return r.Status, r.Value
}

func testClient(rights *ncRights) *ncClient {
	return &ncClient{ws: &webSocket{small: make(chan []byte, 100), over: make(chan struct{})}, wants: map[int]bool{}, rights: rights}
}

func TestDeviceModel(t *testing.T) {
	file := filepath.Join(t.TempDir(), "control.json")
	c := newControl(file)
	now := time.Unix(1000, 0)
	c.follow([]ncStream{{id: "s1", label: "Cam Video", sender: true, active: true}, {id: "r1", label: "In Audio"}}, now)
	x := testClient(nil)
	get := func(oid, level, index int) any {
		t.Helper()
		status, v := c.try(t, x, oid, 1, 1, fmt.Sprintf(`{"id":{"level":%d,"index":%d}}`, level, index))
		if status != 200 {
			t.Errorf("%dp%d of %d: %d", level, index, oid, status)
		}
		return v
	}
	// Every property of every object can be read, and is what its class says.
	for oid, o := range c.objects {
		for _, class := range ncLine(o.class) {
			for i, p := range class.properties {
				d := class.own["properties"].([]any)[i].(obj)
				v := get(oid, p.id.Level, p.id.Index)
				if v == nil && d["isNullable"] != true {
					t.Errorf("%s of %s is null", d["name"], o.path())
				}
				if _, list := v.([]any); v != nil && d["typeName"] != "NcClassId" && list != p.sequence {
					t.Errorf("%s of %s: %v", d["name"], o.path(), v)
				}
			}
		}
	}
	if v := get(1, 2, 2).([]any); len(v) != 4 {
		t.Errorf("%v", v)
	}
	if v := get(4, 1, 7); !reflect.DeepEqual(v, []any{obj{"contextNamespace": "x-nmos", "resource": obj{"resourceType": "sender", "id": "s1"}}}) {
		t.Errorf("%v", v)
	}
	if v := get(5, 1, 7).([]any)[0].(obj)["resource"].(obj)["resourceType"]; v != "receiver" {
		t.Errorf("%v", v)
	}

	for _, q := range []struct {
		oid, level, index int
		arguments         string
		status            int
		value             string // part of it
	}{
		{99, 1, 1, `{"id":{"level":1,"index":1}}`, 404, ""},
		{1, 1, 1, `{"id":{"level":1,"index":99}}`, 502, ""},
		{1, 1, 1, `{"id":{"level":3,"index":1}}`, 502, ""},
		{1, 1, 1, `{}`, 417, ""},
		{1, 1, 1, `null`, 417, ""},
		{1, 1, 99, `{}`, 501, ""},
		{2, 2, 1, `{"recurse":true}`, 501, ""},
		{1, 1, 2, `{"id":{"level":1,"index":5},"value":"x"}`, 405, ""},
		{1, 1, 2, `{"id":{"level":1,"index":6},"value":5}`, 417, ""},
		{1, 1, 2, `{"id":{"level":1,"index":6}}`, 417, ""},
		{1, 1, 2, `{"id":{"level":1,"index":6},"value":"` + strings.Repeat("ü", 200) + `"}`, 200, ""},
		{1, 1, 2, `{"id":{"level":1,"index":6},"value":"` + strings.Repeat("ü", 201) + `"}`, 417, ""},
		{1, 1, 2, `{"id":{"level":1,"index":6},"value":null}`, 200, ""},
		{1, 1, 3, `{"id":{"level":2,"index":2},"index":1}`, 200, "ClassManager"},
		{1, 1, 3, `{"id":{"level":2,"index":2},"index":4}`, 414, ""},
		{1, 1, 3, `{"id":{"level":2,"index":2},"index":-1}`, 414, ""},
		{1, 1, 3, `{"id":{"level":1,"index":7},"index":0}`, 414, ""},
		{1, 1, 3, `{"id":{"level":1,"index":1},"index":0}`, 406, ""},
		{1, 1, 4, `{"id":{"level":2,"index":2},"index":0,"value":1}`, 405, ""},
		{1, 1, 5, `{"id":{"level":2,"index":2},"value":1}`, 405, ""},
		{1, 1, 6, `{"id":{"level":2,"index":2},"index":0}`, 405, ""},
		{1, 1, 6, `{"id":{"level":1,"index":6},"index":0}`, 406, ""},
		{1, 1, 7, `{"id":{"level":2,"index":2}}`, 200, "4"},
		{1, 1, 7, `{"id":{"level":1,"index":7}}`, 200, "nil"},
		{3, 1, 7, `{"id":{"level":3,"index":1}}`, 200, "9"},
		{1, 2, 1, `{"recurse":false}`, 200, "sender-s1"},
		{1, 2, 2, `{"path":["receiver-r1"]}`, 200, "In Audio"},
		{1, 2, 2, `{"path":["nobody"]}`, 404, ""},
		{1, 2, 2, `{"path":[]}`, 417, ""},
		{1, 2, 3, `{"role":"SENDER","caseSensitive":false,"matchWholeString":false,"recurse":true}`, 200, "sender-s1"},
		{1, 2, 3, `{"role":"SENDER","caseSensitive":true,"matchWholeString":false,"recurse":true}`, 200, "[]"},
		{1, 2, 3, `{"role":"sender","caseSensitive":true,"matchWholeString":true,"recurse":true}`, 200, "[]"},
		{1, 2, 4, `{"classId":[1,2],"includeDerived":true,"recurse":true}`, 200, "receiver-r1"},
		{1, 2, 4, `{"classId":[1,2],"includeDerived":false,"recurse":true}`, 200, "[]"},
		{3, 3, 1, `{"classId":[1,2,2,1],"includeInherited":true}`, 200, "statusReportingDelay"},
		{3, 3, 1, `{"classId":[1,2,2,1],"includeInherited":false}`, 200, "streamStatus"},
		{3, 3, 1, `{"classId":[1,9],"includeInherited":false}`, 417, ""},
		{3, 3, 2, `{"name":"NcTouchpointNmos","includeInherited":true}`, 200, "contextNamespace"},
		{3, 3, 2, `{"name":"nothing","includeInherited":true}`, 417, ""},
		{4, 1, 2, `{"id":{"level":3,"index":3},"value":5}`, 200, ""},
		{4, 1, 2, `{"id":{"level":3,"index":3},"value":61}`, 417, ""},
		{4, 1, 2, `{"id":{"level":3,"index":3},"value":2.5}`, 417, ""},
		{4, 1, 2, `{"id":{"level":3,"index":3},"value":null}`, 417, ""},
		{4, 1, 2, `{"id":{"level":4,"index":14},"value":false}`, 200, ""},
		{4, 1, 2, `{"id":{"level":4,"index":14},"value":"no"}`, 417, ""},
		{4, 1, 2, `{"id":{"level":2,"index":1},"value":false}`, 406, ""},
		{4, 1, 2, `{"id":{"level":1,"index":6},"value":"Stage"}`, 200, ""},
		{2, 1, 2, `{"id":{"level":3,"index":7},"value":"Hall 1"}`, 200, ""},
		{4, 4, 1, `{}`, 200, "unsent"},
		{4, 4, 2, `{}`, 200, ""},
		{4, 4, 3, `{}`, 501, ""},
		{5, 4, 1, `{}`, 200, "lost"},
		{5, 4, 2, `{}`, 200, "late"},
		{5, 4, 3, `{}`, 200, ""},
	} {
		if o := c.objects[4]; o != nil {
			o.monitor.total.Paths = [2]bool{true, false}
		}
		status, v := c.try(t, x, q.oid, q.level, q.index, q.arguments)
		if status != q.status || !strings.Contains(fmt.Sprint(v), strings.ReplaceAll(q.value, "nil", "<nil>")) {
			t.Errorf("%d %dm%d %s: %d %.200v", q.oid, q.level, q.index, q.arguments, status, v)
		}
	}

	// A stream that goes away and comes back gets a new ID and keeps its label, also after a restart.
	c.follow(nil, now)
	c.follow([]ncStream{{id: "s1", label: "Cam Video", sender: true}}, now)
	if c.objects[4] != nil || get(6, 1, 6) != "Stage" || get(6, 3, 3) != 5.0 || get(6, 4, 14) != false {
		t.Error("what a controller wrote is gone")
	}
	c.save()
	os.WriteFile(file, []byte(strings.Replace(string(must(os.ReadFile(file))), "{", `{"root.gone": null,`, 1)), 0o600)
	again := newControl(file)
	if again.keep(); !again.save() {
		t.Error("not saved")
	}
	again.follow([]ncStream{{id: "s1", label: "Cam Video", sender: true}}, now)
	if c = again; get(4, 1, 6) != "Stage" || get(4, 3, 3) != 5.0 || get(4, 4, 14) != false || get(2, 3, 7) != "Hall 1" {
		t.Error("what a controller wrote is gone after a restart")
	}
}

func TestDescriptors(t *testing.T) {
	names := map[any]bool{nil: true}
	for _, d := range ncModel.types {
		names[d["name"]] = true
	}
	for _, c := range ncModel.classes {
		for _, x := range ncLine(c.id) {
			for _, p := range x.own["properties"].([]any) {
				if n := p.(obj)["typeName"]; !names[n] {
					t.Errorf("no type %v", n)
				}
			}
		}
		if len(c.id) > 1 && ncClassOf(c.id[:len(c.id)-1]) == nil {
			t.Errorf("%v has no parent", c.id)
		}
	}
	for _, d := range ncModel.types {
		if p := d["parentType"]; !names[p] {
			t.Errorf("no type %v", p)
		}
		own, _ := d["fields"].([]any)
		all, _ := ncType(d["name"].(string), true)["fields"].([]any)
		above, _ := d["parentType"].(string)
		if more, _ := ncType(above, true)["fields"].([]any); len(all) != len(more)+len(own) {
			t.Errorf("%v has %d fields with those above", d["name"], len(all))
		}
	}
	if own, all := ncDescriptor([]int{1, 2, 2, 2}, false), ncDescriptor([]int{1, 2, 2, 2}, true); len(own["properties"].([]any)) != 14 || len(all["properties"].([]any)) != 26 {
		t.Error("inherited properties")
	}
}

func TestControlMessages(t *testing.T) {
	c := newControl("")
	x := testClient(nil)
	for text, want := range map[string]string{
		`{`:                   `"messageType":5`,
		`[]`:                  `"messageType":5`,
		`{"not_a":"command"}`: `"messageType":5`,
		`{"messageType":7}`:   `"messageType":5`,
		`{"messageType":2}`:   `"messageType":5`,
		`{"messageType":0}`:   `"messageType":5`,
		`{"messageType":"0"}`: `"messageType":5`,
		`{"messageType":3}`:   `"messageType":5`,
		`{"messageType":3,"subscriptions":["1"]}`:                                                  `"messageType":5`,
		`{"messageType":3,"subscriptions":[3,1,1,77,-1]}`:                                          `{"messageType":4,"subscriptions":[3,1]}`,
		`{"messageType":3,"subscriptions":[]}`:                                                     `{"messageType":4,"subscriptions":[]}`,
		`{"messageType":0,"commands":[]}`:                                                          `{"messageType":1,"responses":[]}`,
		`{"messageType":0,"commands":[{"handle":0,"oid":1,"methodId":{"level":1,"index":1}}]}`:     `"messageType":5`,
		`{"messageType":0,"commands":[{"handle":65536,"oid":1,"methodId":{"level":1,"index":1}}]}`: `"messageType":5`,
		`{"messageType":0,"commands":[{"handle":"a","oid":1,"methodId":{"level":1,"index":1}}]}`:   `"messageType":5`,
		`{"messageType":0,"commands":[{"handle":1,"methodId":{"level":1,"index":1}}]}`:             `"messageType":5`,
		`{"messageType":0,"commands":[{"handle":1,"oid":1,"methodId":{"level":1}}]}`:               `"messageType":5`,
		`{"messageType":0,"commands":[{"handle":1,"oid":1,"methodId":{"level":1,"index":1}}]}`:     `"status":417`,
	} {
		if got := string(c.handle(x, []byte(text))); !strings.Contains(got, want) {
			t.Errorf("%s: %s", text, got)
		}
	}
	// Asking for everything a thousand times in one message must not fill the memory.
	one := `{"handle":1,"oid":3,"methodId":{"level":1,"index":1},"arguments":{"id":{"level":3,"index":2}}}`
	b := c.handle(x, []byte(`{"messageType":0,"commands":[`+strings.Repeat(one+",", 500)+one+`]}`))
	if len(b) > controlAnswer+200_000 || !strings.Contains(string(b), `"status":413`) {
		t.Errorf("an answer of %d bytes", len(b))
	}
}

func TestControlNotifications(t *testing.T) {
	c := newControl("")
	now := time.Unix(1000, 0)
	s := []ncStream{{id: "s1", label: "Cam Video", sender: true}}
	c.follow(s, now)
	x, other := testClient(nil), testClient(nil)
	c.clients[x], c.clients[other] = true, true
	c.subscribe(x, []int{1, 4})
	heard := func() string {
		text := ""
		for {
			select {
			case b := <-x.ws.small:
				var m struct {
					Notifications []struct {
						Oid       int
						EventData struct {
							PropertyId elementID
							Value      any
						}
					}
				}
				if json.Unmarshal(b[strings.IndexByte(string(b), '{'):], &m) != nil {
					t.Fatalf("%q", b)
				}
				for _, n := range m.Notifications {
					text += fmt.Sprintf("%d:%dp%d ", n.Oid, n.EventData.PropertyId.Level, n.EventData.PropertyId.Index)
				}
				text += "| "
			default:
				return text
			}
		}
	}
	// The overall status comes together with what it is made of.
	s[0].active = true
	if c.follow(s, now); heard() != "4:3p1 4:4p4 4:4p11 | " {
		t.Error("switched on")
	}
	lost := healthy
	lost.Flow = verdict{3, "x"}
	look := func(h NMOSHealth, seconds int) string {
		c.look(now.Add(time.Duration(seconds)*time.Second), func(string) NMOSHealth { return h })
		return heard()
	}
	if got := look(healthy, 1); got != "4:4p10 | " { // the source of the clock
		t.Error(got)
	}
	if got := look(lost, 2) + look(healthy, 3); got != "" {
		t.Error("in the quiet time:", got)
	}
	if got := look(lost, 4); got != "4:3p1 4:3p2 4:4p4 4:4p5 4:4p6 | " {
		t.Error(got)
	}
	if got := look(lost, 5); got != "" {
		t.Error("again:", got)
	}
	s[0].again = true
	if c.follow(s, now.Add(10*time.Second)); heard() != "4:3p1 4:3p2 4:4p4 4:4p5 4:4p6 | " {
		t.Error("activated again")
	}
	c.try(t, x, 4, 1, 2, `{"id":{"level":1,"index":6},"value":"Stage"}`)
	if got := heard(); got != "1:2p2 4:1p6 | " && got != "4:1p6 1:2p2 | " {
		t.Error("a label:", got)
	}
	if c.follow(nil, now); heard() != "1:2p2 | " || x.wants[4] {
		t.Error("a stream that is gone")
	}
	if len(other.ws.small) != 0 {
		t.Error("somebody hears what they did not ask for")
	}
	// Whoever does not read is dropped.
	c.subscribe(x, []int{1})
	for i := range 101 {
		c.try(t, x, 1, 1, 2, fmt.Sprintf(`{"id":{"level":1,"index":6},"value":"%d"}`, i))
	}
	select {
	case <-x.ws.over:
	default:
		t.Error("the queue grows")
	}
}

func TestControlRights(t *testing.T) {
	c := newControl("")
	c.follow([]ncStream{{id: "s1", sender: true}, {id: "s2", sender: true}}, time.Unix(1000, 0))
	const read, write, call = `{"id":{"level":1,"index":6}}`, `{"id":{"level":1,"index":6},"value":"x"}`, `{}`
	for _, q := range []struct {
		read, write []string
		want        string // read, write and reset of the root (not reset) and of the two senders
	}{
		{nil, nil, "401 401 401 401 401 401 401 401"},
		{[]string{"root.*"}, nil, "200 401 200 401 401 200 401 401"},
		{[]string{"root.sender-s1"}, nil, "401 401 200 401 401 401 401 401"},
		{nil, []string{"root.sender-s1"}, "401 401 401 200 200 401 401 401"},
		{[]string{"root.*"}, []string{"root.*"}, "200 200 200 200 200 200 200 200"},
		{[]string{"root"}, []string{"root"}, "200 200 401 401 401 401 401 401"},
	} {
		x := testClient(&ncRights{read: q.read, write: q.write})
		var got []string
		for _, oid := range []int{1, 4, 5} {
			a, _ := c.try(t, x, oid, 1, 1, read)
			b, _ := c.try(t, x, oid, 1, 2, write)
			got = append(got, fmt.Sprint(a), fmt.Sprint(b))
			if oid > 1 {
				r, _ := c.try(t, x, oid, 4, 2, call)
				got = append(got, fmt.Sprint(r))
			}
		}
		if s := strings.Join(got, " "); s != q.want {
			t.Errorf("%v %v: %s, not %s", q.read, q.write, s, q.want)
		}
		if may := len(c.subscribe(x, []int{1, 4, 5})); may != strings.Count(q.want[:3]+q.want[8:11]+q.want[20:23], "200") {
			t.Errorf("%v: %d subscriptions", q.read, may)
		}
	}
}

// ---- WebSocket ----

func wsSend(kind byte, last bool, text string) []byte {
	b := wsFrame(kind, []byte(text))
	if !last {
		b[0] &= 0x7f
	}
	b[1] |= 0x80
	at := len(b) - len(text)
	mask := []byte{1, 2, 3, 4}
	out := append(append([]byte{}, b[:at]...), mask...)
	for i, x := range []byte(text) {
		out = append(out, x^mask[i%4])
	}
	return out
}

func wsHear(r *bufio.Reader) (byte, string, error) {
	h := make([]byte, 2)
	if _, err := io.ReadFull(r, h); err != nil {
		return 0, "", err
	}
	n := int(h[1])
	if n == 126 {
		x := make([]byte, 2)
		io.ReadFull(r, x)
		n = int(binary.BigEndian.Uint16(x))
	} else if n == 127 {
		x := make([]byte, 8)
		io.ReadFull(r, x)
		n = int(binary.BigEndian.Uint64(x))
	}
	b := make([]byte, n)
	_, err := io.ReadFull(r, b)
	return h[0] & 15, string(b), err
}

// wsDial opens a connection to the control protocol of a server.
func wsDial(t *testing.T, srv *httptest.Server, query string, change func(h http.Header)) (net.Conn, *bufio.Reader, *http.Response) {
	t.Helper()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(10 * time.Second))
	r, _ := http.NewRequest("GET", srv.URL+nmosControl+query, nil)
	for k, v := range map[string]string{"Connection": "keep-alive, Upgrade", "Upgrade": "WebSocket", "Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ=="} {
		r.Header.Set(k, v)
	}
	if change != nil {
		change(r.Header)
	}
	r.Write(c)
	rd := bufio.NewReader(c)
	a, err := http.ReadResponse(rd, r)
	if err != nil {
		t.Fatal(err)
	}
	return c, rd, a
}

func TestWebSocket(t *testing.T) {
	n, _ := testNMOS(t)
	node, stop := context.WithCancel(context.Background())
	defer stop()
	srv := httptest.NewUnstartedServer(n.Handler())
	srv.Config.BaseContext = func(net.Listener) context.Context { return node }
	srv.Start()
	defer srv.Close()
	dial := func(change func(h http.Header)) (net.Conn, *bufio.Reader, *http.Response) {
		return wsDial(t, srv, "", change)
	}
	c, r, a := dial(nil)
	if a.StatusCode != 101 || a.Header.Get("Sec-WebSocket-Accept") != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatal(a.StatusCode, a.Header)
	}
	const ask, answer = `{"messageType":3,"subscriptions":[1]}`, `{"messageType":4,"subscriptions":[1]}`
	c.Write(wsSend(1, true, ask))
	if k, s, err := wsHear(r); k != 1 || s != answer {
		t.Error(k, s, err)
	}
	// In pieces, with a ping between them.
	c.Write(append(append(wsSend(1, false, ask[:9]), wsSend(9, true, "hi")...), wsSend(0, true, ask[9:])...))
	if k, s, err := wsHear(r); k != 10 || s != "hi" {
		t.Error(k, s, err)
	}
	if k, s, err := wsHear(r); k != 1 || s != answer {
		t.Error(k, s, err)
	}
	c.Write(wsSend(1, true, `{"messageType":0,"commands":[{"handle":1,"oid":3,"methodId":{"level":1,"index":1},"arguments":{"id":{"level":3,"index":2}}}]}`+strings.Repeat(" ", 300)))
	if k, s, err := wsHear(r); k != 1 || len(s) < 20_000 || !json.Valid([]byte(s)) { // a long frame
		t.Error(k, len(s), err)
	}
	c.Write(wsSend(8, true, "\x03\xe8"))
	if k, s, err := wsHear(r); k != 8 || s != "\x03\xe8" {
		t.Error(k, s, err)
	}
	if _, err := r.ReadByte(); err == nil {
		t.Error("still open")
	}

	for name, x := range map[string]struct {
		send []byte
		code int
	}{
		"not masked":     {wsFrame(1, []byte("{}")), 1002},
		"reserved bit":   {append([]byte{0xc1}, wsSend(1, true, "{}")[1:]...), 1002},
		"unknown kind":   {wsSend(3, true, "{}"), 1002},
		"binary":         {wsSend(2, true, "{}"), 1003},
		"nothing begun":  {wsSend(0, true, "{}"), 1002},
		"begun twice":    {append(wsSend(1, false, "{"), wsSend(1, true, "}")...), 1002},
		"long ping":      {wsSend(9, true, strings.Repeat("x", 126)), 1002},
		"ping in pieces": {wsSend(9, false, "x"), 1002},
		"too large":      {wsSend(1, true, strings.Repeat("x", wsMost+1))[:14], 1009},
		"endless":        {[]byte{0x81, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 1, 2, 3, 4}, 1009},
		"no UTF-8":       {wsSend(1, true, "\xff"), 1007},
	} {
		c, r, _ := dial(nil)
		c.Write(x.send)
		if k, s, err := wsHear(r); k != 8 || len(s) < 2 || int(binary.BigEndian.Uint16([]byte(s))) != x.code {
			t.Errorf("%s: %d %q %v", name, k, s, err)
		}
		c.Close()
	}
	for name, x := range map[string]struct {
		change func(h http.Header)
		code   int
	}{
		"no upgrade":  {func(h http.Header) { h.Del("Upgrade") }, 426},
		"old version": {func(h http.Header) { h.Set("Sec-WebSocket-Version", "8") }, 426},
		"no key":      {func(h http.Header) { h.Del("Sec-WebSocket-Key") }, 400},
		"short key":   {func(h http.Header) { h.Set("Sec-WebSocket-Key", "YWJj") }, 400},
	} {
		if c, _, a := dial(x.change); a.StatusCode != x.code {
			t.Errorf("%s: %d", name, a.StatusCode)
		} else {
			c.Close()
		}
	}

	// Not more than so many at once, and all of them end with the node.
	for n.control.open.Load() > 0 {
		time.Sleep(time.Millisecond)
	}
	var open []*bufio.Reader
	for range controlMost {
		_, r, a := dial(nil)
		if a.StatusCode != 101 {
			t.Fatal(a.StatusCode)
		}
		open = append(open, r)
	}
	if _, _, a := dial(nil); a.StatusCode != 503 {
		t.Error("one too many:", a.StatusCode)
	}
	stop()
	for _, r := range open {
		if k, s, err := wsHear(r); k != 8 || !strings.HasPrefix(s, "\x03\xe9") {
			t.Error(k, s, err)
		}
	}
}

func TestControlSignIn(t *testing.T) {
	n := authNode(t)
	srv := httptest.NewServer(n.Handler())
	defer srv.Close()
	token := func(change map[string]any) string { return signToken(testKey, rs512, testClaims(change)) }
	type m = map[string]any
	all := token(m{"x-nmos-control": m{"read": []string{"root.*"}, "write": []string{"root.*"}}})
	for name, x := range map[string]struct {
		query, head string
		code        int
	}{
		"nothing":              {"", "", 401},
		"header":               {"", all, 101},
		"address":              {"?access_token=" + all, "", 101},
		"other API":            {"", token(nil), 403},
		"other API, address":   {"?access_token=" + token(nil), "", 403},
		"empty":                {"", token(m{"x-nmos-control": m{}}), 403},
		"empty lists":          {"", token(m{"x-nmos-control": m{"read": []string{}}}), 403},
		"no object":            {"", token(m{"x-nmos-control": "*"}), 403},
		"no list":              {"", token(m{"x-nmos-control": m{"read": "root.*"}}), 403},
		"expired":              {"?access_token=" + token(m{"exp": time.Now().Unix() - 1}), "", 401},
		"both, header is bad":  {"?access_token=" + all, "x", 401},
		"twice in the address": {"?access_token=" + all + "&access_token=" + all, "", 401},
	} {
		_, _, a := wsDial(t, srv, x.query, func(h http.Header) {
			if x.head != "" {
				h.Set("Authorization", "Bearer "+x.head)
			}
		})
		if a.StatusCode != x.code {
			t.Errorf("%s: %d", name, a.StatusCode)
		}
	}
	// Only here may the token be in the address.
	if w := askWith(n, "GET", "/x-nmos/node/v1.3/self?access_token="+all, ""); w.Code != 401 {
		t.Error("a token in another address:", w.Code)
	}
	// The connection ends with the token.
	_, r, a := wsDial(t, srv, "", func(h http.Header) {
		h.Set("Authorization", "Bearer "+token(m{"exp": time.Now().Unix() + 2, "x-nmos-control": m{"read": []string{"root.*"}}}))
	})
	if a.StatusCode != 101 {
		t.Fatal(a.StatusCode)
	}
	if k, s, err := wsHear(r); k != 8 || !strings.HasPrefix(s, "\x03\xf0") {
		t.Error(k, s, err)
	}
}

func TestClockForMonitors(t *testing.T) {
	var f ptpFollower
	is := func(level int, source string) {
		t.Helper()
		v, s := f.sync()
		if v.level != level || (s == nil) != (source == "") || s != nil && *s != source {
			t.Errorf("%v %v", v, s)
		}
	}
	is(healthOff, "internal") // no clock was ever there
	f.used, f.port, f.heard = true, "eth0", ptpState{GM: "AC-DE-48-FF-FE-00-00-01"}
	is(healthGood, "ac:de:48:ff:fe:00:00:01 on eth0")
	f.heard = ptpState{} // gone: not the own clock again, as if nothing were wrong
	is(healthBad, "")
}

func FuzzControl(f *testing.F) {
	f.Add([]byte(`{"messageType":0,"commands":[{"handle":1,"oid":4,"methodId":{"level":1,"index":3},"arguments":{"id":{"level":4,"index":2},"index":0,"value":1}}]}`))
	f.Add([]byte(`{"messageType":3,"subscriptions":[1,2]}`))
	c := newControl("")
	c.follow([]ncStream{{id: "s1", sender: true}, {id: "r1", active: true}}, time.Unix(1000, 0))
	f.Fuzz(func(t *testing.T, b []byte) {
		if a := c.handle(testClient(nil), b); !json.Valid(a) {
			t.Errorf("%s", a)
		}
	})
}
