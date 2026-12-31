package main

// NMOS of the Advanced Media Workflow Association: how controllers on the
// network find the TR-10 streams of this server and connect them (VSF
// TR-10-8). This file holds the state and the resources of IS-04 (discovery),
// nmos_http.go the interface with IS-05 (connections) and IS-11 (stream
// compatibility), nmos_registry.go the registration and the search.
//
// Everything here is made from what the backend (tr10_nmos.go) tells: the
// senders and receivers with their switches and descriptions.

import (
	"context"
	"crypto/sha1"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// NMOSSender is a stream this server sends or could send.
type NMOSSender struct {
	ID    string
	Key   string // of flow and source, stays the same like the ID
	Label string // the channel's name
	Role  string // Video, Audio or Data
	Info  StreamInfo
	Off   [2]bool // paths that are switched off; only with two network ports
	On    bool
	Input bool   // the channel has a signal
	Route [2]int // sound: the channel for the left and the right, 0: silence
}

// NMOSReceiver is an input that waits for a stream or receives one.
type NMOSReceiver struct {
	ID     string
	Key    string // like that of a sender
	Label  string
	Kind   string // video, audio or data
	Role   string
	JXS    bool // it can receive JPEG XS
	On     bool
	SDP    string
	Sender string // NMOS ID
	Group  string // what is received, empty: nothing yet
	Port   int
	Source string
	Path2  StreamPath  // the same for the second path
	Off    [2]bool     // paths that are switched off; only with two network ports
	Info   *StreamInfo // what the SDP says
	Keys   []string    // IDs of the keys it can use, nil: it takes only streams that are not encrypted
	Route  [2]int      // like that of a sender
}

func (r NMOSReceiver) refuses(s StreamInfo) error {
	if err := s.refused(r.Keys != nil, r.Keys); err != nil {
		return err
	}
	if s.Codec == "jxs" && !r.JXS {
		return errors.New("JPEG XS cannot be received now: this server sends it, or does not have it")
	}
	return nil
}

// NMOSBackend carries out what controllers want.
type NMOSBackend interface {
	Senders() []NMOSSender
	Receivers() []NMOSReceiver
	// SetSender switches a stream and moves it: to one place for each network port.
	SetSender(id string, to []NMOSPlace, on bool) error
	SetReceiver(id string, r TR10Receive) error
	// SetSound routes the sound of senders and receivers: for the left (0) and
	// the right (1) the channel, counted from 1, or 0 for silence.
	SetSound(to map[string]map[int]int) error
	// Adapt changes the format of a sender until the next start; an empty kind goes back to the settings.
	Adapt(id, kind, format string) error
	Formats(id string) []StreamInfo // what Adapt could give, the present one first
	Adapted(id string) bool
	// Health tells how a stream is doing; only Flow, Essence and Total.
	Health(key string, sender bool, now time.Time) NMOSHealth
}

// NMOSPlace is where a path of a stream goes. An empty group asks for an automatic one.
type NMOSPlace struct {
	Group string
	Port  int
	Off   bool
}

type NMOSConfig struct {
	NodeID, Label, IP string
	Port              int
	Registry          string // host:port, empty: look for one
	Browse            string // "", dns or mdns
	MAC, PortName     string
	// The second network port, for redundant streams. NMOS itself stays on the first.
	IP2, MAC2, PortName2 string
	// For HTTPS, see nmos_tls.go. Trust changes with the root certificate.
	Security, Host, Trust, Issuer string
	Login                         int // changes with what a person entered for the sign-in
}

// ips are the addresses of the network ports, one for each path of a stream.
func (c NMOSConfig) ips() []string {
	if c.IP2 == "" {
		return []string{c.IP}
	}
	return []string{c.IP, c.IP2}
}

type obj = map[string]any

const (
	nmosNode    = "/x-nmos/node/v1.3"
	nmosConnect = "/x-nmos/connection/v1.1"
	nmosCompat  = "/x-nmos/streamcompatibility/v1.0"
	nmosPort    = 8060
)

// resource is one IS-04 resource as it was last published.
type resource struct {
	kind    string // node, device, source, flow, sender, receiver
	id      string
	body    obj
	content string // without the version, to notice changes
	version string
}

// activation is the state of IS-05's "activation" object.
type activation struct {
	Mode      *string `json:"mode"`
	Requested *string `json:"requested_time"`
	Time      *string `json:"activation_time"`
}

// endpoint is what IS-05 keeps for a sender or a receiver.
type endpoint struct {
	kind           string // sender or receiver
	staged, active connection
	stagedAct      activation
	activeAct      activation
	timer          *time.Timer
	seen           string // the backend's settings the active ones came from
	touched        bool   // an activation needs a new version, also when nothing changed
	again          bool   // it was activated or connected anew, for its monitor

	constraints []obj // IS-11, of senders
}

type connection struct {
	Peer   *string // receiver_id or sender_id
	Enable bool
	Params []obj   // for each path
	SDP    *string // transport file of a receiver
	Type   *string
}

func (c connection) clone() connection {
	p := make([]obj, len(c.Params))
	for i := range p {
		p[i] = maps.Clone(c.Params[i])
	}
	c.Params = p
	return c
}

// flows tells whether at least one path is switched on.
func (c connection) flows() bool {
	return c.Enable && slices.ContainsFunc(c.Params, func(p obj) bool { return p["rtp_enabled"] == true })
}

type NMOS struct {
	cfg     NMOSConfig
	backend NMOSBackend
	changed chan struct{}

	mu        sync.Mutex
	senders   map[string]NMOSSender
	receivers map[string]NMOSReceiver
	ends      map[string]*endpoint
	resources map[string]*resource
	order     []string // of resources, parents first
	last      time.Time
	caps      map[string][2]string // of the senders: content and version
	clock     ptpState
	links     [2]bool // a cable is in the network ports
	linksAt   time.Time

	sound nmosSound
	renew map[string]bool // resources that need a new version although nothing in them changed

	reg  registration
	dns  *mdns
	look *lookout

	control *control // outlives the node

	web   *http.Client
	certs *Certs // only with HTTPS
	names localNames
	// Only with a sign-in, see nmos_auth.go and nmos_oauth.go.
	auth   *nmosAuth
	ticket *nmosTicket
}

// newNMOS makes a node. Without a control it gets one that keeps nothing.
func newNMOS(cfg NMOSConfig, b NMOSBackend, c *control) *NMOS {
	if c == nil {
		c = newControl("")
	}
	c.mu.Lock()
	c.serial = cfg.NodeID
	c.mu.Unlock()
	n := &NMOS{cfg: cfg, backend: b, control: c, web: &nmosClient, changed: make(chan struct{}, 1),
		ends: map[string]*endpoint{}, resources: map[string]*resource{}, caps: map[string][2]string{},
		sound: nmosSound{plans: map[string]*soundPlan{}}, renew: map[string]bool{}}
	n.refresh()
	return n
}

// Changed says that something about the streams may be different.
func (n *NMOS) Changed() {
	select {
	case n.changed <- struct{}{}:
	default:
	}
}

// stamp is a new version: the time in TAI, later than all before.
func (n *NMOS) stamp() string {
	t := taiNow().Round(0) // the clock alone, which somebody may set back
	if !t.After(n.last) {
		t = n.last.Add(time.Nanosecond)
	}
	n.last = t
	return taiText(t)
}

func taiText(t time.Time) string { return fmt.Sprintf("%d:%09d", t.Unix(), t.Nanosecond()) }

// nmosID makes a UUID (version 5) that is always the same for a server and a name.
func nmosID(node, name string) string {
	space, _ := hex.DecodeString(strings.ReplaceAll(node, "-", ""))
	h := sha1.Sum(append(space, name...))
	b := h[:16]
	b[6], b[8] = b[6]&0x0f|0x50, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func (n *NMOS) deviceID() string { return nmosID(n.cfg.NodeID, "device") }
func (n *NMOS) base() string {
	return n.proto() + "://" + net.JoinHostPort(n.host(), strconv.Itoa(n.cfg.Port))
}

// refresh takes over what the backend has now. Resources that changed get a
// new version, and the registry learns about them.
func (n *NMOS) refresh() {
	n.mu.Lock() // also while asking: an older state must not come after a newer one
	defer n.mu.Unlock()
	senders, receivers := n.backend.Senders(), n.backend.Receivers()
	n.clock = ptp.now()
	n.senders, n.receivers = map[string]NMOSSender{}, map[string]NMOSReceiver{}
	have := map[string]bool{}
	for _, s := range senders {
		n.senders[s.ID], have[s.ID] = s, true
		n.followSender(s)
	}
	for _, r := range receivers {
		n.receivers[r.ID], have[r.ID] = r, true
		n.followReceiver(r)
	}
	for id, e := range n.ends {
		if !have[id] {
			if e.timer != nil {
				e.timer.Stop()
			}
			delete(n.ends, id)
		}
	}
	n.followSound()
	n.monitor()
	n.publish()
	n.reg.wake()
}

// monitor tells the monitors which streams there are and which are switched on.
func (n *NMOS) monitor() {
	var list []ncStream
	for _, id := range slices.Sorted(maps.Keys(n.ends)) {
		e := n.ends[id]
		s := ncStream{id: id, sender: e.kind == "sender", active: e.active.Enable, again: e.again}
		if s.label = n.receivers[id].Label + " " + n.receivers[id].Role; s.sender {
			s.label = n.senders[id].Label + " " + n.senders[id].Role
		}
		e.again = false
		list = append(list, s)
	}
	n.control.follow(list, time.Now())
}

// watch looks at the streams, the cables and the clock for the monitors.
func (n *NMOS) watch(now time.Time) {
	n.mu.Lock() // the streams must not be switched meanwhile
	defer n.mu.Unlock()
	ips, names := n.cfg.ips(), []string{n.cfg.PortName, n.cfg.PortName2}
	if now.Sub(n.linksAt) >= time.Second {
		n.linksAt = now
		for i, ip := range ips {
			n.links[i] = portLinked(ip)
		}
	}
	link := verdict{level: healthGood}
	var down []string
	for i := range ips {
		if !n.links[i] {
			down = append(down, names[i])
		}
	}
	switch {
	case len(down) == len(ips):
		link = verdict{healthBad, strings.Join(down, ", ") + map[bool]string{true: " is down", false: " are down"}[len(down) == 1]}
	case down != nil:
		link = verdict{healthPartly, down[0] + " is down"}
	}
	clock, source := ptp.sync()
	n.control.look(now, func(id string) NMOSHealth {
		s, sends := n.senders[id]
		r := n.receivers[id]
		h := n.backend.Health(map[bool]string{true: s.Key, false: r.Key}[sends], sends, now)
		if e := n.ends[id]; e != nil && e.active.Enable {
			fault := ""
			switch {
			case !e.active.flows():
				fault = "every network path is switched off"
			case sends && !s.Input:
				fault = "the channel has no signal"
			case !sends && r.Info == nil:
				fault = "there is no description (SDP) of the stream"
			}
			if fault != "" {
				h.Flow = verdict{healthBad, fault}
				h.Essence = h.Flow
			}
		}
		h.Link, h.Sync, h.Source = link, clock, source
		return h
	})
}

func (n *NMOS) followSender(s NMOSSender) {
	var list []obj
	for i, ip := range n.cfg.ips() {
		to := s.Info.onPath(i)
		p := obj{"source_ip": ip, "destination_ip": to.Group, "source_port": tr10SourcePort, "destination_port": to.Port, "rtp_enabled": !s.Off[i]}
		if s.Info.Encrypted {
			maps.Copy(p, pepParams(s.Info.Privacy))
		}
		list = append(list, p)
	}
	n.follow(s.ID, "sender", s.On, list, nil, "")
}

func (n *NMOS) followReceiver(r NMOSReceiver) {
	var list []obj
	for i, ip := range n.cfg.ips() {
		p := obj{"source_ip": nil, "multicast_ip": nil, "interface_ip": ip, "destination_port": 5004, "rtp_enabled": !r.Off[i], "ext_link_offset_delay": 0}
		group, port, source := r.Group, r.Port, r.Source
		if i == 1 {
			group, port, source = r.Path2.Group, r.Path2.Port, r.Path2.Source
			if group == "" && r.Group != "" {
				p["rtp_enabled"] = false // a stream with one path
			}
		}
		if group != "" {
			p["multicast_ip"], p["destination_port"] = group, port
		}
		if source != "" {
			p["source_ip"] = source
		}
		if r.Keys != nil {
			used := Privacy{KeyID: r.Keys[0]}
			if r.Info != nil && r.Info.Encrypted {
				used = r.Info.Privacy // also of one that is refused now, so that switching on says why
			}
			maps.Copy(p, pepParams(used))
		}
		list = append(list, p)
	}
	var sdp *string
	if r.SDP != "" {
		sdp = &r.SDP
	}
	n.follow(r.ID, "receiver", r.On, list, sdp, r.Sender)
}

// follow brings an endpoint in line with the backend, unless it is already:
// what a controller activated comes back from the backend unchanged.
func (n *NMOS) follow(id, kind string, on bool, params []obj, sdp *string, peer string) {
	e := n.ends[id]
	text, _ := json.Marshal([]any{on, params, sdp, peer})
	if e != nil && e.seen == string(text) {
		return
	}
	c := connection{Enable: on, Params: params, SDP: sdp}
	if sdp != nil {
		c.Type = ptr("application/sdp")
	}
	if peer != "" {
		c.Peer = &peer
	}
	if e == nil {
		e = &endpoint{kind: kind}
		n.ends[id] = e
	} else {
		if kind == "sender" {
			c.Peer = e.active.Peer
		}
		if !on && !e.active.Enable { // switched off in other words
			for i, p := range c.Params {
				p["rtp_enabled"] = e.active.Params[i]["rtp_enabled"]
			}
		}
	}
	e.again = e.seen != "" && on
	changed := e.active.Params != nil && takeAllPrivacy(e.active.Params, c.Params)
	e.seen, e.active = string(text), c
	if changed && e.staged.Params != nil && (kind == "sender" || e.timer == nil) { // a planned activation brings its own
		takeAllPrivacy(e.staged.Params, c.Params)
	}
	n.delay(id, e)
	if e.timer == nil && !e.touched { // an activation keeps what was staged
		e.staged = e.active.clone()
	}
}

func ptr[T any](v T) *T { return &v }

// linkOffset is the delay of a receiver in microseconds: until a picture or a
// packet of sound is complete, with the time it waits for late packets. It
// cannot be changed, so it is both the smallest and the largest value.
func (n *NMOS) linkOffset(r NMOSReceiver) int {
	if r.Info == nil {
		return 0
	}
	wait := 0
	if n.cfg.IP2 != "" || r.Info.FEC {
		wait = 12_000 // for the copy on the other path or the error correction (MERGE_WAIT in bridge.h)
	}
	if r.Kind == "audio" {
		if r.Info.aes3() {
			wait += 85_333 // LATE in receive.c
		}
		return 10_000 + wait
	}
	return int(int64(r.Info.RateD)*1_000_000/int64(max(r.Info.RateN, 1))) + 2000 + wait
}

func (n *NMOS) receiving(id string, e *endpoint) bool {
	return e.active.flows() && n.receivers[id].Info != nil
}

func (n *NMOS) delay(id string, e *endpoint) {
	if e.kind != "receiver" {
		return
	}
	wait := 0
	if n.receiving(id, e) {
		wait = n.linkOffset(n.receivers[id])
	}
	for _, p := range e.active.Params {
		p["ext_link_offset_delay"] = wait
	}
}

// publish builds the IS-04 resources and gives those that changed a new version.
func (n *NMOS) publish() {
	seen := map[string]bool{}
	n.order = n.order[:0]
	add := func(kind string, body obj) {
		id := body["id"].(string)
		text, _ := json.Marshal(body)
		old := n.resources[id]
		e := n.ends[id]
		if old == nil || old.content != string(text) || e != nil && e.touched || n.renew[id] {
			old = &resource{kind: kind, id: id, content: string(text), version: n.stamp()}
			n.resources[id] = old
		}
		delete(n.renew, id)
		if e != nil {
			e.touched = false
		}
		body["version"] = old.version
		old.body = body
		seen[id] = true
		n.order = append(n.order, id)
	}
	c := n.cfg
	device := n.deviceID()
	mac := strings.ToLower(c.MAC)
	tags := func(more obj) obj {
		t := obj{"urn:x-nmos:tag:asset:manufacturer/v1.0": []string{"DHPKE"}, "urn:x-nmos:tag:asset:product/v1.0": []string{"Polytron Webstreamer"},
			"urn:x-nmos:tag:asset:instance-id/v1.0": []string{c.NodeID}}
		for k, v := range more {
			t[k] = v
		}
		return t
	}
	interfaces, bindings := []obj{{"chassis_id": mac, "port_id": mac, "name": c.PortName}}, []string{c.PortName}
	if c.IP2 != "" { // in the order of the paths
		interfaces = append(interfaces, obj{"chassis_id": mac, "port_id": strings.ToLower(c.MAC2), "name": c.PortName2})
		bindings = append(bindings, c.PortName2)
	}
	add("node", obj{"id": c.NodeID, "label": c.Label, "description": "Polytron Webstreamer", "tags": tags(nil),
		"href": n.base() + "/", "hostname": hostLabel(c.Label), "caps": obj{}, "services": []obj{},
		"api":        obj{"versions": []string{"v1.3"}, "endpoints": []obj{{"host": n.host(), "port": c.Port, "protocol": n.proto(), "authorization": n.asks()}}},
		"clocks":     []obj{nmosClock(n.clock)},
		"interfaces": interfaces})

	var ids [2][]string
	for id := range n.senders {
		ids[0] = append(ids[0], id)
	}
	for id := range n.receivers {
		ids[1] = append(ids[1], id)
	}
	for i := range ids {
		sort.Strings(ids[i])
		if ids[i] == nil {
			ids[i] = []string{}
		}
	}
	add("device", obj{"id": device, "label": c.Label, "description": "Polytron Webstreamer", "type": "urn:x-nmos:device:generic", "node_id": c.NodeID,
		"tags": tags(obj{"urn:x-nmos:tag:asset:function/v1.0": []string{"Gateway"}}), "senders": ids[0], "receivers": ids[1],
		"controls": []obj{{"type": "urn:x-nmos:control:sr-ctrl/v1.1", "href": n.base() + nmosConnect + "/", "authorization": n.asks()},
			{"type": "urn:x-nmos:control:stream-compat/v1.0", "href": n.base() + nmosCompat + "/", "authorization": n.asks()},
			{"type": "urn:x-nmos:control:cm-ctrl/v1.0", "href": n.base() + nmosMapping + "/", "authorization": n.asks()},
			{"type": "urn:x-nmos:control:ncp/v1.0", "href": "ws" + strings.TrimPrefix(n.base(), "http") + nmosControl, "authorization": n.asks()}}})

	group := func(label, role string) obj {
		return obj{"urn:x-nmos:tag:grouphint/v1.0": []string{strings.ReplaceAll(label, ":", " ") + ":" + role}}
	}
	for _, id := range ids[0] {
		s, i := n.senders[id], n.senders[id].Info
		label := s.Label + " " + s.Role
		source := obj{"id": nmosID(c.NodeID, "source/"+s.Key), "label": label, "description": "", "tags": obj{}, "caps": obj{},
			"device_id": device, "parents": []string{}, "clock_name": "clk0", "format": "urn:x-nmos:format:" + i.Kind}
		if i.Kind == "audio" {
			source["channels"] = audioChannels(i.Channels)
		} else {
			source["grain_rate"] = obj{"numerator": i.RateN, "denominator": i.RateD}
		}
		add("source", source)
	}
	for _, source := range n.programmes() {
		add("source", source)
	}
	for _, id := range ids[0] {
		s := n.senders[id]
		add("flow", n.flow(s))
	}
	for _, id := range ids[0] {
		s, e := n.senders[id], n.ends[id]
		body := obj{"id": id, "label": s.Label + " " + s.Role, "description": "", "tags": group(s.Label, s.Role), "device_id": device, "privacy": s.Info.Encrypted,
			"flow_id": nmosID(c.NodeID, "flow/"+s.Key), "transport": "urn:x-nmos:transport:rtp.mcast", "interface_bindings": bindings,
			"manifest_href": n.base() + nmosConnect + "/single/senders/" + id + "/transportfile",
			"caps":          n.versioned(id, n.senderCaps(s)), "subscription": obj{"receiver_id": nil, "active": e.active.Enable}} // the ID is for unicast only
		if s.Info.Kind == "video" {
			body["st2110_21_sender_type"] = "2110TPW"
			if s.Info.Codec == "h264" {
				body["packet_transmission_mode"] = "non_interleaved_nal_units" // H.265 has this without saying
			}
			if s.Info.BitrateKbit > 0 {
				body["bit_rate"] = s.Info.BitrateKbit
			}
		}
		add("sender", body)
	}
	for _, id := range ids[1] {
		r, e := n.receivers[id], n.ends[id]
		caps := n.versioned(id, receiverCaps(r))
		peer := e.active.Peer
		if !e.active.Enable {
			peer = nil
		}
		add("receiver", obj{"id": id, "label": r.Label + " " + r.Role, "description": "", "tags": group(r.Label, r.Role), "device_id": device,
			"format": "urn:x-nmos:format:" + r.Kind, "transport": "urn:x-nmos:transport:rtp.mcast", "interface_bindings": bindings,
			"caps": caps, "subscription": obj{"sender_id": peer, "active": e.active.Enable}})
	}
	for id := range n.resources {
		if !seen[id] {
			delete(n.resources, id)
			delete(n.caps, id)
		}
	}
}

// nmosClock is the clock of the streams, the same as "ts-refclk" in the SDP.
func nmosClock(p ptpState) obj {
	if p.GM == "" {
		return obj{"name": "clk0", "ref_type": "internal"}
	}
	return obj{"name": "clk0", "ref_type": "ptp", "traceable": p.Traceable, "version": "IEEE1588-2008", "gmid": strings.ToLower(p.GM), "locked": true}
}

func audioChannels(count int) []obj {
	if count == 2 {
		return []obj{{"label": "Left", "symbol": "L"}, {"label": "Right", "symbol": "R"}}
	}
	list := []obj{}
	for i := 1; i <= count; i++ {
		list = append(list, obj{"label": fmt.Sprintf("Channel %d", i), "symbol": fmt.Sprintf("U%02d", i)})
	}
	return list
}

func mediaType(i StreamInfo) string {
	switch i.Codec {
	case "jxs":
		return "video/jxsv"
	case "h264":
		return "video/H264"
	case "h265":
		return "video/H265"
	case "raw":
		return "video/raw"
	case "smpte291":
		return "video/smpte291"
	}
	return "audio/" + i.Codec
}

func components(i StreamInfo) []obj {
	c := func(name string, w, h int) obj {
		return obj{"name": name, "width": w, "height": h, "bit_depth": i.Depth}
	}
	w, h := i.Width, i.Height
	switch i.Sampling {
	case "RGB":
		return []obj{c("R", w, h), c("G", w, h), c("B", w, h)}
	case "YCbCr-4:2:0":
		return []obj{c("Y", w, h), c("Cb", w/2, h/2), c("Cr", w/2, h/2)}
	case "YCbCr-4:4:4":
		return []obj{c("Y", w, h), c("Cb", w, h), c("Cr", w, h)}
	}
	return []obj{c("Y", w, h), c("Cb", w/2, h), c("Cr", w/2, h)}
}

func (n *NMOS) flow(s NMOSSender) obj {
	i := s.Info
	f := obj{"id": nmosID(n.cfg.NodeID, "flow/"+s.Key), "label": s.Label + " " + s.Role, "description": "", "tags": obj{},
		"source_id": nmosID(n.cfg.NodeID, "source/"+s.Key), "device_id": n.deviceID(), "parents": []string{},
		"format": "urn:x-nmos:format:" + i.Kind, "media_type": mediaType(i)}
	if i.Kind == "audio" {
		f["sample_rate"] = obj{"numerator": i.Rate, "denominator": 1}
		if !i.aes3() {
			f["bit_depth"] = sampleDepth(i)
		}
		return f
	}
	f["grain_rate"] = obj{"numerator": i.RateN, "denominator": i.RateD}
	if i.Kind == "data" {
		return f
	}
	f["frame_width"], f["frame_height"] = i.Width, i.Height
	f["interlace_mode"], f["colorspace"], f["transfer_characteristic"] = "progressive", i.Colorimetry, i.TCS
	f["components"] = components(i)
	if i.Codec == "jxs" {
		f["profile"], f["level"], f["sublevel"], f["bit_rate"] = i.Profile, i.Level, i.Sublevel, codestreamKbit(i)
	} else if isCoded(i.Codec) { // BCP-006-02 and -03; parameter sets are in the stream, which is the default
		f["profile"], f["level"], f["bit_rate"] = i.Profile, i.Level, codestreamKbit(i)
	}
	return f
}

// codestreamKbit is the bit rate of the pictures alone, without the packets around them.
func codestreamKbit(i StreamInfo) int {
	if isCoded(i.Codec) {
		return (max(i.BitrateKbit-100, 0)*100 + 103) / 104 // see tr10WireKbit
	}
	perSecond := float64(i.RateN) / float64(max(i.RateD, 1))
	room, size := jxsPacket(i.Encrypted, i.FEC)
	return int(float64(i.BitrateKbit)*float64(room)/float64(size) - 60*8*perSecond/1000)
}

func sampleDepth(i StreamInfo) int {
	if i.Codec == "L16" {
		return 16
	}
	return 24
}

// ---- abilities (BCP-004-01, BCP-004-02) and constraints (IS-11) ----

const (
	capFormat    = "urn:x-nmos:cap:format:"
	capTransport = "urn:x-nmos:cap:transport:"
	capMeta      = "urn:x-nmos:cap:meta:"
)

func enum(v ...any) obj         { return obj{"enum": v} }
func rational(num, den int) obj { return obj{"numerator": num, "denominator": den} }

// receiverCaps says what the helper can receive: only encrypted streams, or none.
func receiverCaps(r NMOSReceiver) obj {
	caps := receiverFormats(r.Kind, r.JXS)
	for _, s := range caps["constraint_sets"].([]obj) {
		s[capTransport+"hkep"], s[capTransport+"privacy"] = enum(false), enum(r.Keys != nil)
	}
	return caps
}

func receiverFormats(kind string, jxs bool) obj {
	if kind == "data" {
		return obj{"media_types": []string{"video/smpte291"}, "constraint_sets": []obj{{capFormat + "media_type": enum("video/smpte291")}}}
	}
	if kind == "audio" {
		return obj{"media_types": []string{"audio/L24", "audio/L16", "audio/AM824"}, "constraint_sets": []obj{{
			capFormat + "media_type": enum("audio/L24", "audio/L16"), capFormat + "channel_count": obj{"minimum": 1, "maximum": 64},
			capFormat + "sample_rate": enum(rational(48000, 1)), capFormat + "sample_depth": enum(16, 24), capTransport + "packet_time": enum(1, 0.125)}, {
			capFormat + "media_type": enum("audio/AM824"), capFormat + "channel_count": enum(2, 4, 6),
			capFormat + "sample_rate": enum(rational(48000, 1)), capTransport + "packet_time": enum(1, 0.125)}}}
	}
	picture := func(media, sampling string, depth int) obj {
		return obj{capFormat + "media_type": enum(media), capFormat + "color_sampling": enum(sampling), capFormat + "component_depth": enum(depth),
			capFormat + "frame_width": obj{"minimum": 320, "maximum": 4096}, capFormat + "frame_height": obj{"minimum": 240, "maximum": 2160},
			capFormat + "grain_rate":     obj{"minimum": rational(24000, 1001), "maximum": rational(120, 1)},
			capFormat + "interlace_mode": enum("progressive", "interlaced_tff")}
	}
	var sets []obj
	var types []string
	if jxs {
		types = append(types, "video/jxsv")
		for _, s := range []obj{picture("video/jxsv", "YCbCr-4:2:2", 10), picture("video/jxsv", "RGB", 8)} {
			s[capFormat+"profile"] = enum("High444.12", "Main444.12", "Main422.10", "Light422.10")
			s[capFormat+"level"] = enum("1k-1", "2k-1", "4k-1", "4k-2", "4k-3")
			s[capFormat+"sublevel"] = enum("Sublev2bpp", "Sublev3bpp", "Sublev4bpp", "Sublev6bpp", "Sublev9bpp", "Sublev12bpp")
			s[capTransport+"packet_transmission_mode"] = enum("codestream", "slice_sequential")
			sets = append(sets, s)
		}
	}
	// FFmpeg reads these; profiles and levels include the lower ones.
	for _, x := range []struct {
		media, modes  string
		profiles, lvl []any
	}{
		{"video/H264", "single_nal_unit non_interleaved_nal_units", []any{"BaselineConstrained", "Main", "High", "HighProgressive", "HighConstrained"},
			[]any{"1", "1b", "1.1", "1.2", "1.3", "2", "2.1", "2.2", "3", "3.1", "3.2", "4", "4.1", "4.2", "5", "5.1", "5.2"}},
		{"video/H265", "single_nal_unit non_interleaved_nal_units", []any{"Main", "Main10"},
			[]any{"Main-1", "Main-2", "Main-2.1", "Main-3", "Main-3.1", "Main-4", "Main-4.1", "Main-5", "Main-5.1"}},
	} {
		types = append(types, x.media)
		s := picture(x.media, "YCbCr-4:2:0", 8)
		if x.media == "video/H265" {
			s[capFormat+"component_depth"] = enum(8, 10)
		}
		s[capFormat+"interlace_mode"] = enum("progressive")
		s[capFormat+"profile"], s[capFormat+"level"] = obj{"enum": x.profiles}, obj{"enum": x.lvl}
		first, second, _ := strings.Cut(x.modes, " ")
		s[capTransport+"packet_transmission_mode"] = enum(first, second)
		sets = append(sets, s)
	}
	return obj{"media_types": append(types, "video/raw"), "constraint_sets": append(sets, picture("video/raw", "YCbCr-4:2:2", 10), picture("video/raw", "RGB", 8))}
}

// versioned adds to the abilities of a sender when they changed last.
func (n *NMOS) versioned(id string, caps obj) obj {
	text, _ := json.Marshal(caps)
	if n.caps[id][0] != string(text) {
		n.caps[id] = [2]string{string(text), n.stamp()}
	}
	caps["version"] = n.caps[id][1]
	return caps
}

// senderCaps says which formats IS-11 can ask for.
func (n *NMOS) senderCaps(s NMOSSender) obj {
	i := s.Info
	if i.Kind == "data" {
		return obj{"constraint_sets": []obj{{capFormat + "media_type": enum(mediaType(i))}}}
	}
	if i.Kind == "audio" {
		set := obj{capFormat + "media_type": enum(mediaType(i)), capFormat + "channel_count": enum(i.Channels),
			capFormat + "sample_rate": enum(rational(i.Rate, 1)), capTransport + "packet_time": enum(float64(i.PtimeUS) / 1000)}
		if !i.aes3() {
			set[capFormat+"sample_depth"] = enum(sampleDepth(i))
		}
		return obj{"constraint_sets": []obj{set}}
	}
	sets := []obj{}
	at := map[string]int{}
	for _, f := range n.backend.Formats(s.ID) {
		key := fmt.Sprint(f.Codec, f.Width, "x", f.Height, f.Level, f.Sublevel)
		if k, ok := at[key]; ok {
			g := sets[k][capFormat+"grain_rate"].(obj)
			g["enum"] = append(g["enum"].([]any), rational(f.RateN, f.RateD))
			continue
		}
		at[key] = len(sets)
		m := mediaType(f)
		set := obj{capFormat + "media_type": enum(m), capFormat + "frame_width": enum(f.Width), capFormat + "frame_height": enum(f.Height),
			capFormat + "grain_rate": enum(rational(f.RateN, f.RateD)), capFormat + "interlace_mode": enum("progressive"),
			capFormat + "color_sampling": enum(f.Sampling), capFormat + "component_depth": enum(f.Depth), capFormat + "colorspace": enum(f.Colorimetry),
			capFormat + "transfer_characteristic": enum(f.TCS)}
		if f.Codec == "jxs" {
			set[capFormat+"profile"], set[capFormat+"level"], set[capFormat+"sublevel"] = enum(f.Profile), enum(f.Level), enum(f.Sublevel)
		} else if isCoded(f.Codec) {
			set[capFormat+"profile"], set[capFormat+"level"] = enum(f.Profile), enum(f.Level)
		}
		sets = append(sets, set)
	}
	return obj{"constraint_sets": sets}
}

// parameters gives the values a stream has for the constraints this server knows.
func parameters(i StreamInfo) map[string]any {
	p := map[string]any{capFormat + "media_type": mediaType(i), capTransport + "hkep": i.HDCP, capTransport + "privacy": i.Encrypted}
	if i.Kind == "data" {
		return p
	}
	if i.Kind == "audio" {
		p[capFormat+"channel_count"], p[capFormat+"sample_rate"] = float64(i.Channels), float64(i.Rate)
		p[capTransport+"packet_time"] = float64(i.PtimeUS) / 1000
		if !i.aes3() {
			p[capFormat+"sample_depth"] = float64(sampleDepth(i))
		}
		return p
	}
	set := func(name string, v any, known bool) {
		if known {
			p[name] = v
		}
	}
	set(capFormat+"grain_rate", float64(i.RateN)/float64(max(i.RateD, 1)), i.RateN > 0)
	set(capFormat+"frame_width", float64(i.Width), i.Width > 0)
	set(capFormat+"frame_height", float64(i.Height), i.Height > 0)
	set(capFormat+"component_depth", float64(i.Depth), i.Depth > 0)
	set(capFormat+"color_sampling", i.Sampling, i.Sampling != "")
	set(capFormat+"colorspace", i.Colorimetry, i.Colorimetry != "")
	set(capFormat+"transfer_characteristic", i.TCS, i.TCS != "")
	p[capFormat+"interlace_mode"] = map[bool]string{true: "interlaced_tff", false: "progressive"}[i.Interlaced]
	if i.Codec != "raw" {
		set(capFormat+"profile", i.Profile, i.Profile != "")
		set(capFormat+"level", i.Level, i.Level != "")
		set(capFormat+"sublevel", i.Sublevel, i.Sublevel != "")
		set(capFormat+"bit_rate", float64(codestreamKbit(i)), i.BitrateKbit > 0)
	}
	if i.Codec != "raw" {
		set(capTransport+"bit_rate", float64(i.BitrateKbit), i.BitrateKbit > 0)
	}
	return p
}

// constraintNames lists what a sender's constraints may be about.
func constraintNames(kind string) []string {
	list := []string{capMeta + "label", capMeta + "preference", capMeta + "enabled", capFormat + "media_type"}
	if kind == "data" {
		return list
	}
	if kind == "audio" {
		return append(list, capFormat+"channel_count", capFormat+"sample_rate", capFormat+"sample_depth", capTransport+"packet_time")
	}
	return append(list, capFormat+"grain_rate", capFormat+"frame_width", capFormat+"frame_height", capFormat+"interlace_mode", capFormat+"color_sampling",
		capFormat+"component_depth", capFormat+"colorspace", capFormat+"transfer_characteristic", capFormat+"profile", capFormat+"level", capFormat+"sublevel",
		capFormat+"bit_rate", capTransport+"bit_rate")
}

func number(v any) (float64, bool) {
	switch v := v.(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	case obj:
		num, ok := number(v["numerator"])
		den, has := number(v["denominator"])
		if !has {
			den = 1
		}
		if ok && den != 0 {
			return num / den, true
		}
	}
	return 0, false
}

// satisfies tells whether a value keeps a constraint. Fractions such as
// 30000/1001 are compared as numbers.
func satisfies(have any, c obj) bool {
	same := func(want any) bool {
		if a, ok := number(want); ok {
			b, ok := number(have)
			return ok && a-b < 1e-6 && b-a < 1e-6
		}
		return want == have
	}
	if list, ok := c["enum"].([]any); ok {
		found := false
		for _, v := range list {
			found = found || same(v)
		}
		if !found {
			return false
		}
	}
	x, ok := number(have)
	if low, has := number(c["minimum"]); has && (!ok || x < low-1e-6) {
		return false
	}
	if high, has := number(c["maximum"]); has && (!ok || x > high+1e-6) {
		return false
	}
	return true
}

// keeps tells whether a stream keeps at least one of the sets; no set at all
// allows everything. what names the first thing that did not fit.
func keeps(i StreamInfo, sets []obj) (ok bool, preference float64, what string) {
	if len(sets) == 0 {
		return true, 0, ""
	}
	p := parameters(i)
	for _, s := range sets {
		if s[capMeta+"enabled"] == false {
			continue
		}
		fits := true
		for name, c := range s {
			constraint, isObj := c.(obj)
			v, known := p[name]
			if strings.HasPrefix(name, capMeta) || !isObj || !known {
				continue // a parameter the stream does not have or does not tell
			}
			if !satisfies(v, constraint) {
				fits = false
				if what == "" {
					what = name[strings.LastIndex(name, ":")+1:]
				}
			}
		}
		if pref, _ := number(s[capMeta+"preference"]); fits && (!ok || pref > preference) {
			ok, preference = true, pref
		}
	}
	return ok, preference, what
}

func hostLabel(s string) string {
	s = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
			return r
		}
		return '-'
	}, s)
	if s = strings.Trim(s, "-"); s == "" || len(s) > 63 {
		return "server"
	}
	return s
}

// Run serves the interface and keeps the registration until ctx ends.
func (n *NMOS) Run(ctx context.Context) error {
	if n.secured() && n.certs == nil {
		return errors.New("NMOS over HTTPS has no certificates")
	}
	l, err := net.Listen("tcp", net.JoinHostPort(n.cfg.IP, strconv.Itoa(n.cfg.Port)))
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: n.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 60 * time.Second, IdleTimeout: 2 * time.Minute, ErrorLog: log.New(calmLog, "", 0)}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if n.auth != nil {
		go n.auth.run(ctx)
	}
	srv.BaseContext = func(net.Listener) context.Context { return ctx } // ends the WebSockets, which the server does not know
	done := make(chan struct{})
	go func() { n.discover(ctx); close(done) }()
	go func() {
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				n.watch(time.Now())
			}
		}
	}()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-n.changed:
				n.refresh()
			case <-time.After(30 * time.Second): // in case a change was not told
				n.refresh()
			}
		}
	}()
	go func() { <-ctx.Done(); <-done; srv.Close() }() // the registry may still ask while we leave
	if n.secured() {
		srv.TLSConfig, srv.TLSNextProto = n.serverTLS(), map[string]func(*http.Server, *tls.Conn, http.Handler){} // HTTP/1.1 only
		err = srv.ServeTLS(l, "", "")
	} else {
		err = srv.Serve(l)
	}
	cancel()
	<-done
	n.mu.Lock()
	for _, e := range n.ends {
		if e.timer != nil {
			e.timer.Stop()
		}
	}
	for _, p := range n.sound.plans {
		p.timer.Stop()
	}
	n.mu.Unlock()
	if n.secured() {
		n.web.CloseIdleConnections()
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
