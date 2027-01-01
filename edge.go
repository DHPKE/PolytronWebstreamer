package main

// Edge servers take viewers off the master. An edge asks to join, the master
// accepts it, and from then on the edge fetches every channel once from the
// master and hands it to its own viewers. The public player spreads viewers
// over the edges and moves to another server when one fails.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	discoveryPort = 8080 // UDP: masters announce themselves here
	discoveryApp  = "polytron-webstreamer"
	edgeTimeout   = 15 * time.Second // an edge without contact for this long is offline
	syncEvery     = 3 * time.Second
	maxPending    = 10
	maxJoins      = 30 // in pendingTime
	pendingTime   = 10 * time.Minute
)

// Edge is a server the master accepted. Key is its password for fetching channels.
type Edge struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Key  string `json:"key"`
	URL  string `json:"url"` // address viewers use
	// The edge's own address when URL was made from it: URL then follows the
	// edge to a new address, unless a person entered URL.
	AutoIP string `json:"autoIP,omitempty"`
	Manual bool   `json:"manual,omitempty"`
}

// MasterLink is what an edge knows about its master.
type MasterLink struct {
	URL        string `json:"url"` // https with the link certificate, or http when the master has no TLS
	Pin        string `json:"pin"` // fingerprint of the master's link certificate
	Key        string `json:"key"`
	Name       string `json:"name"`
	RTSPSPort  int    `json:"rtspsPort"`
	WebPort    string `json:"webPort"`         // the master's plain web port, for viewers
	PublicHost string `json:"publicHost"`      // this edge's address for viewers, for WebRTC
	Nonce      string `json:"nonce,omitempty"` // of the pairing, for the code
}

// pairCode is shown on both machines, and a person compares it. It covers the
// edge's key and the certificate the edge saw, so a machine in the middle has
// another code on each side. Nobody can look for a key that gives a wanted
// code: the edge promises its key first (keyPromise), then the master names
// its nonce, and only then the edge shows the key. That leaves one guess for
// each request, and addRequest limits those.
func pairCode(id, key, pin, nonce string) string {
	h := sha256.Sum256([]byte("code:" + id + ":" + key + ":" + pin + ":" + nonce))
	n := binary.BigEndian.Uint64(h[:8]) % 1_000_000
	return fmt.Sprintf("%03d %03d", n/1000, n%1000)
}

func keyPromise(id, key string) string {
	h := sha256.Sum256([]byte("promise:" + id + ":" + key))
	return hex.EncodeToString(h[:])
}

func hostName() string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "Server"
}

// Cluster holds what master and edge know about each other while running.
type Cluster struct {
	store   *Store
	engine  *Engine
	manager *Manager
	certs   *Certs
	port    string // web port of this server
	tlsPort string // HTTPS port of this server, empty without HTTPS
	client  http.Client

	linkMu     sync.Mutex
	linkPin    string
	linkClient *http.Client

	mu sync.Mutex
	// master side
	pending map[string]*joinRequest
	joins   []time.Time // of the last requests
	edges   map[string]*edgeInfo
	// edge side
	link    linkState
	lost    time.Time // since when the master cannot be reached
	servers []string  // other edges for failover, best first
	found   map[string]foundMaster
}

type joinRequest struct {
	ID, Name, IP, Port, Pin string
	Promise, Nonce          string // see pairCode
	Key                     string // empty until the edge shows it
	at                      time.Time
	rejected                bool
}

type edgeInfo struct {
	seen     time.Time
	ip       string
	ipSince  time.Time
	viewers  map[string]map[string]int
	total    int
	assigned int  // viewers sent there since its last report
	logins   bool // gets the channels with login
}

type linkState struct {
	State   string `json:"state"` // pending, connected, offline, rejected, removed
	Problem string `json:"problem"`
	Code    string `json:"code"`
}

type foundMaster struct {
	Name string `json:"name"`
	URL  string `json:"url"`
	IP   string `json:"ip"`
	seen time.Time
}

func newCluster(store *Store, engine *Engine, manager *Manager, certs *Certs, port, tlsPort string) *Cluster {
	c := &Cluster{store: store, engine: engine, manager: manager, certs: certs, port: port, tlsPort: tlsPort,
		client:  http.Client{Timeout: 8 * time.Second},
		pending: map[string]*joinRequest{}, edges: map[string]*edgeInfo{}, found: map[string]foundMaster{}}
	if engine != nil {
		engine.checksLogins = c.checksLogins
	}
	return c
}

func (c *Cluster) run(ctx context.Context) {
	go c.announce(ctx)
	if c.store.get().Role != "master" {
		go c.listen(ctx)
	}
	for {
		if cfg := c.store.get(); cfg.Role == "edge" && cfg.Master != nil {
			c.syncOnce(ctx, cfg)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(syncEvery):
		}
	}
}

// ---- finding the master ----

type beacon struct {
	App  string `json:"app"`
	Name string `json:"name"`
	Port string `json:"port"`
	TLS  string `json:"tls,omitempty"`
}

func validPort(p string) bool {
	n, err := strconv.Atoi(p)
	return err == nil && n >= 1 && n <= 65535
}

// announce lets edges on the local network find this master.
func (c *Cluster) announce(ctx context.Context) {
	var conn *net.UDPConn
	defer func() {
		if conn != nil {
			conn.Close()
		}
	}()
	for {
		if c.store.get().Role == "master" {
			if conn == nil {
				var err error
				if conn, err = net.ListenUDP("udp4", nil); err != nil {
					calmLog.print("announcing on the network", err.Error())
				}
			}
			msg, _ := json.Marshal(beacon{discoveryApp, hostName(), c.port, c.tlsPort})
			for _, ip := range broadcastAddrs() {
				if conn != nil {
					conn.WriteToUDP(msg, &net.UDPAddr{IP: ip, Port: discoveryPort})
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func broadcastAddrs() []net.IP {
	var list []net.IP
	all, _ := net.Interfaces()
	for _, i := range all {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 || i.Flags&net.FlagBroadcast == 0 {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.To4() == nil || len(n.Mask) != net.IPv4len {
				continue
			}
			b := make(net.IP, 4)
			for k := range b {
				b[k] = n.IP.To4()[k] | ^n.Mask[k]
			}
			list = append(list, b)
		}
	}
	return list
}

// listen hears the masters on the local network. It ends once this server
// is a master itself, and otherwise starts again after an error.
func (c *Cluster) listen(ctx context.Context) {
	for ctx.Err() == nil && c.store.get().Role != "master" {
		if err := c.listenOnce(ctx); err != nil && ctx.Err() == nil {
			calmLog.print("looking for masters", err.Error())
		}
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
}

const maxFound = 100 // masters in the list; anyone on the network can send announcements

func (c *Cluster) listenOnce(ctx context.Context) error {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: discoveryPort})
	if err != nil {
		return err
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	buf := make([]byte, 1500)
	for c.store.get().Role != "master" {
		conn.SetReadDeadline(time.Now().Add(time.Minute))
		n, from, err := conn.ReadFromUDP(buf)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			c.foundMasters() // forgets those that are gone
			continue
		}
		if err != nil {
			return err
		}
		var b beacon
		if json.Unmarshal(buf[:n], &b) != nil || b.App != discoveryApp {
			continue
		}
		if !validPort(b.Port) {
			continue
		}
		name, err := cleanName(b.Name)
		if err != nil {
			name = from.IP.String()
		}
		u := "http://" + net.JoinHostPort(from.IP.String(), b.Port)
		if validPort(b.TLS) {
			u = "https://" + net.JoinHostPort(from.IP.String(), b.TLS)
		}
		c.mu.Lock()
		full := len(c.found) >= maxFound
		c.mu.Unlock()
		if full {
			c.foundMasters()
		}
		c.mu.Lock()
		if _, known := c.found[u]; known || len(c.found) < maxFound {
			c.found[u] = foundMaster{Name: name, URL: u, IP: from.IP.String(), seen: time.Now()}
		}
		c.mu.Unlock()
	}
	return nil
}

func (c *Cluster) foundMasters() []foundMaster {
	c.mu.Lock()
	defer c.mu.Unlock()
	list := []foundMaster{}
	for u, f := range c.found {
		if time.Since(f.seen) > 10*time.Second {
			delete(c.found, u)
			continue
		}
		list = append(list, f)
	}
	sort.Slice(list, func(a, b int) bool { return list[a].Name+list[a].URL < list[b].Name+list[b].URL })
	return list
}

// masterURL accepts "10.0.0.5", "10.0.0.5:8080" and full addresses.
func masterURL(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" || hasControl(s) {
		return "", errors.New("enter the address of the master")
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", errors.New("this address is not valid")
	}
	if u.Port() == "" && u.Scheme == "http" {
		u.Host = net.JoinHostPort(u.Hostname(), "8080")
	}
	return u.Scheme + "://" + u.Host, nil
}

// viewerURL checks the address viewers use to reach an edge.
func viewerURL(s string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || hasControl(s) {
		return "", errors.New("enter an address such as http://192.168.1.20:8080")
	}
	return u.Scheme + "://" + u.Host, nil
}

// ---- master side ----

var edgeIDPattern = regexp.MustCompile(`^[0-9a-f]{8,32}$`)
var edgeKeyPattern = regexp.MustCompile(`^[0-9a-f]{32,128}$`)
var channelIDPattern = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)

func findEdge(cfg Config, id string) *Edge {
	for i := range cfg.Edges {
		if cfg.Edges[i].ID == id {
			return &cfg.Edges[i]
		}
	}
	return nil
}

func sameKey(a, b string) bool {
	return a != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// edgeMayRead decides whether an accepted edge may fetch a channel from the master.
func edgeMayRead(cfg Config, user, password, path string) bool {
	id, ok := strings.CutPrefix(user, "edge-")
	kind, ch, _ := strings.Cut(path, "/")
	if !ok || kind != "live" || cfg.Role != "master" {
		return false
	}
	e := findEdge(cfg, id)
	if e == nil || !sameKey(password, e.Key) {
		return false
	}
	for _, c := range cfg.Channels {
		if c.ID == ch {
			return c.Enabled
		}
	}
	return false
}

func (c *Cluster) addRequest(q joinRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, p := range c.pending {
		if time.Since(p.at) > pendingTime {
			delete(c.pending, id)
		}
	}
	c.joins = slices.DeleteFunc(c.joins, func(t time.Time) bool { return time.Since(t) > pendingTime })
	if len(c.joins) >= maxJoins {
		return errors.New("too many edges asked to connect, try again in ten minutes")
	}
	c.joins = append(c.joins, time.Now())
	if c.pending[q.ID] == nil && len(c.pending) >= maxPending {
		return errors.New("too many edges are waiting, accept or decline them on the master first")
	}
	q.at = time.Now()
	c.pending[q.ID] = &q
	return nil
}

func (c *Cluster) request(id string) *joinRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.pending[id]
	if p == nil || time.Since(p.at) > pendingTime {
		return nil
	}
	cp := *p
	return &cp
}

// reveal takes the key an edge promised. From then on people see its request.
func (c *Cluster) reveal(id, key string) *joinRequest {
	c.mu.Lock()
	if p := c.pending[id]; p != nil && sameKey(p.Promise, keyPromise(id, key)) {
		p.Key = key
	}
	c.mu.Unlock()
	if p := c.request(id); p != nil && sameKey(p.Key, key) {
		return p
	}
	return nil
}

// heard records a report from an edge.
func (c *Cluster) heard(id, ip string, viewers map[string]map[string]int, logins bool) {
	total := 0
	for _, m := range viewers {
		for _, n := range m {
			total += n
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	since := now
	if i := c.edges[id]; i != nil && i.ip == ip {
		since = i.ipSince
	}
	c.edges[id] = &edgeInfo{seen: now, ip: ip, ipSince: since, viewers: viewers, total: total, logins: logins}
}

// checksLogins tells whether an edge knows who may watch, and has asked for
// that lately. One that cannot reach the master would let in viewers who were
// removed meanwhile. A single lost report ends nothing.
func (c *Cluster) checksLogins(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	i := c.edges[id]
	return i != nil && i.logins && time.Since(i.seen) < 2*time.Minute
}

// newAddress is where viewers reach an edge that reports from ip since the
// given time, and the address this was made from.
func (e Edge) newAddress(ip string, since time.Duration) (string, string) {
	u, err := url.Parse(e.URL)
	if err != nil || e.Manual {
		return e.URL, e.AutoIP
	}
	switch host := u.Hostname(); {
	case host == ip:
		return e.URL, ip
	case e.AutoIP == "" || host != e.AutoIP || since < time.Minute:
		return e.URL, e.AutoIP // entered by a person, or not settled yet
	}
	host := ip
	if strings.Contains(ip, ":") {
		host = "[" + ip + "]"
	}
	if p := u.Port(); p != "" {
		host = net.JoinHostPort(ip, p)
	}
	return u.Scheme + "://" + host, ip
}

// ownAddresses are what master and edge tell each other over their encrypted
// link. Only an address the other side names itself is trusted when it has
// changed: a machine that merely passes the connection on is not on the list.
func ownAddresses() []string {
	list := []string{}
	for _, p := range networkPorts() {
		list = append(list, p.IP)
	}
	return list
}

// followEdge keeps the address for viewers when the edge got a new one, for
// example from its router. own are the addresses the edge says it has.
func (c *Cluster) followEdge(e Edge, ip string, own []string) {
	if !slices.Contains(own, ip) {
		return
	}
	c.mu.Lock()
	since := time.Duration(0)
	if i := c.edges[e.ID]; i != nil {
		since = time.Since(i.ipSince)
	}
	c.mu.Unlock()
	u, auto := e.newAddress(ip, since)
	if u == e.URL && auto == e.AutoIP {
		return
	}
	err := c.store.learned(func(cfg *Config) error {
		now := findEdge(*cfg, e.ID)
		if now == nil || now.URL != e.URL || now.Manual != e.Manual {
			return errors.New("changed meanwhile")
		}
		now.URL, now.AutoIP = u, auto
		return nil
	})
	if err != nil {
		calmLog.print("edge "+e.Name, err.Error())
	} else if u != e.URL {
		log.Printf("edge %q has a new address: %s", e.Name, u)
	}
}

func (c *Cluster) forget(id string) {
	c.mu.Lock()
	info := c.edges[id]
	delete(c.edges, id)
	delete(c.pending, id)
	c.mu.Unlock()
	if info != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c.engine.kickFrom(ctx, info.ip)
	}
}

func (i *edgeInfo) online() bool { return i != nil && time.Since(i.seen) < edgeTimeout }

// pick returns the viewer addresses of online edges, least busy first, and
// counts a new viewer for the first one so a crowd does not land on one edge.
// With login it leaves out edges that do not get such channels.
func (c *Cluster) pick(cfg Config, except string, login bool) []string {
	type cand struct {
		url  string
		load int
		id   string
	}
	var list []cand
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range cfg.Edges {
		if i := c.edges[e.ID]; e.ID != except && e.URL != "" && i.online() && (i.logins || !login) {
			list = append(list, cand{e.URL, i.total + i.assigned, e.ID})
		}
	}
	rand.Shuffle(len(list), func(a, b int) { list[a], list[b] = list[b], list[a] })
	sort.SliceStable(list, func(a, b int) bool { return list[a].load < list[b].load })
	urls := make([]string, len(list))
	for k, l := range list {
		urls[k] = l.url
	}
	if len(list) > 0 && except == "" {
		c.edges[list[0].id].assigned++
	}
	return urls
}

// edgeViewers adds the viewers of all online edges to the master's counts.
func (c *Cluster) edgeViewers(status map[string]Status) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, i := range c.edges {
		if !i.online() {
			continue
		}
		for id, m := range i.viewers {
			s, ok := status[id]
			if !ok {
				continue
			}
			if s.Viewers == nil {
				s.Viewers = map[string]int{}
			}
			for p, n := range m {
				if _, known := viewerLists[p]; known && n > 0 {
					s.Viewers[p] += n
				}
			}
			status[id] = s
		}
	}
}

// edgeAudience tells which channels are watched on the edges, and how many edges are online.
func (c *Cluster) edgeAudience() (watched map[string]bool, online int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	watched = map[string]bool{}
	for _, i := range c.edges {
		if !i.online() {
			continue
		}
		online++
		for id, m := range i.viewers {
			for _, n := range m {
				if n > 0 {
					watched[id] = true
				}
			}
		}
	}
	return watched, online
}

// tidy forgets old requests, masters that are gone and edges that were removed.
func (c *Cluster) tidy() {
	c.foundMasters()
	cfg := c.store.get()
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, p := range c.pending {
		if time.Since(p.at) > pendingTime {
			delete(c.pending, id)
		}
	}
	for id := range c.edges {
		if findEdge(cfg, id) == nil {
			delete(c.edges, id)
		}
	}
	if c.linkClient != nil && cfg.Master == nil {
		c.linkClient.CloseIdleConnections()
	}
}

type edgeView struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	URL     string `json:"url"`
	IP      string `json:"ip"`
	Online  bool   `json:"online"`
	Viewers int    `json:"viewers"`
	Logins  bool   `json:"logins"` // gets the channels with login
}

type requestView struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	IP   string `json:"ip"`
	Code string `json:"code"`
}

func (c *Cluster) masterView(cfg Config) ([]edgeView, []requestView) {
	c.mu.Lock()
	defer c.mu.Unlock()
	edges := []edgeView{}
	for _, e := range cfg.Edges {
		v := edgeView{ID: e.ID, Name: e.Name, URL: e.URL}
		if i := c.edges[e.ID]; i != nil {
			v.IP, v.Online, v.Logins = i.ip, i.online(), i.logins
			if v.Online {
				v.Viewers = i.total
			}
		}
		edges = append(edges, v)
	}
	requests := []requestView{}
	for _, p := range c.pending {
		if !p.rejected && time.Since(p.at) < pendingTime && isNewRequest(cfg, p) {
			requests = append(requests, requestView{p.ID, p.Name, p.IP, pairCode(p.ID, p.Key, p.Pin, p.Nonce)})
		}
	}
	sort.Slice(requests, func(a, b int) bool { return requests[a].Name+requests[a].ID < requests[b].Name+requests[b].ID })
	return edges, requests
}

// isNewRequest: an edge the master knows already asks again when it was
// disconnected while the master could not be reached.
func isNewRequest(cfg Config, p *joinRequest) bool {
	e := findEdge(cfg, p.ID)
	return p.Key != "" && (e == nil || !sameKey(e.Key, p.Key))
}

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func replyStatus(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// edgeJoin receives a request from an edge that wants to connect. Anyone can
// send one, so requests only wait for a person to accept them.
func (s *Server) edgeJoin(w http.ResponseWriter, r *http.Request) {
	var q struct{ ID, Name, Promise, Port string }
	if !read(w, r, &q) {
		return
	}
	if s.store.get().Role != "master" {
		fail(w, http.StatusConflict, errors.New("this server is not a master"))
		return
	}
	if q.Promise == "" {
		fail(w, http.StatusConflict, errors.New("this edge has an older version than the master, update it first"))
		return
	}
	if p, err := strconv.Atoi(q.Port); !edgeIDPattern.MatchString(q.ID) || !edgeKeyPattern.MatchString(q.Promise) || err != nil || p < 1 || p > 65535 {
		fail(w, http.StatusBadRequest, errors.New("the request could not be read"))
		return
	}
	name, err := cleanName(q.Name)
	if err != nil {
		name = "Edge " + remoteIP(r)
	}
	nonce := randomHex(16)
	if err := s.cluster.addRequest(joinRequest{ID: q.ID, Name: name, Promise: q.Promise, Nonce: nonce, IP: remoteIP(r), Port: q.Port, Pin: s.cluster.certs.pinFor(r)}); err != nil {
		fail(w, http.StatusTooManyRequests, err)
		return
	}
	log.Printf("edge %q at %s asks to connect", name, remoteIP(r))
	reply(w, map[string]string{"name": hostName(), "nonce": nonce})
}

// edgeHello tells an edge where to connect securely. It reveals nothing else.
func (s *Server) edgeHello(w http.ResponseWriter, _ *http.Request) {
	if s.store.get().Role != "master" {
		fail(w, http.StatusConflict, errors.New("this server is not a master"))
		return
	}
	reply(w, beacon{discoveryApp, hostName(), s.cluster.port, s.cluster.tlsPort})
}

func edgeAuth(r *http.Request) (string, string) {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	id, key, _ := strings.Cut(token, ":")
	return id, key
}

type channelInfo struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	Enabled bool    `json:"enabled"`
	Login   bool    `json:"login"`
	Outputs Outputs `json:"outputs"`
	Buffers Buffers `json:"buffers,omitzero"`
}

// edgeSync is called by every edge every few seconds. The edge reports its
// viewers and gets the channels back.
func (s *Server) edgeSync(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Viewers   map[string]map[string]int
		Addresses []string
		Logins    bool // it checks viewers; an older version would let everybody in
	}
	if !read(w, r, &q) {
		return
	}
	q.Logins = q.Logins && r.TLS != nil // keys are never sent in clear
	id, key := edgeAuth(r)
	cfg := s.store.get()
	if e := findEdge(cfg, id); cfg.Role == "master" && e != nil && sameKey(key, e.Key) {
		s.cluster.heard(id, remoteIP(r), q.Viewers, q.Logins)
		s.cluster.followEdge(*e, remoteIP(r), q.Addresses)
		channels := []channelInfo{}
		for _, c := range cfg.Channels {
			if q.Logins || !c.Login {
				channels = append(channels, channelInfo{c.ID, c.Name, c.Enabled, c.Login, c.Outputs, c.Buffers.viewers()})
			}
		}
		host := ""
		if u, err := url.Parse(e.URL); err == nil {
			host = u.Hostname()
		}
		var logins []Viewer
		if q.Logins {
			logins = viewersForEdge(cfg)
		}
		reply(w, map[string]any{"name": hostName(), "rtspsPort": portRTSPS, "webPort": s.cluster.port,
			"addresses": ownAddresses(), "publicHost": host, "channels": channels, "logins": logins, "servers": s.cluster.pick(cfg, id, false)})
		return
	}
	if p := s.cluster.reveal(id, key); p != nil {
		if p.rejected {
			fail(w, http.StatusForbidden, errors.New("the master declined this edge"))
			return
		}
		replyStatus(w, http.StatusAccepted, true)
		return
	}
	fail(w, http.StatusUnauthorized, errors.New("the master does not know this edge"))
}

// edgeLeave is sent by an edge that disconnects.
func (s *Server) edgeLeave(w http.ResponseWriter, r *http.Request) {
	id, key := edgeAuth(r)
	cfg := s.store.get()
	if e := findEdge(cfg, id); e != nil && sameKey(key, e.Key) {
		s.removeEdge(w, id)
		return
	}
	if p := s.cluster.reveal(id, key); p != nil {
		s.cluster.forget(id)
	}
	reply(w, true)
}

func (s *Server) acceptEdge(w http.ResponseWriter, r *http.Request) {
	p := s.cluster.request(r.PathValue("id"))
	if p == nil || p.rejected || p.Key == "" {
		fail(w, http.StatusNotFound, errors.New("this request has expired, connect the edge again"))
		return
	}
	err := s.store.update(func(c *Config) error {
		if e := findEdge(*c, p.ID); e != nil {
			e.Key = p.Key
			return nil
		}
		c.Edges = append(c.Edges, Edge{ID: p.ID, Name: p.Name, Key: p.Key,
			URL: "http://" + net.JoinHostPort(p.IP, p.Port), AutoIP: p.IP})
		return nil
	})
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	s.cluster.mu.Lock()
	delete(s.cluster.pending, p.ID)
	s.cluster.mu.Unlock()
	log.Printf("edge %q accepted", p.Name)
	reply(w, true)
}

func (s *Server) rejectEdge(w http.ResponseWriter, r *http.Request) {
	s.cluster.mu.Lock()
	defer s.cluster.mu.Unlock()
	if p := s.cluster.pending[r.PathValue("id")]; p != nil {
		p.rejected = true
	}
	reply(w, true)
}

func (s *Server) changeEdge(w http.ResponseWriter, r *http.Request) {
	var q struct{ Name, URL string }
	if !read(w, r, &q) {
		return
	}
	err := s.store.update(func(c *Config) error {
		e := findEdge(*c, r.PathValue("id"))
		if e == nil {
			return errors.New("this edge no longer exists")
		}
		name, err := cleanName(q.Name)
		if err != nil {
			return err
		}
		if q.URL != "" { // empty keeps the address, which may have changed while the dialog was open
			u, err := viewerURL(q.URL)
			if err != nil {
				return err
			}
			if u != e.URL {
				e.URL, e.AutoIP, e.Manual = u, "", true
			}
		}
		e.Name = name
		return nil
	})
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	reply(w, true)
}

func (s *Server) deleteEdge(w http.ResponseWriter, r *http.Request) {
	s.removeEdge(w, r.PathValue("id"))
}

func (s *Server) removeEdge(w http.ResponseWriter, id string) {
	err := s.store.update(func(c *Config) error {
		for i := range c.Edges {
			if c.Edges[i].ID == id {
				c.Edges = append(c.Edges[:i], c.Edges[i+1:]...)
				c.WatchKey = randomHex(16) // the edge knows the old one
				return nil
			}
		}
		return errors.New("this edge no longer exists")
	})
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	// Its password no longer works, and this ends what it is fetching.
	s.cluster.forget(id)
	reply(w, true)
}

// ---- edge side ----

func (c *Cluster) setLink(l linkState) {
	c.mu.Lock()
	c.link = l
	c.mu.Unlock()
}

// newLink is setLink after connecting to another master, or none.
func (c *Cluster) newLink(l linkState) {
	c.mu.Lock()
	c.link, c.lost = l, time.Time{}
	c.mu.Unlock()
}

func (c *Cluster) linkView() linkState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.link
}

// linkHTTP returns the client for talking to the master: over TLS it trusts
// only the certificate the edge saw when it connected.
func (c *Cluster) linkHTTP(pin string) *http.Client {
	c.linkMu.Lock()
	defer c.linkMu.Unlock()
	if c.linkClient == nil || c.linkPin != pin {
		if c.linkClient != nil {
			c.linkClient.CloseIdleConnections()
		}
		c.linkPin = pin
		c.linkClient = &http.Client{Timeout: 8 * time.Second,
			Transport: &http.Transport{TLSClientConfig: linkTLS(pin, nil), IdleConnTimeout: time.Minute}}
	}
	return c.linkClient
}

func (c *Cluster) post(ctx context.Context, cfg Config, path string, body any) (*http.Response, error) {
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, "POST", cfg.Master.URL+path, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.EdgeID+":"+cfg.Master.Key)
	if strings.HasPrefix(cfg.Master.URL, "https:") && cfg.Master.Pin == "" {
		return nil, errCertChanged // never send the key to a master that was not pinned
	}
	return c.linkHTTP(cfg.Master.Pin).Do(req)
}

func errorText(res *http.Response) string {
	var e struct{ Error string }
	json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&e)
	if e.Error != "" {
		return e.Error
	}
	return "the master answered " + res.Status
}

// fromMaster is what the master sends an accepted edge.
type fromMaster struct {
	Name       string
	RTSPSPort  int
	WebPort    string
	PublicHost string
	Addresses  []string // the master's own
	Channels   []channelInfo
	Logins     []Viewer
	Servers    []string
}

func (c *Cluster) syncOnce(ctx context.Context, cfg Config) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	code := pairCode(cfg.EdgeID, cfg.Master.Key, cfg.Master.Pin, cfg.Master.Nonce)
	res, err := c.post(ctx, cfg, "/api/edge/sync", map[string]any{"viewers": c.engine.countViewers(ctx), "addresses": ownAddresses(), "logins": true})
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return // shutting down
		}
		// Relays keep running: they reconnect by themselves when the master is back.
		state, problem := "offline", "the master cannot be reached"
		if was := c.linkView().State; was == "" || was == "pending" {
			state = "pending"
		}
		if errors.Is(err, errCertChanged) {
			problem = errCertChanged.Error()
		}
		c.setLink(linkState{State: state, Problem: problem, Code: code})
		c.mu.Lock()
		if c.lost.IsZero() {
			c.lost = time.Now()
		}
		lost := time.Since(c.lost)
		c.mu.Unlock()
		if lost > time.Minute {
			c.followMaster(cfg)
		}
		return
	}
	defer res.Body.Close()
	c.mu.Lock()
	c.lost = time.Time{}
	c.mu.Unlock()
	switch res.StatusCode {
	case http.StatusOK:
		var q fromMaster
		if json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&q) != nil {
			c.setLink(linkState{State: "offline", Problem: "the master's answer could not be read", Code: code})
			return
		}
		var servers []string
		for _, u := range q.Servers {
			if v, err := viewerURL(u); err == nil {
				servers = append(servers, v)
			}
		}
		c.mu.Lock()
		c.link = linkState{State: "connected", Code: code}
		c.servers = servers
		c.mu.Unlock()
		c.keep(&q)
	case http.StatusAccepted:
		c.setLink(linkState{State: "pending", Code: code})
	case http.StatusForbidden:
		c.setLink(linkState{State: "rejected", Problem: errorText(res), Code: code})
		c.keep(nil)
	case http.StatusUnauthorized:
		c.setLink(linkState{State: "removed", Problem: errorText(res), Code: code})
		c.keep(nil)
	default:
		c.setLink(linkState{State: "offline", Problem: errorText(res), Code: code})
	}
}

// followMaster looks for a master that got a new address, for example from
// its router, among those that announce themselves on the network. Anyone can
// do that, so two things are checked: the certificate this edge remembers,
// before anything is sent, and that the master itself names the new address.
// Without the second, a machine that passes the connection on to the real
// master would take its place and get this edge's key when FFmpeg fetches the
// channels, because FFmpeg does not check certificates.
func (c *Cluster) followMaster(cfg Config) {
	u, err := url.Parse(cfg.Master.URL)
	if err != nil || net.ParseIP(u.Hostname()) == nil || cfg.Master.Pin == "" {
		return // a name leads to the new address by itself
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	list := c.foundMasters()
	// Anyone can send announcements, so do not always begin with the same.
	rand.Shuffle(len(list), func(a, b int) { list[a], list[b] = list[b], list[a] })
	for _, f := range list {
		if !strings.HasPrefix(f.URL, "https:") || f.URL == cfg.Master.URL {
			continue
		}
		try, link := cfg, *cfg.Master
		link.URL = f.URL
		try.Master = &link
		res, err := c.post(ctx, try, "/api/edge/sync", map[string]any{"viewers": nil})
		if err != nil {
			continue
		}
		var q fromMaster
		err = json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&q)
		res.Body.Close()
		if at, _ := url.Parse(f.URL); err != nil || res.StatusCode != http.StatusOK || at == nil || !slices.Contains(q.Addresses, at.Hostname()) {
			calmLog.print("looking for the master", f.URL+" leads to the master but is not its address")
			continue
		}
		err = c.store.learned(func(now *Config) error {
			if now.Master == nil || now.Master.Key != cfg.Master.Key || now.Master.URL != cfg.Master.URL {
				return errors.New("no longer the same master")
			}
			now.Master.URL = f.URL
			return nil
		})
		if err == nil {
			log.Printf("the master has a new address: %s", f.URL)
			c.manager.apply()
		}
		return
	}
}

var hostPattern = regexp.MustCompile(`^[A-Za-z0-9.-]{1,253}$`)

// keep stores what the master sent and starts or stops relays when it changed.
// Without an answer it stops all relays.
func (c *Cluster) keep(q *fromMaster) {
	channels, viewers := []Channel{}, []Viewer(nil)
	cfg := c.store.get()
	if cfg.Master == nil {
		return
	}
	next := *cfg.Master
	if q != nil {
		viewers = goodViewers(q.Logins)
		for _, ch := range q.Channels {
			if _, err := cleanName(ch.Name); err != nil || !channelIDPattern.MatchString(ch.ID) {
				continue
			}
			buffers := ch.Buffers.viewers()
			if buffers.check() != nil {
				buffers = Buffers{}
			}
			channels = append(channels, Channel{ID: ch.ID, Name: ch.Name, Enabled: ch.Enabled, Login: ch.Login, Outputs: ch.Outputs, Buffers: buffers,
				Convert: "auto", Pushes: []Push{}})
		}
		if name, err := cleanName(q.Name); err == nil {
			next.Name = name
		}
		if q.RTSPSPort >= 1 && q.RTSPSPort <= 65535 {
			next.RTSPSPort = q.RTSPSPort
		}
		if validPort(q.WebPort) {
			next.WebPort = q.WebPort
		}
		if q.PublicHost == "" || hostPattern.MatchString(q.PublicHost) {
			next.PublicHost = q.PublicHost
		}
	}
	changed := false
	c.store.learned(func(cfg *Config) error {
		if cfg.Role != "edge" || cfg.Master == nil || cfg.Master.Key != next.Key {
			return errors.New("no longer the same master")
		}
		if reflect.DeepEqual(cfg.Channels, channels) && slices.Equal(cfg.Viewers, viewers) && *cfg.Master == next {
			return errors.New("unchanged")
		}
		cfg.Channels, cfg.Viewers, *cfg.Master = channels, viewers, next
		changed = true
		return nil
	})
	if changed {
		c.engine.setPublicHost(context.Background()) // when it fails, the caretaker tries again
		c.manager.apply()
	}
}

// edgeServers is the failover list a viewer of this edge gets.
func (c *Cluster) edgeServers(cfg Config) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	list := append([]string{""}, c.servers...)
	if m := cfg.Master; m != nil && m.WebPort != "" {
		if u, err := url.Parse(m.URL); err == nil {
			list = append(list, "http://"+net.JoinHostPort(u.Hostname(), m.WebPort))
		}
	}
	return list
}

// findLink turns what a person typed into the address of the master's secure
// port, asking the master for it over plain HTTP. The pairing code protects
// against a wrong answer.
func (c *Cluster) findLink(ctx context.Context, address string) (string, error) {
	u, err := masterURL(address)
	if err != nil || strings.HasPrefix(u, "https:") {
		return u, err
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", u+"/api/edge/hello", nil)
	res, err := c.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("no master answers at %s", u)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", errors.New(errorText(res))
	}
	var b beacon
	if json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&b) != nil || b.App != discoveryApp {
		return "", fmt.Errorf("the server at %s is not a master", u)
	}
	if !validPort(b.TLS) {
		return u, nil // the master runs without HTTPS
	}
	host, _ := url.Parse(u)
	return "https://" + net.JoinHostPort(host.Hostname(), b.TLS), nil
}

func (s *Server) connectMaster(w http.ResponseWriter, r *http.Request) {
	var q struct{ Address string }
	if !read(w, r, &q) {
		return
	}
	cfg := s.store.get()
	if cfg.Role != "edge" {
		fail(w, http.StatusConflict, errors.New("this server is not an edge"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	u, err := s.cluster.findLink(ctx, q.Address)
	if err != nil {
		fail(w, http.StatusBadGateway, err)
		return
	}
	id := cfg.EdgeID
	if id == "" {
		id = randomHex(8)
	}
	key := randomHex(24)
	b, _ := json.Marshal(map[string]string{"id": id, "name": hostName(), "promise": keyPromise(id, key), "port": s.cluster.port})
	req, _ := http.NewRequestWithContext(ctx, "POST", u+"/api/edge/join", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	// The first contact trusts the certificate it sees and remembers it.
	pin := ""
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: linkTLS("", &pin)}}
	res, err := client.Do(req)
	if err != nil {
		fail(w, http.StatusBadGateway, fmt.Errorf("no master answers at %s", u))
		return
	}
	defer res.Body.Close()
	client.CloseIdleConnections()
	if res.StatusCode != http.StatusOK {
		fail(w, http.StatusBadGateway, errors.New(errorText(res)))
		return
	}
	if strings.HasPrefix(u, "https:") && pin == "" {
		fail(w, http.StatusBadGateway, errors.New("the master's certificate could not be read"))
		return
	}
	var a struct{ Name, Nonce string }
	json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&a)
	if !edgeKeyPattern.MatchString(a.Nonce) {
		fail(w, http.StatusBadGateway, errors.New("the master has an older version than this edge, update it first"))
		return
	}
	name, err := cleanName(a.Name)
	if err != nil {
		name = u
	}
	err = s.store.update(func(c *Config) error {
		c.EdgeID, c.Channels = id, []Channel{}
		c.Master = &MasterLink{URL: u, Pin: pin, Key: key, Nonce: a.Nonce, Name: name, RTSPSPort: portRTSPS}
		return nil
	})
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	s.cluster.newLink(linkState{State: "pending", Code: pairCode(id, key, pin, a.Nonce)})
	s.manager.apply()
	reply(w, true)
}

func (s *Server) disconnectMaster(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.get()
	if cfg.Master != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		if res, err := s.cluster.post(ctx, cfg, "/api/edge/leave", map[string]any{}); err == nil {
			res.Body.Close()
		}
		cancel()
	}
	err := s.store.update(func(c *Config) error {
		c.Master, c.Channels = nil, []Channel{}
		return nil
	})
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	s.cluster.newLink(linkState{})
	s.manager.apply()
	reply(w, true)
}

// becomeMaster turns an edge that is not connected into a master.
func (s *Server) becomeMaster(w http.ResponseWriter, r *http.Request) {
	s.finish(w, s.store.update(func(c *Config) error {
		if c.Role != "edge" || c.Master != nil {
			return errors.New("disconnect from the master first")
		}
		c.Role, c.Channels, c.Viewers = "master", []Channel{}, nil
		return nil
	}))
}

// ---- relay on the edge ----

func (m *Manager) applyRelay(cfg Config, c Channel) {
	r := m.channels[c.ID]
	if r == nil {
		r = &running{pushes: map[string]*proc{}}
		m.channels[c.ID] = r
	}
	u, _ := url.Parse(cfg.Master.URL)
	// RTSPS keeps the edge's key and the picture off the network in clear.
	src := (&url.URL{Scheme: "rtsps", User: url.UserPassword("edge-"+cfg.EdgeID, cfg.Master.Key),
		Host: net.JoinHostPort(u.Hostname(), strconv.Itoa(cfg.Master.RTSPSPort)), Path: "/" + mainPath(c.ID)}).String()
	key := fmt.Sprint("relay|", src, "|", c.Outputs.WebRTC)
	if r.ingest != nil && r.ingest.key == key {
		return
	}
	if r.ingest != nil {
		r.ingest.stop()
	}
	if r.rtc != nil {
		r.rtc.stop()
		r.rtc = nil
	}
	for id, p := range r.pushes {
		p.stop()
		delete(r.pushes, id)
	}
	r.mu.Lock()
	r.info, r.problem, r.converted = nil, "", false
	r.mu.Unlock()
	r.ingest = startProc(m.ctx, m.relaySpec(key, src, c, r, cfg.Master.Key))
}

// relaySpec fetches a channel once from the master and offers it here with
// AAC sound for HLS, RTMP and SRT and with Opus sound for WebRTC.
func (m *Manager) relaySpec(key, src string, c Channel, r *running, secret string) procSpec {
	video := "h264" // until FFmpeg says that RTMP does not take the picture
	command := func(context.Context) (string, []string, error) {
		args := []string{"-v", "error", "-nostdin", "-progress", "pipe:1", "-fflags", "nobuffer",
			"-analyzeduration", "1000000", "-rtsp_transport", "tcp", "-timeout", "8000000", "-i", src,
			// Copying AAC from RTSP to RTSP stalls FFmpeg after a few seconds, so the sound is encoded again.
			"-map", "0", "-c:v", "copy", "-c:a", "aac", "-b:a", "160k"}
		args = append(args, m.engine.publish(mainPath(c.ID), video)...)
		if c.Outputs.WebRTC {
			args = append(args, "-map", "0", "-c:v", "copy", "-c:a", "libopus", "-b:a", "128k",
				"-f", "rtsp", "-rtsp_transport", "tcp", m.engine.internalURL(rtcPath(c.ID)))
		}
		return *ffmpegPath, args, nil
	}
	return procSpec{
		key:     key,
		label:   c.ID + " relay",
		command: command,
		onStdout: func(rd io.Reader) string {
			return watchProgress(rd, stallTime, func() {
				r.mu.Lock()
				r.live = true
				r.mu.Unlock()
			}, nil)
		},
		onExit: func(detail string) {
			if strings.Contains(detail, "not compatible with flv") {
				video = "mpeg2video" // for example, when the master passes it through
			}
			r.mu.Lock()
			r.live = false
			r.mu.Unlock()
		},
		redact: func(s string) string { return m.engine.redact(strings.ReplaceAll(s, secret, "***")) },
	}
}
