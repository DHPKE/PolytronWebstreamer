package main

// Open Media Transport (OMT) inputs and outputs. The helper tools/omt-bridge
// speaks the protocol and codes the pictures (VMX, with the open source
// libvmx); this program starts it like ndi-bridge, and finds and announces
// sources itself with DNS service discovery (mdns.go), or through OMT's
// discovery server (omt_discovery.go).

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

var omtBridgePath = flag.String("omt", "omt-bridge", "OMT helper program (tools/omt-bridge), for OMT inputs and outputs")

const (
	omtScheme  = "omt://" // an input from the source after it: "omt://STUDIO (Camera 1)" or "omt://10.1.1.5:6400"
	omtInput   = "@OMT_INPUT@"
	omtService = "_omt._tcp"
)

// Set once by detectOMT before anything runs, then only read.
var omtVersion, omtProblem string

// detectOMT asks the helper whether OMT can be used here.
func detectOMT(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := runHelper(ctx, *omtBridgePath, "OMT needs the omt-bridge helper, see the README", "check")
	if err != nil {
		omtProblem = err.Error()
		log.Printf("OMT: %s", omtProblem)
		return
	}
	omtVersion, _, _ = strings.Cut(strings.TrimSpace(out), "\n")
	log.Printf("OMT: %s", omtVersion)
}

func omtReady() error {
	if omtVersion != "" {
		return nil
	}
	if omtProblem == "" {
		return errors.New("OMT is not installed")
	}
	return errors.New(omtProblem)
}

// normalizeOMT checks the name or address of a source.
func normalizeOMT(s string) (string, error) {
	s = strings.TrimSpace(s)
	if len(s) <= 256 && strings.HasSuffix(s, ")") && strings.Index(s, " (") > 0 {
		return omtScheme + s, nil
	}
	host, port, err := net.SplitHostPort(strings.TrimSuffix(s, "/"))
	if n, e := strconv.Atoi(port); err != nil || e != nil || n < 1 || n > 65535 || strings.HasPrefix(host, "-") || !hostPattern.MatchString(host) {
		return "", errors.New("enter the name of the OMT source, for example STUDIO (Camera 1), or its address, for example 10.1.1.5:6400")
	}
	return omtScheme + net.JoinHostPort(host, port), nil
}

// omtProbe describes an OMT source like probe describes a stream.
func omtProbe(ctx context.Context, source string) ([]Program, error) {
	if err := omtReady(); err != nil {
		return nil, err
	}
	addr, err := omtNet.resolve(ctx, source)
	if err != nil {
		return nil, err
	}
	out, err := runHelper(ctx, *omtBridgePath, "", "probe", addr)
	if err != nil {
		omtNet.forget(source) // it may have moved to another port
		if strings.Contains(err.Error(), "no signal") {
			return nil, errors.New("no signal")
		}
		return nil, err
	}
	return omtProgram(out, source)
}

func omtProgram(out, source string) ([]Program, error) {
	var q struct {
		Width, Height, RateN, RateD, Colour int
		Interlaced, Deep, Audio             bool
	}
	if err := json.Unmarshal([]byte(out), &q); err != nil || q.RateD == 0 {
		return nil, errors.New("the OMT source could not be read")
	}
	p := Program{Name: ndiShortName(source), Video: "rawvideo", Width: q.Width, Height: q.Height,
		FPS: float64(q.RateN) / float64(q.RateD), Interlaced: q.Interlaced, PixFmt: "uyvy422",
		Colour: map[int]string{601: "bt470bg", 709: "bt709"}[q.Colour], videoIndex: 0, audioIndex: -1, ndi: true}
	if q.Deep {
		p.PixFmt = "p216le"
	}
	if q.Audio {
		p.Audio, p.audioIndex = "pcm_f32le", 1
	}
	return []Program{p}, nil
}

// omtName is how the channel appears in OMT receivers. DNS allows 63 bytes.
func omtName(c Channel) string { return omtFullName(hostName(), c.Name) }

func omtFullName(host, name string) string {
	host = strings.ToUpper(host)
	if len(host) > 30 {
		host = host[:30]
	}
	for len(host)+len(name)+3 > 63 {
		_, n := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-n]
	}
	return host + " (" + strings.TrimSpace(name) + ")"
}

// omtLoop refuses a channel that would receive its own OMT output.
func omtLoop(c Channel) error {
	if source, ok := strings.CutPrefix(c.URL, omtScheme); ok && c.Outputs.OMT && strings.EqualFold(source, omtNet.name(c)) {
		return errors.New(c.Name + " cannot receive its own OMT output")
	}
	return nil
}

// applyOMT starts or stops the OMT sender of a channel.
func (m *Manager) applyOMT(c Channel, r *running) {
	key := ""
	if c.Outputs.OMT && omtVersion != "" {
		key = "omt|" + omtName(c)
	}
	if r.omt != nil && r.omt.key != key {
		r.omt.stop()
		r.omt = nil
	}
	if r.omt == nil && key != "" {
		r.omt = startProc(m.ctx, m.rawSpec(key, c, r, rawSender{
			kind: "OMT", path: *omtBridgePath, args: []string{"send", "--on-demand"}, onDemand: true, steady: true,
			gpu: &r.omtGPU, receivers: &r.omtReceivers,
			port: func(n int) { omtNet.set(c.ID, omtName(c), n) },
		}))
	}
}

// ---- finding and announcing ----

type omtOffer struct {
	name string
	port int
}

type omtSource struct {
	addr string
	at   time.Time
}

type omtNetwork struct {
	mu     sync.Mutex
	ports  map[string]*omtPort  // by the port's address
	offers map[string]omtOffer  // by channel ID
	found  map[string]omtSource // by name, for a short time
	server *omtDiscovery        // instead of mDNS
}

type omtPort struct {
	dns  *mdns
	stop context.CancelFunc
}

var omtNet = &omtNetwork{ports: map[string]*omtPort{}, offers: map[string]omtOffer{}, found: map[string]omtSource{}}

var notHost = regexp.MustCompile(`[^a-z0-9-]+`)

// refresh listens on every network port and announces what is sent. The own
// host name keeps out of avahi's way, which answers for the machine's name.
func (o *omtNetwork) refresh() []*mdns {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := map[string]bool{}
	seen := map[string]bool{}
	ports := networkPorts()
	if o.server != nil {
		ports = nil // OMT uses either the server or mDNS
	}
	for _, p := range ports {
		if seen[p.Name] {
			continue
		}
		seen[p.Name], now[p.IP] = true, true
		if o.ports[p.IP] != nil {
			continue
		}
		d, err := openMDNS(p.IP, "omt-"+strings.Trim(notHost.ReplaceAllString(strings.ToLower(hostName()), "-"), "-")+".local")
		if err != nil {
			calmLog.Write([]byte("OMT: no mDNS on " + p.IP + ": " + err.Error() + "\n"))
			continue
		}
		ctx, stop := context.WithCancel(context.Background())
		go d.run(ctx)
		o.ports[p.IP] = &omtPort{d, stop}
		for _, f := range o.offers {
			d.offer(omtService+".local", mdnsOffer{name: f.name, port: f.port})
		}
	}
	var list []*mdns
	for ip, p := range o.ports {
		if !now[ip] {
			p.stop()
			delete(o.ports, ip)
			continue
		}
		list = append(list, p.dns)
	}
	return list
}

// run follows changes of the network ports while something is announced.
func (o *omtNetwork) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Second):
		}
		o.mu.Lock()
		used := len(o.offers) > 0 || len(o.ports) > 0
		o.mu.Unlock()
		if used {
			o.refresh()
		}
	}
}

// name is how the channel is announced: with a number when another one has the same name.
func (o *omtNetwork) name(c Channel) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if f, ok := o.offers[c.ID]; ok {
		return f.name
	}
	return omtName(c)
}

// set announces the source of a channel; port 0 takes it back.
func (o *omtNetwork) set(id, name string, port int) {
	list := o.refresh()
	o.mu.Lock()
	defer o.mu.Unlock()
	old, had := o.offers[id]
	delete(o.offers, id)
	if port > 0 {
		// Two channels may have the same name, two sources may not.
		taken := map[string]bool{}
		for _, f := range o.offers {
			taken[strings.ToLower(f.name)] = true
		}
		for i, base := 2, name; taken[strings.ToLower(name)]; i++ {
			host, own, _ := strings.Cut(strings.TrimSuffix(base, ")"), " (")
			mark := " " + strconv.Itoa(i)
			for len(host)+len(own)+len(mark)+3 > 63 {
				_, n := utf8.DecodeLastRuneInString(own)
				own = own[:len(own)-n]
			}
			name = host + " (" + own + mark + ")"
		}
		o.offers[id] = omtOffer{name, port}
	}
	if o.server != nil {
		select {
		case o.server.wake <- struct{}{}:
		default:
		}
	}
	for _, d := range list {
		if had && (port == 0 || old.name != name) {
			d.withdraw(omtService+".local", old.name)
		}
		if port > 0 {
			d.offer(omtService+".local", mdnsOffer{name: name, port: port})
		}
	}
}

// browse lists the sources that answer within the time.
func (o *omtNetwork) browse(ctx context.Context, wait time.Duration) []dnsService {
	nets := o.refresh()
	lists := make([][]dnsService, len(nets))
	var wg sync.WaitGroup
	for i, d := range nets {
		wg.Add(1)
		go func() { defer wg.Done(); lists[i] = d.browse(ctx, omtService, wait) }()
	}
	wg.Wait()
	o.mu.Lock()
	server := o.server
	o.mu.Unlock()
	if server != nil { // its answers come within moments of the connection
		select {
		case <-ctx.Done():
		case <-time.After(min(wait, 300*time.Millisecond)):
		}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if server != nil && server == o.server {
		var l []dnsService
		for _, s := range server.list {
			l = append(l, s)
		}
		lists = append(lists, l)
	}
	for n, f := range o.found {
		if time.Since(f.at) > 15*time.Second {
			delete(o.found, n)
		}
	}
	var res []dnsService
	seen := map[string]bool{}
	for _, l := range lists {
		for _, s := range l {
			if n := strings.ToLower(s.Name); !seen[n] {
				seen[n] = true
				o.found[n] = omtSource{s.addr(), time.Now()}
				res = append(res, s)
			}
		}
	}
	sort.Slice(res, func(i, j int) bool { return res[i].Name < res[j].Name })
	return res
}

// resolve finds the address of a source.
func (o *omtNetwork) resolve(ctx context.Context, source string) (string, error) {
	if !strings.HasSuffix(source, ")") {
		return source, nil
	}
	for i := 0; ; i++ {
		o.mu.Lock()
		f, ok := o.found[strings.ToLower(source)]
		o.mu.Unlock()
		if ok && time.Since(f.at) < 15*time.Second {
			return f.addr, nil
		}
		if i == 3 || ctx.Err() != nil {
			return "", errors.New("no signal: there is no OMT source with this name on the network")
		}
		o.browse(ctx, 700*time.Millisecond)
	}
}

func (o *omtNetwork) forget(source string) {
	o.mu.Lock()
	delete(o.found, strings.ToLower(source))
	o.mu.Unlock()
}

// machine gives the name of a machine that offers OMT sources.
func (o *omtNetwork) machine(ip string) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	for name, f := range o.found {
		if host, _, _ := net.SplitHostPort(f.addr); host == ip {
			name, _, _ = strings.Cut(name, " (")
			return strings.ToUpper(name)
		}
	}
	return ""
}

// omtSources lists the OMT sources on the network.
func omtSources(ctx context.Context) ([]string, error) {
	if err := omtReady(); err != nil {
		return nil, err
	}
	var list []string
	for _, s := range omtNet.browse(ctx, 2*time.Second) {
		list = append(list, s.Name)
	}
	return list, nil
}
