package main

// The HTTP interface of NMOS: IS-04 Node API v1.3, IS-05 Connection API v1.1
// and IS-11 Stream Compatibility API v1.0. Without the sign-in (nmos_auth.go),
// which is off by default, whoever reaches this port can switch and move the
// TR-10 streams, as with every NMOS device.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	pathpkg "path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// nmosError is an answer that is not a success.
type nmosError struct {
	code int
	text string
}

func (e nmosError) Error() string { return e.text }

func refuse(code int, format string, a ...any) error {
	return nmosError{code, fmt.Sprintf(format, a...)}
}

func nmosReply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func nmosFail(w http.ResponseWriter, err error) {
	e := nmosError{http.StatusInternalServerError, err.Error()}
	errors.As(err, &e)
	nmosReply(w, e.code, obj{"code": e.code, "error": e.text, "debug": nil})
}

func (n *NMOS) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "GET, PUT, POST, PATCH, HEAD, OPTIONS, DELETE")
		allow := r.Header.Get("Access-Control-Request-Headers")
		if len(allow) > 1000 || allow == "" {
			allow = "Content-Type, Accept"
			if n.asks() {
				allow = "Authorization, Content-Type, Accept"
			}
		}
		h.Set("Access-Control-Allow-Headers", allow)
		h.Set("Access-Control-Max-Age", "3600")
		h.Set("X-Content-Type-Options", "nosniff")
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		path := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		var rights *ncRights // only of the control protocol
		if n.asks() {
			// One reading of the path for the permission and for the answer.
			path = strings.Split(strings.Trim(pathpkg.Clean("/"+r.URL.Path), "/"), "/")
			var err error
			if rights, err = n.permit(r, path); err != nil {
				n.deny(w, err)
				return
			}
		}
		if isControl(path) {
			n.control.serve(w, r, rights)
			return
		}
		if path[0] == "" {
			if n.secured() && r.Method != http.MethodGet && r.Method != http.MethodHead {
				nmosFail(w, refuse(http.StatusMethodNotAllowed, "Method Not Allowed"))
				return
			}
			nmosReply(w, http.StatusOK, []string{"x-nmos/"})
			return
		}
		// The request is read before the resources are locked, and the answer
		// written afterwards: a slow or silent client holds up nobody else.
		body, err := io.ReadAll(r.Body)
		if err != nil {
			if big := (*http.MaxBytesError)(nil); n.secured() && errors.As(err, &big) {
				nmosFail(w, refuse(http.StatusRequestEntityTooLarge, "the request is too large"))
				return
			}
			nmosFail(w, refuse(http.StatusBadRequest, "the request could not be read"))
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		a := &heldAnswer{header: h, code: http.StatusOK}
		if err := n.route(a, r, path); err != nil {
			nmosFail(a, err)
		}
		w.WriteHeader(a.code)
		w.Write(a.body.Bytes())
	})
}

// heldAnswer keeps an answer until it can be sent.
type heldAnswer struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (a *heldAnswer) Header() http.Header         { return a.header }
func (a *heldAnswer) WriteHeader(code int)        { a.code = code }
func (a *heldAnswer) Write(b []byte) (int, error) { return a.body.Write(b) }

// isControl tells whether a path is that of the control protocol (IS-12).
func isControl(p []string) bool { return "/"+strings.Join(p, "/") == nmosControl }

var errNotFound = nmosError{http.StatusNotFound, "Not Found"}

func (n *NMOS) route(w http.ResponseWriter, r *http.Request, p []string) error {
	if p[0] != "x-nmos" {
		return errNotFound
	}
	list := func(items ...string) error { return n.get(w, r, items) }
	if len(p) == 1 {
		return list("node/", "connection/", "streamcompatibility/")
	}
	version := map[string]string{"node": "v1.3", "connection": "v1.1", "streamcompatibility": "v1.0"}[p[1]]
	switch {
	case version == "":
		return errNotFound
	case len(p) == 2:
		return list(version + "/")
	case p[2] != version:
		return errNotFound
	}
	rest := p[3:]
	switch p[1] {
	case "node":
		return n.nodeAPI(w, r, rest)
	case "connection":
		return n.connectionAPI(w, r, rest)
	}
	return n.compatAPI(w, r, rest)
}

// get answers a request that only reads.
func (n *NMOS) get(w http.ResponseWriter, r *http.Request, v any) error {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return refuse(http.StatusMethodNotAllowed, "Method Not Allowed")
	}
	nmosReply(w, http.StatusOK, v)
	return nil
}

// ---- IS-04 ----

func (n *NMOS) nodeAPI(w http.ResponseWriter, r *http.Request, p []string) error {
	if len(p) == 0 {
		return n.get(w, r, []string{"self/", "sources/", "flows/", "devices/", "senders/", "receivers/"})
	}
	kind := map[string]string{"self": "node", "sources": "source", "flows": "flow", "devices": "device", "senders": "sender", "receivers": "receiver"}[p[0]]
	if kind == "" || len(p) > 2 && !(kind == "receiver" && len(p) == 3 && p[2] == "target") || kind == "node" && len(p) > 1 {
		return errNotFound
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if kind == "node" {
		return n.get(w, r, n.resources[n.cfg.NodeID].body)
	}
	if len(p) == 1 {
		return n.get(w, r, n.bodies(kind))
	}
	res := n.resources[p[1]]
	if res == nil || res.kind != kind {
		return errNotFound
	}
	if len(p) == 3 { // the way before IS-05
		return refuse(http.StatusNotImplemented, "use the Connection API (IS-05)")
	}
	return n.get(w, r, res.body)
}

func (n *NMOS) bodies(kind string) []obj {
	list := []obj{}
	for _, id := range n.order {
		if x := n.resources[id]; x.kind == kind {
			list = append(list, x.body)
		}
	}
	return list
}

// ---- IS-05 ----

func (n *NMOS) ids(kind string) []string {
	list := []string{}
	for id, e := range n.ends {
		if e.kind == kind {
			list = append(list, id+"/")
		}
	}
	sort.Strings(list)
	return list
}

func (n *NMOS) connectionAPI(w http.ResponseWriter, r *http.Request, p []string) error {
	switch {
	case len(p) == 0:
		return n.get(w, r, []string{"bulk/", "single/"})
	case p[0] != "single" && p[0] != "bulk":
		return errNotFound
	case len(p) == 1:
		return n.get(w, r, []string{"senders/", "receivers/"})
	}
	kind := map[string]string{"senders": "sender", "receivers": "receiver"}[p[1]]
	if kind == "" {
		return errNotFound
	}
	if p[0] == "bulk" {
		if len(p) > 2 {
			return errNotFound
		}
		return n.bulk(w, r, kind)
	}
	n.mu.Lock()
	unlocked := false
	unlock := func() {
		if !unlocked {
			unlocked = true
			n.mu.Unlock()
		}
	}
	defer unlock()
	if len(p) == 2 {
		return n.get(w, r, n.ids(kind))
	}
	id := p[2]
	e := n.ends[id]
	if e == nil || e.kind != kind || len(p) > 4 {
		return errNotFound
	}
	if len(p) == 3 {
		l := []string{"constraints/", "staged/", "active/", "transporttype/"}
		if kind == "sender" {
			l = append(l, "transportfile/")
		}
		return n.get(w, r, l)
	}
	switch p[3] {
	case "constraints":
		return n.get(w, r, n.limits(id, e))
	case "active":
		return n.get(w, r, e.show(e.active, e.activeAct))
	case "transporttype":
		return n.get(w, r, "urn:x-nmos:transport:rtp") // without the kind of address
	case "transportfile":
		if kind != "sender" {
			return errNotFound
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			return refuse(http.StatusMethodNotAllowed, "Method Not Allowed")
		}
		w.Header().Set("Content-Type", "application/sdp")
		w.Header().Set("Cache-Control", "no-cache")
		io.WriteString(w, buildSDP(n.senders[id].Info))
		return nil
	case "staged":
		if r.Method != http.MethodPatch {
			return n.get(w, r, e.show(e.staged, e.stagedAct))
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return refuse(http.StatusBadRequest, "%v", err)
		}
		code, v, err := n.patch(id, e, body)
		unlock()
		n.refresh()
		if err != nil {
			return err
		}
		nmosReply(w, code, v)
		return nil
	}
	return errNotFound
}

func (n *NMOS) bulk(w http.ResponseWriter, r *http.Request, kind string) error {
	if r.Method != http.MethodPost {
		return refuse(http.StatusMethodNotAllowed, "Method Not Allowed")
	}
	var list []struct {
		ID     string          `json:"id"`
		Params json.RawMessage `json:"params"`
	}
	if err := strictJSON(r.Body, &list); err != nil {
		return refuse(http.StatusBadRequest, "%v", err)
	}
	res := []obj{}
	for _, q := range list {
		if !uuidPattern.MatchString(q.ID) || len(q.Params) == 0 {
			return refuse(http.StatusBadRequest, "every entry needs an id and params")
		}
	}
	for _, q := range list {
		n.mu.Lock()
		var err error = errNotFound
		code := 0
		if e := n.ends[q.ID]; e != nil && e.kind == kind {
			code, _, err = n.patch(q.ID, e, q.Params)
		}
		n.mu.Unlock()
		a := obj{"id": q.ID, "code": code}
		if err != nil {
			x := nmosError{http.StatusInternalServerError, err.Error()}
			errors.As(err, &x)
			a["code"], a["error"], a["debug"] = x.code, x.text, nil
		}
		res = append(res, a)
	}
	n.refresh()
	nmosReply(w, http.StatusOK, res)
	return nil
}

func strictJSON(rd io.Reader, v any) error {
	d := json.NewDecoder(rd)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("something follows the JSON")
	}
	return nil
}

func (e *endpoint) show(c connection, a activation) obj {
	res := obj{"master_enable": c.Enable, "activation": a, "transport_params": c.Params}
	if e.kind == "sender" {
		res["receiver_id"] = c.Peer
		return res
	}
	res["sender_id"] = c.Peer
	res["transport_file"] = obj{"data": c.SDP, "type": c.Type}
	return res
}

const multicastRegex = `^2(2[4-9]|3[0-9])\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}$`

// lastPort is the highest a stream can go to: the ports behind it are for the reports and the error correction.
func (n *NMOS) lastPort(id string) int {
	if n.senders[id].Info.FEC {
		return 65533
	}
	return 65534
}

// limits are the IS-05 constraints: what the parameters can be set to.
func (n *NMOS) limits(id string, e *endpoint) (list []obj) {
	for _, ip := range n.cfg.ips() {
		if e.kind == "sender" {
			l := obj{"source_ip": obj{"enum": []string{ip}}, "destination_ip": obj{"pattern": multicastRegex},
				"source_port": obj{"enum": []int{tr10SourcePort}}, "destination_port": obj{"minimum": 1024, "maximum": n.lastPort(id)}, "rtp_enabled": obj{}}
			if i := n.senders[id].Info; i.Encrypted {
				maps.Copy(l, pepLimits(i.Privacy, nil))
			}
			list = append(list, l)
			continue
		}
		l := obj{"source_ip": obj{}, "multicast_ip": obj{}, "interface_ip": obj{"enum": []string{ip}},
			"destination_port": obj{"minimum": 1024, "maximum": 65534}, "rtp_enabled": obj{}, "ext_link_offset_delay": obj{}}
		if n.receiving(id, e) {
			d := n.linkOffset(n.receivers[id])
			l["ext_link_offset_delay"] = obj{"minimum": d, "maximum": d}
		}
		if r := n.receivers[id]; r.Keys != nil {
			maps.Copy(l, pepLimits(Privacy{}, r.Keys))
		}
		list = append(list, l)
	}
	return list
}

// checkParam refuses values the transport parameters cannot have.
func (n *NMOS) checkParam(id string, e *endpoint, path int, name string, v any) error {
	bad := refuse(http.StatusBadRequest, "%s cannot be %v", name, v)
	auto := v == "auto"
	text, _ := v.(string)
	num, isNum := v.(float64)
	whole := isNum && num == math.Trunc(num)
	ip4 := net.ParseIP(text).To4()
	group := func() error {
		if _, _, err := splitGroup(text+":5004", true); err != nil {
			return refuse(http.StatusBadRequest, "%s: %v", name, err)
		}
		return nil
	}
	ok := false
	if strings.HasPrefix(name, pepParam) {
		if s := n.senders[id].Info; e.kind == "sender" {
			ok = s.Encrypted && checkPrivacy(name, v, s.Privacy, nil)
		} else {
			r := n.receivers[id]
			ok = r.Keys != nil && checkPrivacy(name, v, Privacy{}, r.Keys)
		}
	}
	switch e.kind + " " + name {
	case "sender source_ip", "receiver interface_ip":
		ok = auto || text == n.cfg.ips()[path]
	case "sender destination_ip":
		if auto {
			return nil
		}
		return group()
	case "sender source_port":
		ok = auto || num == tr10SourcePort
	case "sender destination_port", "receiver destination_port":
		ok = auto || whole && num >= 1024 && int(num) <= n.lastPort(id)
	case "sender rtp_enabled", "receiver rtp_enabled":
		_, ok = v.(bool)
	case "receiver source_ip":
		ok = v == nil || ip4 != nil && !ip4.IsMulticast() && !ip4.IsUnspecified()
	case "receiver multicast_ip":
		if v == nil || auto && path == 0 { // the schema has no "auto" here; kept for controllers that send it
			return nil
		}
		return group()
	case "receiver ext_link_offset_delay":
		if ok = auto || isNum && num >= 0; ok && isNum && n.receiving(id, e) {
			ok = int(num) == n.linkOffset(n.receivers[id])
		}
	}
	if !ok {
		return bad
	}
	return nil
}

// patch carries out a PATCH of the staged endpoint. n.mu is held.
func (n *NMOS) patch(id string, e *endpoint, body []byte) (int, obj, error) {
	bad := func(format string, a ...any) (int, obj, error) {
		return 0, nil, refuse(http.StatusBadRequest, format, a...)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(body, &keys); err != nil || keys == nil {
		return bad("this is not a JSON object")
	}
	peerName := map[string]string{"sender": "receiver_id", "receiver": "sender_id"}[e.kind]
	next := e.staged.clone()
	var act *struct {
		Mode      *string `json:"mode"`
		Requested *string `json:"requested_time"`
	}
	if raw, ok := keys["activation"]; ok {
		if strictJSON(bytes.NewReader(raw), &act) != nil || act == nil || !strings.Contains(string(raw), `"mode"`) {
			return bad("activation is not valid")
		}
	}
	if e.timer != nil {
		// A planned activation can only be called off.
		if act == nil || act.Mode != nil {
			return 0, nil, refuse(http.StatusLocked, "an activation is planned, call it off first (activation mode null)")
		}
	}
	for name, raw := range keys {
		switch name {
		case "activation", "transport_params", "transport_file":
			if name == "transport_file" && e.kind == "sender" {
				return bad("unknown key transport_file")
			}
		case peerName:
			next.Peer = nil
			if json.Unmarshal(raw, &next.Peer) != nil || next.Peer != nil && !uuidPattern.MatchString(*next.Peer) {
				return bad("%s must be an ID or null", name)
			}
		case "master_enable":
			var on *bool
			if json.Unmarshal(raw, &on) != nil || on == nil {
				return bad("master_enable must be true or false")
			}
			next.Enable = *on
		default:
			return bad("unknown key %.60s", name)
		}
	}
	if raw, ok := keys["transport_file"]; ok {
		var f *struct {
			Data *string `json:"data"`
			Type *string `json:"type"`
		}
		if strictJSON(bytes.NewReader(raw), &f) != nil || f == nil || (f.Data == nil) != (f.Type == nil) {
			return bad("transport_file needs data and type, both texts or both null")
		}
		next.SDP, next.Type = f.Data, f.Type
		if f.Data != nil {
			if t, _, _ := strings.Cut(*f.Type, ";"); !strings.EqualFold(strings.TrimSpace(t), "application/sdp") {
				return bad("only application/sdp can be used")
			}
			s, err := tr10Stream(*f.Data, n.receivers[id].Kind)
			if err == nil {
				err = n.receivers[id].refuses(s)
			}
			if err != nil {
				return bad("%v", err)
			}
			if ok, _, what := keeps(s, receiverSets(n.receivers[id])); !ok {
				return bad("this stream cannot be received because of its %s", what)
			}
			for i, p := range next.Params {
				from := s.onPath(i)
				if len(next.Params) > 1 { // a description with one path is for the first
					p["rtp_enabled"] = from.Group != ""
				}
				if from.Group == "" {
					p["multicast_ip"], p["source_ip"] = nil, nil
				} else {
					p["multicast_ip"], p["destination_port"], p["source_ip"] = from.Group, from.Port, nil
					if err := n.checkParam(id, e, i, "multicast_ip", from.Group); err != nil {
						return 0, nil, err
					}
				}
				if from.Source != "" {
					p["source_ip"] = from.Source
				}
				if s.Encrypted {
					maps.Copy(p, pepParams(s.Privacy))
				}
			}
		}
	}
	if raw, ok := keys["transport_params"]; ok {
		var legs []map[string]any
		if json.Unmarshal(raw, &legs) != nil || len(legs) != len(next.Params) {
			if len(next.Params) > 1 {
				return bad("transport_params must be a list with two entries, one for each network port; {} leaves a path as it is")
			}
			return bad("transport_params must be a list with one entry: this server has one network port for the streams")
		}
		for i, leg := range legs {
			for name, v := range leg {
				if err := n.checkParam(id, e, i, name, v); err != nil {
					return 0, nil, err
				}
				if f, ok := v.(float64); ok {
					v = int(f)
				}
				next.Params[i][name] = v
			}
		}
	}
	for name, v := range next.Params[0] { // both paths carry the same packets (TR-10-13 section 13)
		if last := next.Params[len(next.Params)-1]; (strings.HasPrefix(name, pepParam) || name == "ext_link_offset_delay") && last[name] != v {
			return bad("%s must be the same for both paths", name)
		}
	}

	plan := activation{}
	var wait time.Duration
	if act != nil && act.Mode != nil {
		plan.Mode, plan.Requested = act.Mode, act.Requested
		switch *act.Mode {
		case "activate_immediate":
			plan.Requested = nil
		case "activate_scheduled_absolute", "activate_scheduled_relative":
			t, err := parseTAI(act.Requested)
			if err != nil {
				return 0, nil, err
			}
			now := taiNow()
			at := time.Unix(0, 0).Add(t)
			if *act.Mode == "activate_scheduled_relative" {
				at = now.Add(t)
			}
			if wait = at.Sub(now); wait > 30*24*time.Hour {
				return bad("this time is too far away")
			}
			wait = max(wait, 0)
			plan.Time = ptr(taiText(at))
		default:
			return bad("unknown activation mode")
		}
	}
	e.stop()
	e.staged, e.stagedAct = next, plan
	switch {
	case plan.Mode == nil:
		return http.StatusOK, e.show(next, plan), nil
	case *plan.Mode == "activate_immediate":
		plan.Time = ptr(taiText(taiNow()))
		answer := e.show(next, plan) // before the activation, which may fill in "auto"
		if err := n.activate(id, e, plan); err != nil {
			return 0, nil, err
		}
		return http.StatusOK, answer, nil
	}
	var t *time.Timer
	t = time.AfterFunc(wait, func() {
		n.mu.Lock()
		if n.ends[id] != e || e.timer != t {
			n.mu.Unlock()
			return // called off meanwhile
		}
		e.timer = nil
		plan.Time = ptr(taiText(taiNow()))
		if err := n.activate(id, e, plan); err != nil {
			calmLog.Write([]byte("NMOS: a planned activation failed: " + err.Error() + "\n"))
		}
		n.mu.Unlock()
		n.refresh()
	})
	e.timer = t
	return http.StatusAccepted, e.show(next, plan), nil
}

func (e *endpoint) stop() {
	if e.timer != nil {
		e.timer.Stop()
		e.timer = nil
	}
}

func parseTAI(s *string) (time.Duration, error) {
	bad := refuse(http.StatusBadRequest, "requested_time must be a time such as 1439299836:10")
	if s == nil {
		return 0, bad
	}
	a, b, ok := strings.Cut(*s, ":")
	sec, err := strconv.ParseInt(a, 10, 64)
	ns, err2 := strconv.ParseInt(b, 10, 64)
	if !ok || err != nil || err2 != nil || sec < 0 || sec > 9_000_000_000 || ns < 0 || ns > 999_999_999 {
		return 0, bad
	}
	return time.Duration(sec)*time.Second + time.Duration(ns), nil
}

// activate makes the staged parameters the active ones. n.mu is held.
func (n *NMOS) activate(id string, e *endpoint, plan activation) error {
	e.stagedAct = activation{}
	c := e.staged.clone()
	on := c.flows()
	port := func(p obj) int {
		if port, ok := p["destination_port"].(int); ok {
			return port
		}
		return 5004 // "auto"
	}
	if e.kind == "sender" {
		if ok, _, what := keeps(n.senders[id].Info, e.constraints); !ok && on {
			return refuse(http.StatusLocked, "the stream does not keep the active constraints (%s)", what)
		}
		var to []NMOSPlace
		for _, p := range c.Params {
			group, _ := p["destination_ip"].(string)
			if group == "auto" {
				group = ""
			}
			to = append(to, NMOSPlace{Group: group, Port: port(p), Off: p["rtp_enabled"] != true})
		}
		if err := n.backend.SetSender(id, to, on); err != nil {
			return refuse(http.StatusInternalServerError, "%v", err)
		}
	} else {
		r := TR10Receive{Off: !on}
		if c.SDP != nil {
			r.SDP = *c.SDP
		}
		if c.Peer != nil {
			r.Sender = *c.Peer
		}
		for i, p := range c.Params {
			group, _ := p["multicast_ip"].(string)
			if group == "auto" {
				group = n.receivers[id].Group
			}
			place, source := "", ""
			if group != "" {
				place = net.JoinHostPort(group, strconv.Itoa(port(p)))
				source, _ = p["source_ip"].(string)
			}
			if i == 0 {
				r.Group, r.Source = place, source
			} else {
				r.Group2, r.Source2 = place, source
			}
			if len(c.Params) > 1 && on {
				r.PathOff[i] = p["rtp_enabled"] != true
			}
		}
		if n.receivers[id].Keys != nil {
			r.Privacy = paramsPrivacy(c.Params[0])
		}
		if s, err := r.stream(n.receivers[id].Kind); on && err == nil {
			if err := n.receivers[id].refuses(s); err != nil {
				return refuse(http.StatusBadRequest, "%v", err)
			}
		}
		if err := n.backend.SetReceiver(id, r); err != nil {
			return refuse(http.StatusInternalServerError, "%v", err)
		}
	}
	// Take over what became of it, "auto" is now a value.
	e.active, e.activeAct, e.touched = c, plan, true
	n.settle(id, e)
	e.again = true
	n.monitor()
	return nil
}

// settle fills in the parameters the backend chose, and notes its state so
// that the next refresh finds nothing new.
func (n *NMOS) settle(id string, e *endpoint) {
	enable, peer := e.active.Enable, e.active.Peer
	asked := e.active.Params
	e.seen = "" // also when the backend has what it had: "auto" must become a value
	if e.kind == "sender" {
		for _, s := range n.backend.Senders() {
			if s.ID == id {
				n.senders[id] = s
				n.followSender(s)
			}
		}
	} else {
		for _, r := range n.backend.Receivers() {
			if r.ID == id {
				n.receivers[id] = r
				n.followReceiver(r)
			}
		}
	}
	for i := range asked { // the backend does not keep everything, such as a port without a group
		for name, v := range asked[i] {
			if v != "auto" && !(e.kind == "sender" && strings.HasPrefix(name, pepParam)) { // a sender may have taken a new key
				e.active.Params[i][name] = v
			}
		}
	}
	takeAllPrivacy(e.staged.Params, e.active.Params)
	e.active.Enable, e.active.Peer = enable, peer
	n.delay(id, e)
}

// ---- IS-11 ----

func receiverSets(r NMOSReceiver) []obj {
	sets, _ := receiverCaps(r)["constraint_sets"].([]obj)
	return sets
}

func (n *NMOS) compatAPI(w http.ResponseWriter, r *http.Request, p []string) error {
	if len(p) == 0 {
		return n.get(w, r, []string{"inputs/", "outputs/", "senders/", "receivers/"})
	}
	kind := map[string]string{"senders": "sender", "receivers": "receiver"}[p[0]]
	if kind == "" { // this server has no HDMI or SDI ports
		if (p[0] == "inputs" || p[0] == "outputs") && len(p) == 1 {
			return n.get(w, r, []string{})
		}
		return errNotFound
	}
	n.mu.Lock()
	unlocked := false
	defer func() {
		if !unlocked {
			n.mu.Unlock()
		}
	}()
	if len(p) == 1 {
		return n.get(w, r, n.ids(kind))
	}
	id := p[1]
	e := n.ends[id]
	if e == nil || e.kind != kind {
		return errNotFound
	}
	switch what := strings.Join(p[2:], "/"); kind + " " + what {
	case "sender ":
		return n.get(w, r, []string{"constraints/", "inputs/", "status/"})
	case "receiver ":
		return n.get(w, r, []string{"outputs/", "status/"})
	case "sender inputs", "receiver outputs":
		return n.get(w, r, []string{})
	case "sender constraints":
		return n.get(w, r, []string{"active/", "supported/"})
	case "sender constraints/supported":
		return n.get(w, r, obj{"parameter_constraints": constraintNames(n.senders[id].Info.Kind)})
	case "sender status":
		return n.get(w, r, n.senderStatus(id, e))
	case "receiver status":
		return n.get(w, r, n.receiverStatus(id))
	case "sender constraints/active":
		var sets []obj
		switch r.Method {
		case http.MethodPut:
			var body struct {
				Sets *[]obj `json:"constraint_sets"`
			}
			if err := strictJSON(r.Body, &body); err != nil || body.Sets == nil {
				return refuse(http.StatusBadRequest, "constraint_sets must be a list of constraint sets")
			}
			sets = *body.Sets
			for _, s := range sets {
				if err := checkConstraints(s, constraintNames(n.senders[id].Info.Kind)); err != nil {
					return err
				}
			}
		case http.MethodDelete:
		default:
			return n.get(w, r, obj{"constraint_sets": some(e.constraints)})
		}
		if err := n.constrain(id, e, sets); err != nil {
			return err
		}
		n.mu.Unlock()
		unlocked = true
		n.refresh()
		nmosReply(w, http.StatusOK, obj{"constraint_sets": some(sets)})
		return nil
	}
	return errNotFound
}

func some(l []obj) []obj {
	if l == nil {
		return []obj{}
	}
	return l
}

// checkConstraints refuses a set this server does not understand.
func checkConstraints(s obj, known []string) error {
	bad := func(name string) error { return refuse(http.StatusBadRequest, "%.100s is not valid", name) }
	if len(s) == 0 {
		return bad("an empty constraint set")
	}
	for name, v := range s {
		found := false
		for _, k := range known {
			found = found || k == name
		}
		if !found {
			return refuse(http.StatusBadRequest, "%.100s is not supported", name)
		}
		switch name {
		case capMeta + "label":
			if _, ok := v.(string); !ok {
				return bad(name)
			}
			continue
		case capMeta + "enabled":
			if _, ok := v.(bool); !ok {
				return bad(name)
			}
			continue
		case capMeta + "preference":
			if x, ok := v.(float64); !ok || x != math.Trunc(x) || x < -100 || x > 100 {
				return bad(name)
			}
			continue
		}
		c, ok := v.(obj)
		if !ok {
			return bad(name)
		}
		text := false
		for _, t := range []string{"media_type", "interlace_mode", "color_sampling", "colorspace", "transfer_characteristic", "profile", "level", "sublevel"} {
			text = text || strings.HasSuffix(name, ":"+t)
		}
		fraction := strings.HasSuffix(name, ":grain_rate") || strings.HasSuffix(name, ":sample_rate")
		value := func(v any) bool {
			if text {
				_, ok := v.(string)
				return ok
			}
			_, ok := number(v)
			_, isObj := v.(obj)
			return ok && isObj == fraction
		}
		for k, v := range c {
			switch k {
			case "enum":
				list, ok := v.([]any)
				if !ok || len(list) == 0 {
					return bad(name)
				}
				for _, x := range list {
					if !value(x) {
						return bad(name)
					}
				}
			case "minimum", "maximum":
				if text || !value(v) {
					return bad(name)
				}
			default:
				return bad(name)
			}
		}
	}
	return nil
}

// constrain sets the active constraints of a sender and changes its format
// when the present one does not keep them. n.mu is held.
func (n *NMOS) constrain(id string, e *endpoint, sets []obj) error {
	formats := n.backend.Formats(id) // the present one first, then the one of the settings
	if len(formats) == 0 {
		formats = []StreamInfo{n.senders[id].Info}
	}
	best, preference := -1, 0.0
	for i, f := range formats {
		if ok, pref, _ := keeps(f, sets); ok && (best < 0 || pref > preference) {
			best, preference = i, pref
		}
	}
	if best < 0 {
		return refuse(http.StatusUnprocessableEntity, "this sender has no format that keeps these constraints")
	}
	kind, format := "", ""
	if len(sets) > 0 && best > 0 {
		f := formats[best]
		kind, format = f.Codec, tr10Format{f.Width, f.Height, f.RateN, max(f.RateD, 1)}.String()
	}
	if len(sets) == 0 || best > 0 {
		on := e.active.flows()
		if on && (best > 0 || n.backend.Adapted(id)) {
			return refuse(http.StatusLocked, "the sender is active, switch it off before its format changes")
		}
		if err := n.backend.Adapt(id, kind, format); err != nil {
			return refuse(http.StatusInternalServerError, "%v", err)
		}
	}
	e.constraints, e.touched = sets, true
	return nil
}

func (n *NMOS) senderStatus(id string, e *endpoint) obj {
	s := n.senders[id]
	ok, _, what := keeps(s.Info, e.constraints)
	switch {
	case !ok:
		return obj{"state": "active_constraints_violation", "debug": "the stream does not fit in its " + what}
	case !s.Input:
		return obj{"state": "no_essence", "debug": "the channel has no signal"}
	case len(e.constraints) == 0:
		return obj{"state": "unconstrained"}
	}
	return obj{"state": "constrained"}
}

func (n *NMOS) receiverStatus(id string) obj {
	r := n.receivers[id]
	if r.Info == nil {
		return obj{"state": "unknown", "debug": "there is no description (SDP) of the stream"}
	}
	if ok, _, what := keeps(*r.Info, receiverSets(r)); !ok {
		return obj{"state": "non_compliant_stream", "debug": "the stream does not fit in its " + what}
	}
	return obj{"state": "compliant_stream"}
}
