package main

// AMWA IS-08: controllers choose which channel of the sound goes where. Each
// channel of this server has up to two places for that: from the received
// stream to its programme, and from the programme to the sent stream. Between
// different channels nothing can be routed.

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

const nmosMapping = "/x-nmos/channelmapping/v1.0"

// soundStage is one of these places.
type soundStage struct {
	input, output string // IDs of IS-08
	end           string // ID of the receiver or the sender
	label         string
	receives      bool
	parent        obj // of the input
	source        any // of the output, nil: it is no source of IS-04
	channels      int // of the input; the output always has two
	to            [2]int
}

// soundPlan is an activation, planned or done.
type soundPlan struct {
	act    activation
	action map[string]map[string]soundRoute
	timer  *time.Timer
}

type soundRoute struct {
	Input *string `json:"input"`
	Index *int    `json:"channel_index"`
}

type nmosSound struct {
	stages []soundStage // sorted by output
	plans  map[string]*soundPlan
	done   activation // the last one
}

func programSource(node, channel string) string { return nmosID(node, "source/"+channel+"/programme") }

// mapped tells whether the channels of a sent stream can be chosen. AES3 may
// hold undecoded sound, which has none that could be swapped.
func (s NMOSSender) mapped() bool { return s.Info.Kind == "audio" && !s.Info.aes3() }

// followSound takes over the places there are now, and drops planned
// activations whose output is gone. n.mu is held.
func (n *NMOS) followSound() {
	in, out := map[string]bool{}, map[string]bool{}
	id := func(key string) string { return strings.TrimSuffix(key, "/audio") }
	for _, r := range n.receivers {
		if r.Kind == "audio" {
			in[id(r.Key)] = true
		}
	}
	for _, s := range n.senders {
		if s.mapped() {
			out[id(s.Key)] = true
		}
	}
	var list []soundStage
	for _, r := range n.receivers {
		if r.Kind != "audio" {
			continue
		}
		s := soundStage{input: "received-" + id(r.Key), output: "programme-" + id(r.Key), end: r.ID, label: r.Label, receives: true,
			parent: obj{"id": r.ID, "type": "receiver"}, channels: 2, to: r.Route}
		if r.Info != nil && r.Info.Channels > 0 {
			s.channels = r.Info.Channels
		}
		if out[id(r.Key)] {
			s.source = programSource(n.cfg.NodeID, id(r.Key))
		}
		list = append(list, s)
	}
	for _, x := range n.senders {
		if !x.mapped() {
			continue
		}
		s := soundStage{input: "programme-" + id(x.Key), output: "sent-" + id(x.Key), end: x.ID, label: x.Label,
			parent: obj{"id": nil, "type": nil}, source: nmosID(n.cfg.NodeID, "source/"+x.Key), channels: 2, to: x.Route}
		if in[id(x.Key)] { // the same source at both ends says that the sound comes from the other place
			s.parent = obj{"id": programSource(n.cfg.NodeID, id(x.Key)), "type": "source"}
		}
		list = append(list, s)
	}
	slices.SortFunc(list, func(a, b soundStage) int { return strings.Compare(a.output, b.output) })
	for _, s := range list {
		if old := n.sound.at(s.output); old != nil && old.to != s.to {
			n.soundChanged(s)
		}
	}
	if !slices.EqualFunc(list, n.sound.stages, func(a, b soundStage) bool { return a.output == b.output && a.source == b.source }) {
		n.renew[n.deviceID()] = true // controllers read the places again
	}
	n.sound.stages = list
	for id, p := range n.sound.plans {
		for output := range p.action {
			if n.sound.at(output) == nil {
				p.timer.Stop()
				delete(n.sound.plans, id)
				break
			}
		}
	}
}

func (x *nmosSound) at(output string) *soundStage {
	for i := range x.stages {
		if x.stages[i].output == output {
			return &x.stages[i]
		}
	}
	return nil
}

// soundChanged gives the device and the source of the output a new version, as IS-08 asks for.
func (n *NMOS) soundChanged(s soundStage) {
	n.renew[n.deviceID()] = true
	if id, ok := s.source.(string); ok {
		n.renew[id] = true
	}
}

// programmes are the sources between two places, see followSound.
func (n *NMOS) programmes() (list []obj) {
	for _, s := range n.sound.stages {
		if id, ok := s.source.(string); ok && s.receives {
			list = append(list, obj{"id": id, "label": s.label + " Programme", "description": "The sound of the channel", "tags": obj{}, "caps": obj{},
				"device_id": n.deviceID(), "parents": []string{}, "clock_name": "clk0", "format": "urn:x-nmos:format:audio", "channels": audioChannels(2)})
		}
	}
	return list
}

func soundLabels(count int) []obj {
	list := audioChannels(count)
	for _, c := range list {
		delete(c, "symbol")
	}
	return list
}

func (s *soundStage) inputView() obj {
	name, text := s.label+" programme", "The sound of the channel"
	if s.receives {
		name, text = s.label+" received", "The sound of the TR-10 stream the channel receives"
	}
	return obj{"properties": obj{"name": name, "description": text}, "parent": s.parent,
		"channels": soundLabels(s.channels), "caps": obj{"reordering": true, "block_size": 1}}
}

func (s *soundStage) outputView() obj {
	name, text := s.label+" sent", "The sound of the TR-10 stream the channel sends"
	if s.receives {
		name, text = s.label+" programme", "The sound of the channel"
	}
	return obj{"properties": obj{"name": name, "description": text}, "source_id": s.source,
		"channels": soundLabels(2), "caps": obj{"routable_inputs": []any{s.input, nil}}}
}

func (s *soundStage) entries() map[string]soundRoute {
	m := map[string]soundRoute{}
	for k, n := range s.to {
		if n == 0 {
			m[strconv.Itoa(k)] = soundRoute{}
		} else {
			m[strconv.Itoa(k)] = soundRoute{&s.input, ptr(n - 1)}
		}
	}
	return m
}

func (p *soundPlan) view() obj { return obj{"activation": p.act, "action": p.action} }

// mappingAPI answers IS-08.
func (n *NMOS) mappingAPI(w http.ResponseWriter, r *http.Request, p []string) error {
	if len(p) == 0 {
		return n.get(w, r, []string{"inputs/", "outputs/", "map/", "io/"})
	}
	if len(p) == 2 && p[0] == "map" && p[1] == "activations" && r.Method == http.MethodPost {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return refuse(http.StatusBadRequest, "%v", err)
		}
		code, answer, err := n.routeSound(body)
		if err != nil {
			return err
		}
		n.refresh()
		nmosReply(w, code, answer)
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	views := func(outputs bool) map[string]obj {
		m := map[string]obj{}
		for i := range n.sound.stages {
			if s := &n.sound.stages[i]; outputs {
				m[s.output] = s.outputView()
			} else {
				m[s.input] = s.inputView()
			}
		}
		return m
	}
	switch p[0] {
	case "io":
		if len(p) == 1 {
			return n.get(w, r, obj{"inputs": views(false), "outputs": views(true)})
		}
	case "inputs", "outputs":
		m := views(p[0] == "outputs")
		if len(p) == 1 {
			list := []string{}
			for _, id := range slices.Sorted(maps.Keys(m)) {
				list = append(list, id+"/")
			}
			return n.get(w, r, list)
		}
		v := m[p[1]]
		if v == nil {
			return errNotFound
		}
		if p[0] == "outputs" {
			v["sourceid"] = v["source_id"] // its name in the address
			delete(v, "source_id")
		}
		if len(p) == 2 {
			list := []string{}
			for _, name := range slices.Sorted(maps.Keys(v)) {
				list = append(list, name+"/")
			}
			return n.get(w, r, list)
		}
		if x, ok := v[p[2]]; ok && len(p) == 3 {
			return n.get(w, r, x)
		}
	case "map":
		return n.soundMap(w, r, p[1:])
	}
	return errNotFound
}

// soundMap answers for the map and its activations. n.mu is held.
func (n *NMOS) soundMap(w http.ResponseWriter, r *http.Request, p []string) error {
	switch {
	case len(p) == 0:
		return n.get(w, r, []string{"activations/", "active/"})
	case p[0] == "active" && len(p) <= 2:
		m := obj{}
		for i := range n.sound.stages {
			if s := &n.sound.stages[i]; len(p) == 1 || p[1] == s.output {
				m[s.output] = s.entries()
			}
		}
		if len(p) == 2 && len(m) == 0 {
			return errNotFound
		}
		return n.get(w, r, obj{"activation": n.sound.done, "map": m})
	case p[0] == "activations" && len(p) == 1:
		m := obj{}
		for id, x := range n.sound.plans {
			m[id] = x.view()
		}
		return n.get(w, r, m)
	case p[0] == "activations" && len(p) == 2:
		x := n.sound.plans[p[1]]
		if x == nil {
			return errNotFound
		}
		if r.Method == http.MethodDelete {
			x.timer.Stop()
			delete(n.sound.plans, p[1])
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
		return n.get(w, r, x.view())
	}
	return errNotFound
}

// routeSound carries out or plans what a controller sends.
func (n *NMOS) routeSound(body []byte) (int, obj, error) {
	bad := func(format string, a ...any) (int, obj, error) {
		return 0, nil, refuse(http.StatusBadRequest, format, a...)
	}
	var q struct {
		Activation *struct {
			Mode      *string `json:"mode"`
			Requested *string `json:"requested_time"`
		} `json:"activation"`
		Action map[string]map[string]map[string]json.RawMessage `json:"action"`
	}
	if err := json.Unmarshal(body, &q); err != nil {
		return bad("the request could not be read: %v", err)
	}
	if q.Activation == nil || q.Activation.Mode == nil {
		return bad("activation needs a mode")
	}
	if len(q.Action) == 0 {
		return bad("action names no output")
	}
	act, wait, err := planned(*q.Activation.Mode, q.Activation.Requested)
	if err != nil {
		return 0, nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	plan := &soundPlan{act: act, action: map[string]map[string]soundRoute{}}
	for output, channels := range q.Action {
		s := n.sound.at(output)
		if s == nil {
			return bad("there is no output %.100q", output)
		}
		plan.action[output] = map[string]soundRoute{}
		for channel, e := range channels {
			if channel != "0" && channel != "1" {
				return bad("%s has no channel %.20q", output, channel)
			}
			var to soundRoute
			input, there := e["input"]
			index, also := e["channel_index"]
			if !there || !also || json.Unmarshal(input, &to.Input) != nil || json.Unmarshal(index, &to.Index) != nil {
				return bad("%s, channel %s: input and channel_index are needed, a name and a number or both null", output, channel)
			}
			switch {
			case (to.Input == nil) != (to.Index == nil):
				return bad("%s, channel %s: input and channel_index must both be null or both have a value", output, channel)
			case to.Input == nil:
			case *to.Input != s.input:
				return bad("%.100q cannot be routed to %s, only %s", *to.Input, output, s.input)
			case *to.Index < 0 || *to.Index >= s.channels:
				return bad("%s has no channel %d", s.input, *to.Index)
			}
			plan.action[output][channel] = to
		}
	}
	for _, x := range n.sound.plans {
		for output := range plan.action {
			if x.action[output] != nil {
				return 0, nil, refuse(http.StatusLocked, "an activation is planned for %s, delete it first", output)
			}
		}
	}
	id := newUUID()
	if *act.Mode == "activate_immediate" {
		if err := n.switchSound(plan); err != nil {
			return 0, nil, err
		}
		return http.StatusOK, obj{id: plan.view()}, nil
	}
	n.sound.plans[id] = plan
	plan.timer = time.AfterFunc(wait, func() {
		n.mu.Lock()
		if n.sound.plans[id] != plan {
			n.mu.Unlock()
			return // called off meanwhile
		}
		delete(n.sound.plans, id)
		if err := n.switchSound(plan); err != nil {
			calmLog.Write([]byte("NMOS: a planned switch of the sound failed: " + err.Error() + "\n"))
		}
		n.mu.Unlock()
		n.refresh()
	})
	return http.StatusAccepted, obj{id: plan.view()}, nil
}

// switchSound carries out an activation. Channels it does not name stay as they
// are. n.mu is held; refresh shows the result.
func (n *NMOS) switchSound(p *soundPlan) error {
	to := map[string]map[int]int{}
	for output, channels := range p.action {
		sides := map[int]int{}
		for channel, x := range channels {
			k, _ := strconv.Atoi(channel)
			if sides[k] = 0; x.Index != nil {
				sides[k] = *x.Index + 1
			}
		}
		to[n.sound.at(output).end] = sides
	}
	if err := n.backend.SetSound(to); err != nil {
		return refuse(http.StatusInternalServerError, "%v", err)
	}
	p.act.Time = ptr(taiText(taiNow()))
	n.sound.done = p.act
	for output := range p.action {
		n.soundChanged(*n.sound.at(output))
	}
	return nil
}

// planned checks when an activation is wanted, for IS-05 and IS-08.
func planned(mode string, requested *string) (act activation, wait time.Duration, err error) {
	act = activation{Mode: &mode}
	switch mode {
	case "activate_immediate":
		return act, 0, nil
	case "activate_scheduled_absolute", "activate_scheduled_relative":
	default:
		return act, 0, refuse(http.StatusBadRequest, "unknown activation mode")
	}
	t, err := parseTAI(requested)
	if err != nil {
		return act, 0, err
	}
	now := taiNow()
	at := time.Unix(0, 0).Add(t)
	if mode == "activate_scheduled_relative" {
		at = now.Add(t)
	}
	if wait = at.Sub(now); wait > 30*24*time.Hour {
		return act, 0, refuse(http.StatusBadRequest, "this time is too far away")
	}
	act.Requested, act.Time = requested, ptr(taiText(at))
	return act, max(wait, 0), nil
}
