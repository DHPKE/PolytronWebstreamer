package main

// Connects NMOS with the channels: which streams there are, and what happens
// when a controller switches, moves or connects them. The settings of the
// channels hold everything, so it survives a restart.

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
)

// tr10SourcePort is the port the helper sends from (SOURCE_PORT in bridge.h).
const tr10SourcePort = 15004

// newUUID makes a random UUID (version 4).
func newUUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

type tr10Backend struct {
	m  *Manager
	id string // of the node
}

func (b tr10Backend) sender(c Channel, kind string) string {
	return nmosID(b.id, "sender/"+c.ID+"/"+kind)
}
func (b tr10Backend) receiver(c Channel, kind string) string {
	return nmosID(b.id, "receiver/"+c.ID+"/"+kind)
}

var tr10Roles = map[string]string{"video": "Video", "audio": "Audio"}

func (b tr10Backend) Senders() []NMOSSender {
	cfg := b.m.store.get()
	var list []NMOSSender
	for _, c := range cfg.Channels {
		if !c.Enabled || !c.TR10.any() {
			continue
		}
		v, a := b.m.tr10.describe(cfg, c)
		live := b.m.tr10.live(c.ID)
		two := tr10Second(cfg) != ""
		add := func(i *StreamInfo, kind string, off bool, paths [2]bool) {
			if !two {
				paths = [2]bool{}
			}
			if i != nil {
				if i.Encrypted && cfg.TR10.secret(i.Privacy.KeyID) == "" {
					return // it cannot be sent, and must not look like one that is not encrypted
				}
				list = append(list, NMOSSender{ID: b.sender(c, kind), Key: c.ID + "/" + kind, Label: c.Name, Role: tr10Roles[kind], Info: *i, Off: paths, On: !off, Input: live, Route: c.routeOut()})
			}
		}
		add(v, "video", c.TR10.VideoOff, c.TR10.VideoPathOff)
		add(a, "audio", c.TR10.AudioOff, c.TR10.AudioPathOff)
	}
	return list
}

func (b tr10Backend) Receivers() []NMOSReceiver {
	var list []NMOSReceiver
	cfg := b.m.store.get()
	two, sendsJXS := tr10Second(cfg) != "", b.m.jxsSender(cfg) != ""
	for _, c := range cfg.Channels {
		if !c.Enabled || c.URL != tr10Scheme {
			continue
		}
		for _, kind := range []string{"video", "audio"} {
			t := c.TR10In.Video
			if kind == "audio" {
				t = c.TR10In.Audio
			}
			r := NMOSReceiver{ID: b.receiver(c, kind), Key: c.ID + "/" + kind, Label: c.Name, Kind: kind, Role: tr10Roles[kind], JXS: tr10JXS && !sendsJXS,
				On: !t.Off && (t.SDP != "" || t.Group != "" || two && t.Group2 != ""), SDP: t.SDP, Sender: t.Sender, Route: c.routeIn()}
			if c.TR10In.Encrypted {
				r.Keys = cfg.TR10.keyIDs()
			}
			if two {
				r.Off = t.PathOff
			}
			if s, err := t.stream(kind); err == nil {
				if !two {
					s.Path2 = StreamPath{}
				}
				r.Info, r.Group, r.Port, r.Source, r.Path2 = &s, s.Group, s.Port, s.Source, s.Path2
			} else {
				if ip, port, err := splitGroup(t.Group, true); err == nil {
					r.Group, r.Port, r.Source = ip.String(), port, t.Source
				}
				if ip, port, err := splitGroup(t.Group2, true); err == nil && two {
					r.Path2 = StreamPath{Group: ip.String(), Port: port, Source: t.Source2}
				}
			}
			list = append(list, r)
		}
	}
	return list
}

// change edits the channel a sender or receiver belongs to. Activating a stream
// again without a change must apply it again too (IS-05, Behaviour): its
// program starts anew, so a receiver leaves the group and joins it again.
func (b tr10Backend) change(match func(c Channel) bool, input, on bool, fn func(c *Channel) error) error {
	found, again := false, ""
	err := b.m.store.update(func(cfg *Config) error {
		was := slices.Clone(cfg.Channels)
		for i := range cfg.Channels {
			if match(cfg.Channels[i]) {
				c := &cfg.Channels[i]
				out, in := c.TR10, c.TR10In
				if err := fn(c); err != nil {
					return err
				}
				found = true
				if on && reflect.DeepEqual(out, c.TR10) && reflect.DeepEqual(in, c.TR10In) {
					again = c.ID
				}
			}
		}
		return checkChange(cfg, was)
	})
	if err == nil && !found {
		err = errors.New("this stream does not exist any more")
	}
	if err == nil {
		go func() { // stopping programs can take a moment, controllers do not wait for it
			b.m.apply()
			b.m.tr10Again(again, input)
		}()
	}
	return err
}

func (b tr10Backend) SetSender(id string, places []NMOSPlace, on bool) error {
	video := false
	return b.change(func(c Channel) bool {
		video = b.sender(c, "video") == id
		return video || b.sender(c, "audio") == id
	}, false, on, func(c *Channel) error {
		o := &c.TR10
		groups, off, paths := []*string{&o.AudioGroup, &o.AudioGroup2}, &o.AudioOff, &o.AudioPathOff
		if video {
			groups, off, paths = []*string{&o.VideoGroup, &o.VideoGroup2}, &o.VideoOff, &o.VideoPathOff
		}
		*off = !on
		for i, p := range places {
			if p.Group != "" {
				*groups[i] = fmt.Sprintf("%s:%d", p.Group, p.Port)
			} else if host, _, ok := strings.Cut(*groups[i], ":"); ok {
				*groups[i] = fmt.Sprintf("%s:%d", host, p.Port) // "auto" keeps the group it has
			}
			if len(places) > 1 {
				paths[i] = on && p.Off
			}
		}
		return nil
	})
}

func (b tr10Backend) SetReceiver(id string, r TR10Receive) error {
	video := false
	return b.change(func(c Channel) bool {
		video = b.receiver(c, "video") == id
		return video || b.receiver(c, "audio") == id
	}, true, !r.Off, func(c *Channel) error {
		if video {
			c.TR10In.Video = r
		} else {
			c.TR10In.Audio = r
		}
		return nil
	})
}

// tr10Again restarts the program that sends or receives a channel's streams.
// One that has just started has the settings already: controllers activate
// picture and sound one after the other.
func (m *Manager) tr10Again(id string, input bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.channels[id]
	if r == nil {
		return
	}
	p := r.tr10
	if input {
		p = r.ingest
	}
	if p != nil && p.age() > 3*time.Second {
		p.restart("a controller activated it again")
	}
}

// find gives the channel whose picture a sender carries.
func (b tr10Backend) find(id string) (cfg Config, c Channel, ok bool) {
	cfg = b.m.store.get()
	for _, c := range cfg.Channels {
		if c.TR10.Video != "" && b.sender(c, "video") == id {
			return cfg, c, true
		}
	}
	return cfg, c, false
}

func (b tr10Backend) Adapted(id string) bool {
	_, c, ok := b.find(id)
	return ok && b.m.tr10.output(c) != c.TR10
}

func (b tr10Backend) Health(key string, sender bool, now time.Time) (h NMOSHealth) {
	id, kind, _ := strings.Cut(key, "/")
	place := inputPlace(id, kind)
	if sender {
		place = outputPlace(id, kind)
	}
	h.Flow, h.Essence, h.Total = b.m.tr10.health.look(place, now)
	return h
}

func (b tr10Backend) Adapt(id, kind, format string) error {
	_, c, ok := b.find(id)
	if !ok {
		return nil // sound has one format
	}
	b.m.tr10.mu.Lock()
	s := b.m.tr10.get(c.ID)
	s.kind, s.format, s.instead = kind, format, tr10Choice(c.TR10)
	b.m.tr10.mu.Unlock()
	go b.m.apply()
	return nil
}

// Formats lists what the picture of a channel can be sent as.
func (b tr10Backend) Formats(id string) []StreamInfo {
	cfg, c, ok := b.find(id)
	if !ok {
		return nil
	}
	now, _ := b.m.tr10.describe(cfg, c)
	if now == nil {
		return nil
	}
	speed := tr10Speed(cfg)
	_, receiver := jxsUse(cfg.Channels)
	list := []StreamInfo{*now}
	seen := map[string]bool{now.Codec + tr10Format{now.Width, now.Height, now.RateN, now.RateD}.String(): true}
	for _, kind := range []string{c.TR10.Video, "jxs", "raw", "h264", "h265"} {
		if kind == "jxs" && (!tr10JXS || receiver != "") || kind == "h265" && kind != c.TR10.Video && !tr10Coders[b.m.pickEncoder(cfg.Encoder)+"|h265"] {
			continue
		}
		for _, size := range [][2]int{{1920, 1080}, {1280, 720}, {3840, 2160}} {
			for _, r := range tr10Rates {
				f := tr10Format{size[0], size[1], r[0], r[1]}
				o := c.TR10
				if o.Video = kind; seen[kind+f.String()] || speed > 0 && tr10PortKbit(o, f)/1000 > speed*95/100 {
					continue
				}
				x := c
				x.TR10 = o
				facts := tr10Expect(o, f)
				facts.colorimetry, facts.tcs = now.Colorimetry, now.TCS
				v, _ := tr10Describe(cfg, x, f, facts)
				seen[kind+f.String()] = true
				list = append(list, *v)
			}
		}
	}
	return list
}

// ---- the service ----

// nmosService runs NMOS while TR-10 is on, and starts it again when a setting
// it depends on changes.
type nmosService struct {
	m     *Manager
	certs *Certs
	login *nmosLogin
	wake  chan struct{}
	// The device model lives longer than a node.
	control *control

	mu      sync.Mutex
	nmos    *NMOS
	problem string
}

func newNMOSService(m *Manager, certs *Certs, login *nmosLogin) *nmosService {
	s := &nmosService{m: m, certs: certs, login: login, wake: make(chan struct{}, 1),
		control: newControl(filepath.Join(filepath.Dir(m.store.path), "nmos-control.json"))}
	m.tr10Notify = func() {
		s.mu.Lock()
		n := s.nmos
		s.mu.Unlock()
		if n != nil {
			n.Changed()
		}
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	return s
}

// look makes the service take over certificates that changed.
func (s *nmosService) look() {
	if s != nil {
		s.m.tr10Notify()
	}
}

func (s *nmosService) current() (*NMOS, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nmos, s.problem
}

func (s *nmosService) config() (NMOSConfig, bool) {
	logins := 0 // first: with a newer one the settings may be older than the login
	if s.login != nil {
		logins = s.login.count()
	}
	cfg := s.m.store.get()
	if !cfg.TR10.Enabled || !tr10Ready || cfg.Role == "edge" {
		return NMOSConfig{}, false
	}
	if cfg.TR10.NodeID == "" {
		if err := s.m.store.update(func(c *Config) error {
			if c.TR10.NodeID == "" {
				c.TR10.NodeID = newUUID()
			}
			return nil
		}); err != nil {
			return NMOSConfig{}, false
		}
		cfg = s.m.store.get()
	}
	ip := tr10IP(cfg)
	name, mac, _ := portOf(ip)
	port := cfg.TR10.Port
	if port == 0 {
		port = nmosPort
	}
	second := tr10Second(cfg)
	port2, mac2 := "", ""
	if second != "" {
		// A port that is gone for a while changes nothing, see tr10_paths.go.
		if name, mac = portKnown(ip); name == "" {
			return NMOSConfig{}, false // never seen yet
		}
		port2, mac2 = portKnown(second)
		port2, mac2 = cmp.Or(port2, cfg.TR10.SecondPort, "second"), cmp.Or(mac2, "00-00-00-00-00-00")
	}
	trust, issuer, login := "", "", 0
	if cfg.TR10.Security != "" {
		trust = s.certs.nmosTrust().pin
	}
	if cfg.TR10.Security == "auth" {
		issuer, login = cfg.TR10.Issuer, logins
	}
	return NMOSConfig{NodeID: cfg.TR10.NodeID, Label: hostName(), IP: ip, Port: port, Registry: cfg.TR10.Registry, Browse: cfg.TR10.Browse,
		MAC: mac, PortName: name, IP2: second, MAC2: mac2, PortName2: port2,
		Security: cfg.TR10.Security, Host: cfg.TR10.Host, Trust: trust, Issuer: issuer, Login: login}, name != ""
}

// unfit says why a node cannot run with HTTPS. A running one ends then too, so
// that it does not stay in the registry while nobody can reach it.
func (s *nmosService) unfit(c NMOSConfig) error {
	if c.Security == "" {
		return nil
	}
	_, err := s.certs.nmosCertificate(c.Host)
	return err
}

func (s *nmosService) run(ctx context.Context) {
	kept := make(chan struct{})
	go func() { s.control.run(ctx); close(kept) }()
	defer func() { <-kept }()
	var before *NMOS
	for ctx.Err() == nil {
		want, on := s.config()
		if !on {
			s.pause(ctx, 10*time.Second)
			continue
		}
		if err := s.unfit(want); err != nil {
			s.mu.Lock()
			s.problem = err.Error()
			s.mu.Unlock()
			calmLog.print("NMOS", err.Error())
			s.pause(ctx, 10*time.Second)
			continue
		}
		run, stop := context.WithCancel(ctx)
		n := newNMOS(want, tr10Backend{s.m, want.NodeID}, s.control)
		if n.secured() {
			n.secure(s.certs, s.login)
			n.inherit(before)
		}
		before = n
		s.mu.Lock()
		s.nmos, s.problem = n, ""
		s.mu.Unlock()
		done := make(chan error, 1)
		go func() { done <- n.Run(run) }()
		log.Printf("NMOS: node on %s:%d", want.IP, want.Port)
		var err error
		for ended := false; !ended; {
			select {
			case err = <-done:
				ended = true
			case <-s.wake:
				if now, on := s.config(); !on || now != want || s.unfit(want) != nil {
					stop()
					err, ended = <-done, true
				}
			case <-time.After(10 * time.Second): // for example another address of the network port
				if now, on := s.config(); !on || now != want || s.unfit(want) != nil {
					stop()
					err, ended = <-done, true
				}
			}
		}
		stop()
		s.mu.Lock()
		s.nmos = nil
		if err != nil {
			s.problem = err.Error()
		}
		s.mu.Unlock()
		if err != nil {
			calmLog.Write([]byte("NMOS: " + err.Error() + "\n"))
			s.pause(ctx, 10*time.Second)
		}
	}
}

func (s *nmosService) pause(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	case <-s.wake:
	}
}

// ---- for the interface ----

// view says how NMOS is doing.
func (s *nmosService) view() map[string]string {
	if s == nil {
		return nil
	}
	n, problem := s.current()
	if n == nil {
		return map[string]string{"problem": problem}
	}
	v := map[string]string{"state": n.State(), "url": n.base() + "/x-nmos/"}
	if n.auth != nil {
		v["signIn"] = n.auth.state()
	}
	return v
}

// foundTR10 lists the senders other devices offer.
func (s *Server) foundTR10(w http.ResponseWriter, r *http.Request) {
	n, problem := s.nmos.current()
	if n == nil {
		if problem == "" {
			problem = "TR-10 is switched off in the settings"
		}
		fail(w, http.StatusConflict, errors.New(problem))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	list, err := n.FoundSenders(ctx)
	if err != nil && len(list) == 0 {
		fail(w, http.StatusBadGateway, err)
		return
	}
	s.nmos.mu.Lock()
	s.foundSenders = map[string]string{}
	for _, x := range list {
		s.foundSenders[x.ID] = x.Manifest
	}
	s.nmos.mu.Unlock()
	reply(w, list)
}

// foundTR10SDP fetches the description of one of them.
func (s *Server) foundTR10SDP(w http.ResponseWriter, r *http.Request) {
	n, _ := s.nmos.current()
	s.nmos.mu.Lock()
	url := s.foundSenders[r.PathValue("id")]
	s.nmos.mu.Unlock()
	if url == "" || n == nil {
		fail(w, http.StatusNotFound, errors.New("this sender is not in the list any more, search again"))
		return
	}
	sdp, err := n.manifest(r.Context(), url)
	if err != nil {
		fail(w, http.StatusBadGateway, err)
		return
	}
	reply(w, map[string]string{"sdp": sdp})
}
