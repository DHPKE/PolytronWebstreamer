package main

// How this server makes itself known (IS-04): it registers with the registry
// of the network, found over DNS or mDNS or named in the settings. Without a
// registry it announces itself over mDNS, and controllers ask it directly.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math/rand/v2"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	nmosHeartbeat = 5 * time.Second
	nmosLookAgain = 10 * time.Second // while there is no registry
)

type registration struct {
	ping chan struct{}
	once sync.Once

	mu    sync.Mutex
	state string // for the interface: the registry's address, or how it is without one
}

func (r *registration) wake() {
	r.once.Do(func() { r.ping = make(chan struct{}, 1) })
	select {
	case r.ping <- struct{}{}:
	default:
	}
}

func (r *registration) set(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state != s {
		calmLog.print("NMOS", s)
	}
	r.state = s
}

func (n *NMOS) State() string {
	n.reg.mu.Lock()
	defer n.reg.mu.Unlock()
	return n.reg.state
}

var nmosClient = http.Client{Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// call sends a request to a registry and returns the status, 0 without an answer.
func (c *client) call(ctx context.Context, method, url string, body any) int {
	code := c.once(ctx, method, url, body, false)
	if code == http.StatusUnauthorized && c.n.ticket != nil { // the token may have been withdrawn
		code = c.once(ctx, method, url, body, true)
	}
	c.refused = c.n.asks() && (code == http.StatusUnauthorized || code == http.StatusForbidden)
	return code
}

func (c *client) once(ctx context.Context, method, url string, body any, fresh bool) int {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return 0
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	c.failed = nil
	if c.n.ticket != nil {
		token, err := c.n.ticket.get(ctx, fresh)
		if err != nil {
			c.failed = noTicket{err}
			return 0
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := c.n.web.Do(req)
	if err != nil {
		c.failed = err
		return 0
	}
	io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
	res.Body.Close()
	return res.StatusCode
}

// noTicket: there was no access token to ask the registry with.
type noTicket struct{ error }

const nmosRegister = "_nmos-register._tcp"

// lookout knows the registries before they are needed: when one fails, the
// next must hear from this server before it forgets it.
type lookout struct {
	first chan struct{} // closed after the first question to the DNS server
	mdns  *mdnsWatch    // nil: not used
	began time.Time

	mu  sync.Mutex
	dns []dnsService
}

func (n *NMOS) lookOut(ctx context.Context) *lookout {
	l := &lookout{first: make(chan struct{}), began: time.Now()}
	if d := n.local(); d != nil && n.cfg.Browse != "dns" {
		l.mdns = d.watch(ctx, nmosRegister)
	}
	if n.cfg.Browse == "mdns" {
		close(l.first)
		return l
	}
	go func() {
		for i := 0; ctx.Err() == nil; i++ {
			list := browseDNS(ctx, nmosRegister)
			l.mu.Lock()
			l.dns = list
			l.mu.Unlock()
			if i == 0 {
				close(l.first)
			}
			pause := nmosLookAgain
			if len(list) > 0 {
				pause = 3 * nmosLookAgain
			}
			select {
			case <-ctx.Done():
			case <-time.After(pause):
			}
		}
	}()
	return l
}

func (l *lookout) list(ctx context.Context) []dnsService {
	select {
	case <-ctx.Done():
		return nil
	case <-l.first:
	}
	l.mu.Lock()
	list := l.dns
	l.mu.Unlock()
	if len(list) > 0 || l.mdns == nil {
		return list
	}
	// All registries need a moment to answer at the start.
	for end := time.Now().Add(2 * time.Second); ctx.Err() == nil; time.Sleep(100 * time.Millisecond) {
		if list = l.mdns.services(); len(list) > 0 && time.Since(l.began) > 1500*time.Millisecond || time.Now().After(end) {
			break
		}
	}
	return list
}

// find looks for an API of the network, best first: over DNS, and only when
// that finds nothing over mDNS (TR-10-8 section 7 d and e).
func (n *NMOS) find(ctx context.Context, service string) []string {
	if n.cfg.Registry != "" {
		return []string{n.cfg.Registry}
	}
	var list []dnsService
	if service == nmosRegister {
		list = n.look.list(ctx)
	} else {
		if n.cfg.Browse != "mdns" {
			list = browseDNS(ctx, service)
		}
		if d := n.local(); len(list) == 0 && n.cfg.Browse != "dns" && d != nil {
			list = d.browse(ctx, service, 2*time.Second)
		}
	}
	type api struct {
		addr string
		pri  int
	}
	var good []api
	for _, s := range list {
		pri, err := strconv.Atoi(s.TXT["pri"])
		// A registry wants a sign-in when this server uses one. Searching with a sign-in is not possible, but the refusal explains it.
		auth := s.TXT["api_auth"] == "true"
		wrong := auth != n.asks()
		if service != nmosRegister {
			wrong = auth && !n.secured()
		}
		if err != nil || !slices.Contains(strings.Split(s.TXT["api_ver"], ","), "v1.3") || s.TXT["api_proto"] != n.proto() || wrong {
			continue
		}
		good = append(good, api{n.at(s), pri})
	}
	rand.Shuffle(len(good), func(i, j int) { good[i], good[j] = good[j], good[i] })
	sort.SliceStable(good, func(i, j int) bool { return good[i].pri < good[j].pri })
	var res []string
	for _, a := range good {
		res = append(res, a.addr)
	}
	return res
}

// discover keeps this server known until ctx ends, then takes it back.
func (n *NMOS) discover(ctx context.Context) {
	n.reg.wake()
	dnsCtx, stopDNS := context.WithCancel(context.Background())
	defer stopDNS()
	if d, err := openMDNS(n.cfg.IP, n.dnsHost()); err != nil {
		log.Printf("NMOS: no mDNS on %s: %v", n.cfg.IP, err)
	} else {
		n.mu.Lock()
		n.dns = d
		n.mu.Unlock()
		go d.run(dnsCtx)
		defer time.Sleep(50 * time.Millisecond) // for the farewell
		defer d.withdraw(nmosNodeService, n.dnsName())
	}
	if n.cfg.Registry == "" {
		n.look = n.lookOut(dnsCtx)
	}
	pause := time.Second
	// The registries may share their data, so what the last one got is kept, and
	// the next one is asked first whether it knows this server.
	known, reachedOne := &registered{sent: map[string]string{}}, false
	failed, why := map[string]time.Time{}, ""
	for ctx.Err() == nil {
		maps.DeleteFunc(failed, func(_ string, t time.Time) bool { return time.Since(t) >= time.Minute })
		list := n.find(ctx, nmosRegister)
		if ctx.Err() != nil {
			return
		}
		if len(list) == 0 {
			n.reg.set("no registry found, controllers find this server directly")
			n.alone(ctx, nmosLookAgain)
			continue
		}
		// Those that failed in the last minute come last, whatever their priority.
		late := func(addr string) bool { return !failed[addr].IsZero() && time.Since(failed[addr]) < time.Minute }
		sort.SliceStable(list, func(i, j int) bool { return !late(list[i]) && late(list[j]) })
		reached := false
		why = ""
		for _, addr := range list {
			c := &client{n: n, base: n.proto() + "://" + addr + "/x-nmos/registration/v1.3", addr: addr, registered: known, moved: reachedOne}
			ok := c.stay(ctx)
			if ctx.Err() != nil {
				if ok {
					c.leave()
				}
				return
			}
			failed[addr] = time.Now()
			if addr == list[0] {
				why = n.explain(c)
			}
			if ok {
				reached, reachedOne = true, true
				break // look at the present list
			}
		}
		if reached {
			pause = time.Second
			continue // look again at once
		}
		n.reg.set(cmp.Or(why, "the registry at "+list[0]+" does not answer"))
		n.alone(ctx, pause)
		pause = min(pause*2, 30*time.Second)
	}
}

// dnsHost is the name the announcement leads to. Over HTTPS it is the one the
// certificate is for.
func (n *NMOS) dnsHost() string {
	if n.secured() {
		return n.cfg.Host
	}
	return n.dnsName() + ".local"
}

// quiet: with DNS only, a protected node is not announced to the whole network (BCP-003-01).
func (n *NMOS) quiet() bool { return n.secured() && n.cfg.Browse == "dns" }

// explain says why a registration did not work when the encryption or the
// sign-in is the reason.
func (n *NMOS) explain(c *client) string {
	var t noTicket
	if c.refused {
		return "the registry at " + c.addr + " refuses the sign-in of this server"
	}
	if errors.As(c.failed, &t) {
		return "not registered: " + t.Error()
	}
	if x := n.why(c.failed); x != "" {
		return "no connection with the registry at " + c.addr + ": " + x
	}
	return ""
}

func (n *NMOS) dnsName() string { return "polytron-" + n.cfg.NodeID[:8] }

// local is the mDNS of this server, nil when the network port has none.
func (n *NMOS) local() *mdns {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.dns
}

const nmosNodeService = "_nmos-node._tcp.local"

// alone announces this server over mDNS for a while.
func (n *NMOS) alone(ctx context.Context, d time.Duration) {
	end := time.NewTimer(d)
	defer end.Stop()
	var heard chan dnsMessage
	if n.dns != nil && n.cfg.Registry == "" && n.cfg.Browse != "dns" {
		c, stop := n.dns.listen()
		defer stop()
		heard = c
	}
	for {
		if n.dns != nil && !n.quiet() {
			n.announce()
		}
		select {
		case <-ctx.Done():
			return
		case <-end.C:
			return
		case <-n.reg.ping:
		case m := <-heard: // a registry that starts announces itself
			for _, r := range m.Records {
				if r.Type == dnsPTR && r.TTL > 0 && strings.EqualFold(r.Name, "_nmos-register._tcp.local") {
					return
				}
			}
		}
	}
}

// announce tells the network where the Node API is. The numbers change
// whenever the resources do, so that controllers ask again.
func (n *NMOS) announce() {
	n.mu.Lock()
	sums := map[string]uint32{}
	for _, id := range n.order {
		r := n.resources[id]
		for _, c := range []byte(r.id + r.version) {
			sums[r.kind] = sums[r.kind]*31 + uint32(c)
		}
	}
	n.mu.Unlock()
	txt := []string{"api_proto=" + n.proto(), "api_ver=v1.3", "api_auth=" + strconv.FormatBool(n.asks()), "pri=100"}
	for _, k := range [][2]string{{"ver_slf", "node"}, {"ver_src", "source"}, {"ver_flw", "flow"}, {"ver_dvc", "device"}, {"ver_snd", "sender"}, {"ver_rcv", "receiver"}} {
		x := sums[k[1]]
		txt = append(txt, fmt.Sprintf("%s=%d", k[0], byte(x^x>>8^x>>16^x>>24)))
	}
	o := mdnsOffer{name: n.dnsName(), port: n.cfg.Port, txt: txt}
	n.dns.mu.Lock()
	old, had := n.dns.offers[offerKey(nmosNodeService, o.name)]
	n.dns.mu.Unlock()
	if !had || strings.Join(old.txt, "|") != strings.Join(txt, "|") {
		n.dns.offer(nmosNodeService, o)
	}
}

// registered is what the registries got, also when it was only a part.
type registered struct {
	sent  map[string]string // versions by "kind/id"
	order []string          // parents first
}

// client is the registration with one registry.
type client struct {
	n          *NMOS
	addr, base string
	*registered
	moved   bool  // another registry of the same network had us
	failed  error // why the last request got no answer
	refused bool  // the registry does not accept our sign-in
}

func (c *client) post(ctx context.Context, r resource) int {
	return c.call(ctx, "POST", c.base+"/resource", obj{"type": r.kind, "data": r.body})
}

// remove takes a resource back. False: the registry did not take it.
func (c *client) remove(ctx context.Context, key string) bool {
	kind, id, _ := strings.Cut(key, "/")
	code := c.call(ctx, "DELETE", c.base+"/resource/"+kind+"s/"+id, nil)
	if code == 0 || code >= 500 || c.refused {
		return false
	}
	delete(c.sent, key)
	return true
}

func (c *client) health(ctx context.Context) int {
	return c.call(ctx, "POST", c.base+"/health/nodes/"+c.n.cfg.NodeID, nil)
}

func good(code int) bool { return code >= 200 && code < 300 }

// register sends everything, as a node the registry has not seen. What another
// registry got stays noted without its version, so that sync takes back there
// what went meanwhile. After a failure nothing counts as up to date.
func (c *client) register(ctx context.Context) (ok bool) {
	c.stale()
	defer func() {
		if !ok {
			c.stale()
		}
	}()
	list := c.n.snapshot()
	code := c.post(ctx, list[0])
	if code == http.StatusOK { // it still knows us from before, perhaps with old streams
		if !c.remove(ctx, "node/"+list[0].id) {
			return false
		}
		code = c.post(ctx, list[0])
	}
	if !good(code) {
		return false
	}
	c.note(list[0])
	return c.sync(ctx)
}

// stale keeps what was sent, but not that it is the present version.
func (c *client) stale() {
	for key := range c.sent {
		c.sent[key] = ""
	}
}

func (c *client) note(r resource) {
	key := r.kind + "/" + r.id
	if !slices.Contains(c.order, key) {
		c.order = append(c.order, key)
	}
	c.sent[key] = r.version
}

// sync sends what changed. It fails when the registry does.
func (c *client) sync(ctx context.Context) bool {
	list := c.n.snapshot()
	have := map[string]bool{}
	for _, r := range list {
		have[r.kind+"/"+r.id] = true
	}
	for i := len(c.order) - 1; i >= 0; i-- { // children first
		if key := c.order[i]; !have[key] {
			if _, ok := c.sent[key]; ok && !c.remove(ctx, key) {
				return false // or the registry would list it for ever
			}
			c.order = slices.Delete(c.order, i, i+1)
		}
	}
	for _, r := range list {
		if c.sent[r.kind+"/"+r.id] == r.version {
			continue
		}
		code := c.post(ctx, r)
		if code == 0 || code >= 500 || code == http.StatusNotFound || c.refused {
			return false // it was not taken, and must be sent again
		}
		if !good(code) {
			// It must not be sent again unchanged.
			calmLog.Write([]byte(fmt.Sprintf("NMOS: the registry refused a %s (%d)\n", r.kind, code)))
		}
		c.note(r)
	}
	return true
}

func (n *NMOS) snapshot() []resource {
	n.mu.Lock()
	defer n.mu.Unlock()
	var list []resource
	for _, id := range n.order {
		list = append(list, *n.resources[id])
	}
	return list
}

// stay registers and keeps the registration alive. It returns when the
// registry fails or ctx ends; false: it never worked.
func (c *client) stay(ctx context.Context) bool {
	fresh := true
	if c.moved { // ask first whether this registry knows us already
		switch code := c.health(ctx); {
		case good(code) && len(c.sent) > 0: // otherwise it may have old streams
			fresh = false
			if !c.sync(ctx) { // what changed meanwhile
				return false
			}
		case !good(code) && code != http.StatusNotFound:
			return false
		}
	}
	// From the start: a slow registration must not hold up the first heartbeat.
	beat := time.NewTicker(nmosHeartbeat)
	defer beat.Stop()
	if fresh && !c.register(ctx) {
		return false
	}
	if c.n.dns != nil {
		c.n.dns.withdraw(nmosNodeService, c.n.dnsName()) // with a registry nobody needs it
	}
	c.n.reg.set("registered at " + c.addr)
	for {
		select {
		case <-ctx.Done():
			return true
		case <-c.n.reg.ping:
			if !c.sync(ctx) {
				return true
			}
		case <-beat.C:
			switch code := c.health(ctx); {
			case good(code):
			case code == http.StatusNotFound: // forgotten, for example after its restart
				if !c.register(ctx) {
					return true
				}
			default:
				return true
			}
		}
	}
}

// leave takes everything back, children first.
func (c *client) leave() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, key := range slices.Backward(slices.Clone(c.order)) {
		if _, ok := c.sent[key]; ok && !c.remove(ctx, key) {
			return
		}
	}
}

// ---- senders of others, for a server without a controller ----

// FoundSender is a stream of another device, to choose in the interface.
type FoundSender struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Device   string `json:"device"`
	Kind     string `json:"kind"`   // video, audio or data
	Format   string `json:"format"` // such as "JPEG XS 1920x1080 50p"
	Active   bool   `json:"active"`
	Manifest string `json:"manifest"`
}

type nmosSenderDoc struct {
	ID, Label    string
	Flow         string `json:"flow_id"`
	Device       string `json:"device_id"`
	Manifest     string `json:"manifest_href"`
	Transport    string
	Subscription struct{ Active bool }
}

type nmosFlowDoc struct {
	ID, Format string
	Media      string                               `json:"media_type"`
	Width      int                                  `json:"frame_width"`
	Height     int                                  `json:"frame_height"`
	Interlace  string                               `json:"interlace_mode"`
	Grain      struct{ Numerator, Denominator int } `json:"grain_rate"`
}

var errUserLogin = errors.New("this needs the sign-in of a user, which this server cannot do; connect the stream with a controller, or paste the SDP of the sender")

func (n *NMOS) fetch(ctx context.Context, url string, v any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	res, err := n.web.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if n.secured() && (res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden) {
		return errUserLogin
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %s", req.URL.Host, res.Status)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(v)
}

// FoundSenders asks the registry for all senders of the network, and without
// one every node that announces itself.
func (n *NMOS) FoundSenders(ctx context.Context) ([]FoundSender, error) {
	list := []FoundSender{}
	var mu sync.Mutex // of list
	var err error
	add := func(base string) error {
		var senders []nmosSenderDoc
		var flows []nmosFlowDoc
		var devices []struct{ ID, Label string }
		if err := n.fetch(ctx, base+"/senders", &senders); err != nil {
			return err
		}
		n.fetch(ctx, base+"/flows", &flows)
		n.fetch(ctx, base+"/devices", &devices)
		names, by := map[string]string{}, map[string]nmosFlowDoc{}
		for _, d := range devices {
			names[d.ID] = d.Label
		}
		for _, f := range flows {
			by[f.ID] = f
		}
		mu.Lock()
		defer mu.Unlock()
		for _, s := range senders {
			if s.Device == n.deviceID() || s.Manifest == "" || !strings.HasPrefix(s.Transport, "urn:x-nmos:transport:rtp") || len(list) >= 2000 {
				continue
			}
			f := by[s.Flow]
			x := FoundSender{ID: s.ID, Label: s.Label, Device: names[s.Device], Manifest: s.Manifest, Active: s.Subscription.Active}
			x.Kind = strings.TrimPrefix(f.Format, "urn:x-nmos:format:")
			_, x.Format, _ = strings.Cut(f.Media, "/")
			if f.Width > 0 {
				scan := "p"
				if strings.HasPrefix(f.Interlace, "interlaced") {
					scan = "i"
				}
				x.Format = fmt.Sprintf("%s %dx%d%s", x.Format, f.Width, f.Height, scan)
				if f.Grain.Numerator > 0 {
					x.Format += " " + strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.2f", float64(f.Grain.Numerator)/float64(max(f.Grain.Denominator, 1))), "0"), ".")
				}
			}
			list = append(list, x)
		}
		return nil
	}
	apis := n.find(ctx, "_nmos-query._tcp")
	for _, a := range apis {
		if err = add(n.proto() + "://" + a + "/x-nmos/query/v1.3"); err == nil {
			break
		}
	}
	d := n.local()
	if len(apis) == 0 && d != nil {
		var wg sync.WaitGroup
		nodes := d.browse(ctx, "_nmos-node._tcp", 1500*time.Millisecond)
		for _, s := range nodes[:min(len(nodes), 50)] {
			if s.TXT["api_proto"] != n.proto() || s.addr() == n.cfg.IP+":"+strconv.Itoa(n.cfg.Port) {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				add(n.proto() + "://" + n.at(s) + nmosNode)
			}()
		}
		wg.Wait()
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Device != list[j].Device {
			return list[i].Device < list[j].Device
		}
		return list[i].Label < list[j].Label
	})
	return list, err
}

// manifest fetches the SDP of a sender found before.
func (n *NMOS) manifest(ctx context.Context, url string) (string, error) {
	if n.secured() && !strings.HasPrefix(url, "https://") {
		return "", errors.New("this sender gives its description only without encryption, paste its SDP instead")
	}
	if !n.secured() && !strings.HasPrefix(url, "http://") {
		return "", errors.New("this sender gives its description only encrypted, paste its SDP instead")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return "", err
	}
	res, err := n.web.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if n.secured() && (res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden) {
		return "", errUserLogin
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, maxSDP+1))
	if err != nil || res.StatusCode != http.StatusOK || len(b) > maxSDP {
		return "", errors.New("the sender gave no description of its stream")
	}
	return string(b), nil
}
