package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webFiles embed.FS

type Server struct {
	store     *Store
	manager   *Manager
	cluster   *Cluster
	certs     *Certs
	announcer *Announcer
	nmos      *nmosService

	foundSenders map[string]string // descriptions of the last NMOS search by ID, under nmos.mu

	mu                    sync.Mutex
	sessions              map[string]time.Time
	scanning              sync.Mutex
	ownerGate, viewerGate gate // two, so that guessing viewers do not lock the owner out
}

// gate checks one password at a time, which slows down guessing, and refuses
// when many wait already.
type gate struct {
	turn    sync.Mutex
	mu      sync.Mutex
	waiting []string // addresses
}

func (g *gate) check(ip string, right func() bool) (ok bool, err error) {
	g.mu.Lock()
	same := 0
	for _, w := range g.waiting {
		if w == ip {
			same++
		}
	}
	if same >= 3 || len(g.waiting) >= 60 { // one address alone cannot keep out the others
		g.mu.Unlock()
		return false, errors.New("too many attempts, try again in a minute")
	}
	g.waiting = append(g.waiting, ip)
	g.mu.Unlock()
	g.turn.Lock()
	if ok = right(); !ok {
		time.Sleep(500 * time.Millisecond)
	}
	g.turn.Unlock()
	g.mu.Lock()
	i := slices.Index(g.waiting, ip)
	g.waiting = slices.Delete(g.waiting, i, i+1)
	g.mu.Unlock()
	return ok, nil
}

func (s *Server) checkPassword(r *http.Request, password string) (bool, error) {
	return s.ownerGate.check(remoteIP(r), func() bool { return s.store.get().checkPassword(password) })
}

// tidy signs out expired sessions and removes uploaded pictures nobody saved.
func (s *Server) tidy(now time.Time) {
	s.mu.Lock()
	for k, t := range s.sessions {
		if now.After(t) {
			delete(s.sessions, k)
		}
	}
	s.mu.Unlock()
	site := s.store.get().Site
	s.removeImages(site, func(e os.DirEntry) bool {
		info, err := e.Info()
		return err == nil && now.Sub(info.ModTime()) > 24*time.Hour
	})
}

const sessionTime = 7 * 24 * time.Hour

func (s *Server) handler() http.Handler {
	mux := http.NewServeMux()
	web, _ := fs.Sub(webFiles, "web")
	mux.Handle("/", http.FileServerFS(web))
	// The website is at the main address once it is published; the administration is at /admin/.
	mux.HandleFunc("GET /{$}", s.siteHome(web))
	mux.HandleFunc("GET /admin/{$}", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, web, "index.html")
	})
	mux.HandleFunc("GET /site/{$}", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, web, "site.html") // the editor's preview; shows nothing unless published or signed in
	})
	mux.HandleFunc("GET /api/site", s.siteInfo)
	mux.HandleFunc("GET /api/site/preview/{id}", s.sitePreview)
	mux.HandleFunc("GET /site/img/{name}", s.siteImage)
	mux.HandleFunc("GET /watch/{id}", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, web, "watch.html")
	})
	mux.HandleFunc("GET /api/watch/{id}", s.watchInfo)
	mux.HandleFunc("POST /api/viewer/login", s.viewerSignIn)
	mux.HandleFunc("POST /api/viewer/logout", s.viewerSignOut)
	mux.HandleFunc("GET /api/session", s.sessionInfo)
	mux.HandleFunc("POST /api/setup", s.setup)
	mux.HandleFunc("POST /api/login", s.signIn)
	mux.HandleFunc("POST /api/logout", s.signOut)
	// Edges call these on the master. Join only asks; a person has to accept.
	mux.HandleFunc("GET /api/edge/hello", s.edgeHello)
	mux.HandleFunc("POST /api/edge/join", s.edgeJoin)
	mux.HandleFunc("POST /api/edge/sync", s.edgeSync)
	mux.HandleFunc("POST /api/edge/leave", s.edgeLeave)

	admin := func(pattern string, h http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if !s.signedIn(r) {
				fail(w, http.StatusUnauthorized, errors.New("sign in first"))
				return
			}
			h(w, r)
		})
	}
	only := func(role, pattern string, h http.HandlerFunc) {
		admin(pattern, func(w http.ResponseWriter, r *http.Request) {
			if s.store.get().Role != role {
				fail(w, http.StatusConflict, errors.New("only a "+role+" can do this"))
				return
			}
			h(w, r)
		})
	}
	admin("GET /api/state", s.state)
	admin("PUT /api/password", s.changePassword)
	admin("GET /api/channels/{id}/preview.jpg", s.preview)
	admin("PUT /api/certificate", s.uploadCertificate)
	admin("DELETE /api/certificate", s.removeCertificate)
	only("master", "PUT /api/nmos/root", s.uploadTrust)
	only("master", "DELETE /api/nmos/root", s.removeTrust)
	only("master", "DELETE /api/nmos/login", s.forgetLogin)
	only("master", "POST /api/scan", s.scan)
	only("master", "GET /api/ndi/sources", s.listSources(ndiSources))
	only("master", "GET /api/omt/sources", s.listSources(omtSources))
	only("master", "GET /api/srt/sources", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"sources": srtNet.sources(r.Context())})
	})
	only("master", "POST /api/channels", s.addChannels)
	only("master", "GET /api/channels/{id}/tr10", s.tr10Descriptions)
	only("master", "GET /api/tr10/senders", s.foundTR10)
	only("master", "GET /api/tr10/senders/{id}", s.foundTR10SDP)
	only("master", "PUT /api/channels/{id}", s.changeChannel)
	only("master", "DELETE /api/channels/{id}", s.deleteChannel)
	only("master", "POST /api/viewers", s.addViewer)
	only("master", "PUT /api/viewers/{name}", s.changeViewer)
	only("master", "DELETE /api/viewers/{name}", s.deleteViewer)
	only("master", "PUT /api/settings", s.settings)
	only("master", "PUT /api/site", s.saveSite)
	only("master", "POST /api/site/image", s.uploadSiteImage)
	only("master", "POST /api/edges/{id}/accept", s.acceptEdge)
	only("master", "POST /api/edges/{id}/reject", s.rejectEdge)
	only("master", "PUT /api/edges/{id}", s.changeEdge)
	only("master", "DELETE /api/edges/{id}", s.deleteEdge)
	only("edge", "POST /api/edge/connect", s.connectMaster)
	only("edge", "POST /api/edge/disconnect", s.disconnectMaster)
	only("edge", "POST /api/become-master", s.becomeMaster)

	// Viewers use one port for everything a browser needs.
	mux.Handle("/live/", s.balance(engineProxy(engineHLS)))
	mux.Handle("/rtc/", engineProxy(engineWebRTC))
	joint := s.joint(engineProxy(engineHLS))
	mux.HandleFunc("GET /multi/{id}/index.m3u8", joint)
	mux.HandleFunc("GET /multi/{id}/{quality}/{file}", joint)
	for _, q := range smaller {
		mux.Handle(fmt.Sprintf("/rtc%d/", q.height), engineProxy(engineWebRTC))
	}
	// Encoders that send WebRTC (WHIP) to a pushed channel.
	mux.Handle("/in/", engineProxy(engineWebRTC))
	return secure(mux)
}

// balance sends a player that opens an HLS address on the master, such as VLC
// or a TV, to the least busy edge. The player page chooses a server itself
// and marks its requests with a query, so those stay where they are.
func (s *Server) balance(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		q.Del("key") // of a viewer, who may go to an edge as well
		if id, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/live/"), "/index.m3u8"); ok && r.Method == "GET" && len(q) == 0 {
			if cfg := s.store.get(); cfg.Role == "master" {
				if edges := s.cluster.pick(cfg, "", cfg.needsLogin(id)); len(edges) > 0 {
					w.Header().Set("Cache-Control", "no-store")
					http.Redirect(w, r, edges[0]+r.URL.RequestURI(), http.StatusFound)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// engineTransport gives up on an engine that hangs, so viewers' requests do not pile up.
var engineTransport = &http.Transport{MaxIdleConns: 256, MaxIdleConnsPerHost: 64, IdleConnTimeout: time.Minute,
	ResponseHeaderTimeout: 30 * time.Second, DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext}

func engineProxy(addr string) http.Handler {
	return &httputil.ReverseProxy{
		Transport: engineTransport,
		ErrorLog:  log.New(calmLog, "", 0),
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "http", Host: addr})
			r.Out.Header.Del("Cookie")
			for _, c := range r.In.Cookies() {
				if !slices.Contains([]string{cookieHTTP, cookieHTTPS, viewerHTTP, viewerHTTPS}, c.Name) {
					r.Out.AddCookie(c)
				}
			}
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) },
	}
}

func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength != 0 {
			// Nobody may keep a connection by announcing more than they send.
			http.NewResponseController(w).SetReadDeadline(time.Now().Add(time.Minute))
		}
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		if kind, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/"); kind != "live" && kind != "multi" && !isRTC(kind) {
			h.Set("Cache-Control", "no-cache")
			csp := "default-src 'self'; img-src 'self' data: blob:; media-src 'self' blob:; worker-src 'self' blob:; style-src 'self' 'unsafe-inline'"
			if p := r.URL.Path; p == "/" || p == "/site/" || strings.HasPrefix(p, "/watch/") {
				// The player may fetch the stream from an edge server, and other websites may embed it.
				csp = strings.Replace(csp, "media-src 'self' blob:", "media-src 'self' blob: http: https:; connect-src 'self' http: https:", 1)
			} else {
				csp += "; frame-ancestors 'self'"
			}
			h.Set("Content-Security-Policy", csp)
		}
		if strings.HasPrefix(r.URL.Path, "/api/") && r.Method != "GET" {
			// Other websites cannot send this type without permission.
			if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				fail(w, http.StatusUnsupportedMediaType, errors.New("send JSON"))
				return
			}
			// The whole request is read here with a time limit: a browser that
			// lost its network must not keep a handler waiting that holds a lock.
			c := http.NewResponseController(w)
			b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
			if err != nil {
				// The time limit stays, or the web server would wait for the rest of the request.
				w.Header().Set("Connection", "close")
				fail(w, http.StatusBadRequest, errors.New("the request could not be read"))
				return
			}
			c.SetReadDeadline(time.Time{})
			r.Body = io.NopCloser(bytes.NewReader(b))
		}
		next.ServeHTTP(w, r)
	})
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func read(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		fail(w, http.StatusBadRequest, errors.New("the request could not be read"))
		return false
	}
	return true
}

// HTTP and HTTPS have a cookie each: browsers do not let a page over HTTP
// replace a cookie that was set over HTTPS, so signing in there would fail.
const cookieHTTP, cookieHTTPS = "session-http", "session-https"

func sessionIDs(r *http.Request) []string {
	var ids []string
	for _, name := range []string{cookieHTTP, cookieHTTPS} {
		for _, c := range r.CookiesNamed(name) {
			ids = append(ids, c.Value)
		}
	}
	return ids
}

func (s *Server) signedIn(r *http.Request) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range sessionIDs(r) {
		if until, ok := s.sessions[id]; ok && time.Now().Before(until) {
			return true
		}
	}
	return false
}

func (s *Server) newSession(w http.ResponseWriter, r *http.Request) {
	id := randomHex(32)
	s.mu.Lock()
	for k, t := range s.sessions {
		if time.Now().After(t) {
			delete(s.sessions, k)
		}
	}
	s.sessions[id] = time.Now().Add(sessionTime)
	s.mu.Unlock()
	name := cookieHTTP
	if r.TLS != nil {
		name = cookieHTTPS
	}
	http.SetCookie(w, &http.Cookie{Name: name, Value: id, Path: "/", HttpOnly: true, Secure: r.TLS != nil,
		SameSite: http.SameSiteStrictMode, MaxAge: int(sessionTime.Seconds())})
}

func (s *Server) sessionInfo(w http.ResponseWriter, r *http.Request) {
	reply(w, map[string]bool{"needsSetup": s.store.get().PasswordHash == "", "signedIn": s.signedIn(r)})
}

func (s *Server) setup(w http.ResponseWriter, r *http.Request) {
	var q struct{ Password, Role string }
	if !read(w, r, &q) {
		return
	}
	if q.Role == "" {
		q.Role = "master"
	}
	if q.Role != "master" && q.Role != "edge" {
		fail(w, http.StatusBadRequest, errors.New("choose master or edge"))
		return
	}
	if len(q.Password) < 8 {
		fail(w, http.StatusBadRequest, errors.New("use at least 8 characters"))
		return
	}
	salt := randomHex(16)
	hash, err := hashPassword(q.Password, salt)
	if err == nil {
		err = s.store.update(func(c *Config) error {
			if c.PasswordHash != "" {
				return errors.New("a password is already set")
			}
			c.PasswordSalt, c.PasswordHash, c.Role = salt, hash, q.Role
			return nil
		})
	}
	if err != nil {
		fail(w, http.StatusConflict, err)
		return
	}
	s.newSession(w, r)
	reply(w, true)
}

func (s *Server) signIn(w http.ResponseWriter, r *http.Request) {
	var q struct{ Password string }
	if !read(w, r, &q) {
		return
	}
	ok, err := s.checkPassword(r, q.Password)
	if err != nil {
		fail(w, http.StatusTooManyRequests, err)
		return
	}
	if !ok {
		fail(w, http.StatusUnauthorized, errors.New("the password is not correct"))
		return
	}
	s.newSession(w, r)
	reply(w, true)
}

// changePassword sets a new password. It asks for the current one too, so a
// session left open on another computer cannot lock the owner out, and it
// signs out every other browser.
func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) {
	var q struct{ Current, New string }
	if !read(w, r, &q) {
		return
	}
	if len(q.New) < 8 {
		fail(w, http.StatusBadRequest, errors.New("use at least 8 characters for the new password"))
		return
	}
	ok, err := s.checkPassword(r, q.Current)
	if err != nil {
		fail(w, http.StatusTooManyRequests, err)
		return
	}
	if !ok {
		fail(w, http.StatusForbidden, errors.New("the current password is not correct"))
		return
	}
	salt := randomHex(16)
	hash, err := hashPassword(q.New, salt)
	if err == nil {
		err = s.store.update(func(c *Config) error {
			c.PasswordSalt, c.PasswordHash = salt, hash
			c.WatchKey = randomHex(16) // the sessions of before had the old one
			return nil
		})
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	s.mu.Lock()
	s.sessions = map[string]time.Time{}
	s.mu.Unlock()
	s.newSession(w, r)
	reply(w, true)
}

func (s *Server) signOut(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	for _, id := range sessionIDs(r) {
		delete(s.sessions, id)
	}
	s.mu.Unlock()
	reply(w, true)
}

type networkPort struct {
	Name string `json:"name"`
	IP   string `json:"ip"`
}

func networkPorts() []networkPort {
	list := []networkPort{}
	all, _ := net.Interfaces()
	for _, i := range all {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
				list = append(list, networkPort{i.Name, n.IP.String()})
			}
		}
	}
	return list
}

func (s *Server) state(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.get()
	status := s.manager.status()
	https := map[string]any{"port": s.cluster.tlsPort, "certificate": s.certs.siteInfo()}
	if cfg.Role == "edge" {
		var master any
		if cfg.Master != nil {
			master = map[string]any{"url": cfg.Master.URL, "name": cfg.Master.Name, "link": s.cluster.linkView()}
		}
		reply(w, map[string]any{
			"role": "edge", "key": cfg.ownKey(), "channels": cfg.Channels, "status": status, "master": master,
			"found":   s.cluster.foundMasters(),
			"outputs": map[string]int{"rtmp": portRTMP, "srt": portSRT, "rtsp": portRTSP},
			"https":   https,
		})
		return
	}
	s.cluster.edgeViewers(status)
	edges, requests := s.cluster.masterView(cfg)
	_, jxsReceiver := jxsUse(cfg.Channels)
	reply(w, map[string]any{
		"role":     "master",
		"channels": cfg.Channels,
		"status":   status,
		"edges":    edges,
		"viewers":  viewersView(cfg),
		"key":      cfg.ownKey(),
		"requests": requests,
		"settings": map[string]any{"inputIP": cfg.InputIP, "encoder": cfg.Encoder, "publicHost": cfg.PublicHost,
			"multicastIP": cfg.MulticastIP, "multicastTTL": multicastTTL(cfg), "aes67": cfg.AES67, "ptpClock": cfg.PTPClock,
			"ndiDiscovery": cfg.NDIDiscovery, "omtDiscovery": cfg.OMTDiscovery, "tr10": cfg.TR10.view()},
		"announced": s.announcer.sessionsView(),
		"site":      cfg.Site.withDefaults(cfg.Channels),
		"https":     https,
		"machine": map[string]any{"ports": networkPorts(), "encoders": s.manager.encoders,
			"ndi": ndiVersion, "ndiProblem": ndiProblem, "omt": omtVersion, "omtProblem": omtProblem,
			"tr10": tr10Ready, "tr10JXS": tr10JXS, "tr10JXSReceiver": jxsReceiver, "tr10PEP": tr10PEP, "tr10Problem": tr10Problem, "nmos": s.nmos.view(), "nmosRoot": s.certs.nmosTrust().view(), "nmosLogin": s.nmos.loginView(), "ptp": ptp.view()},
		"outputs": map[string]int{"rtmp": portRTMP, "srt": portSRT, "rtsp": portRTSP},
	})
}

func (s *Server) scan(w http.ResponseWriter, r *http.Request) {
	var q struct{ Address string }
	if !read(w, r, &q) {
		return
	}
	var addrs []string
	var srt []srtFound
	var err error
	switch a := strings.TrimSpace(q.Address); {
	case strings.EqualFold(a, "ndi"), strings.EqualFold(a, "omt"):
		// All NDI or OMT sources on the network.
		sources, scheme := ndiSources, ndiScheme
		if strings.EqualFold(a, "omt") {
			sources, scheme = omtSources, omtScheme
		}
		var list []string
		if list, err = sources(r.Context()); err == nil && len(list) == 0 {
			err = fmt.Errorf("no %s sources were found on the network", strings.ToUpper(a))
		}
		for _, n := range list {
			addrs = append(addrs, scheme+n)
		}
	case strings.EqualFold(a, "srt"):
		// All SRT streams that arrive here.
		srt = srtNet.sources(r.Context())
		for _, f := range srt {
			if f.Problem == "" && !slices.Contains(addrs, f.URL) {
				addrs = append(addrs, f.URL)
			}
		}
		if len(srt) == 0 {
			err = fmt.Errorf("no SRT stream arrives. Let the sender call this server (type Caller) on a port from %d to %d", portSRT, lastSRT)
		}
	case hasPrefixFold(a, ndiScheme), hasPrefixFold(a, omtScheme), hasPrefixFold(a, srtScheme):
		var addr string
		if addr, err = normalizeInput(a); err == nil {
			addrs = []string{addr}
		}
	default:
		addrs, err = expandRange(q.Address)
	}
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if !s.scanning.TryLock() {
		fail(w, http.StatusConflict, errors.New("another search is still running"))
		return
	}
	defer s.scanning.Unlock()
	found, err := scan(r.Context(), addrs, s.store.get().InputIP, s.manager.engine)
	if err != nil {
		fail(w, http.StatusBadGateway, err)
		return
	}
	for _, f := range srt {
		if f.Problem != "" {
			found = append(found, Found{URL: f.URL, From: f.From, Error: f.Problem})
			continue
		}
		for i := range found {
			if found[i].URL == f.URL {
				found[i].From, found[i].Local = f.From, f.Local
			}
		}
	}
	reply(w, map[string]any{"searched": len(addrs), "found": found})
}

func hasPrefixFold(s, prefix string) bool {
	_, ok := cutPrefixFold(s, prefix)
	return ok
}

func (s *Server) listSources(find func(context.Context) ([]string, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		list, err := find(r.Context())
		if err != nil {
			fail(w, http.StatusBadGateway, err)
			return
		}
		reply(w, map[string]any{"sources": append([]string{}, list...)})
	}
}

func cleanName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 100 || hasControl(name) {
		return "", errors.New("enter a name with up to 100 characters")
	}
	return name, nil
}

func (s *Server) addChannels(w http.ResponseWriter, r *http.Request) {
	var q []struct {
		Name, URL string
		Program   int
	}
	if !read(w, r, &q) {
		return
	}
	err := s.store.update(func(c *Config) error {
		was := slices.Clone(c.Channels)
		for _, n := range q {
			name, err := cleanName(n.Name)
			if err != nil {
				return err
			}
			addr, err := normalizeInput(n.URL)
			if err != nil {
				return err
			}
			c.Channels = append(c.Channels, Channel{ID: newID(name, c.Channels), Name: name, URL: settlePush(addr, ""), Program: n.Program,
				Enabled: true, Convert: "auto", Outputs: Outputs{HLS: true, WebRTC: true}, Pushes: []Push{}})
		}
		// A search over the server's own multicast groups finds its output; receiving that would loop.
		return checkChange(c, was)
	})
	s.finish(w, err)
}

func (s *Server) finish(w http.ResponseWriter, err error) {
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	s.manager.apply()
	reply(w, true)
}

var errNoChannel = errors.New("this channel no longer exists")

func (s *Server) changeChannel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.finish(w, s.store.update(func(c *Config) error {
		was := slices.Clone(c.Channels)
		for i := range c.Channels {
			if c.Channels[i].ID != id {
				continue
			}
			// Fields that are missing in the request keep their value.
			n := c.Channels[i].clone()
			var pushes struct{ Pushes *[]Push }
			var raw json.RawMessage
			if json.NewDecoder(r.Body).Decode(&raw) != nil || json.Unmarshal(raw, &pushes) != nil {
				return errors.New("the request could not be read")
			}
			if pushes.Pushes != nil {
				n.Pushes = nil // otherwise old entries would shine through
			}
			if json.Unmarshal(raw, &n) != nil {
				return errors.New("the request could not be read")
			}
			n.ID = id
			var err error
			if n.Name, err = cleanName(n.Name); err != nil {
				return err
			}
			if n.URL, err = normalizeInput(n.URL); err != nil {
				return err
			}
			n.URL = settlePush(n.URL, c.Channels[i].URL)
			switch scheme, _, _ := strings.Cut(n.URL, "://"); scheme {
			case "ndi", "omt", "tr10", "push", "srtin":
				n.Program = 0 // only transport streams have several; the dialog cannot change it
			}
			if n.Convert != "auto" && n.Convert != "always" && n.Convert != "never" {
				return errors.New("unknown conversion setting")
			}
			if err := n.SoundMap.check(); err != nil {
				return err
			}
			if n.Height < 0 || n.Height > 4320 || n.Program < 0 {
				return errors.New("unknown quality setting")
			}
			if n.Pushes == nil {
				n.Pushes = []Push{}
			}
			for k := range n.Pushes {
				if n.Pushes[k].URL, err = normalizePush(n.Pushes[k].URL); err != nil {
					return err
				}
				if n.Pushes[k].ID == "" {
					n.Pushes[k].ID = randomHex(6)
				}
			}
			// What a controller set belongs to the description it brought.
			for _, kind := range tr10Kinds {
				if t := n.TR10In.of(kind); t.SDP != c.Channels[i].TR10In.of(kind).SDP {
					t.Privacy, t.PathOff = Privacy{}, [2]bool{}
				}
			}
			if err := n.TR10In.refuseNew(c.Channels[i].TR10In, c.TR10.keyIDs()); err != nil {
				return err
			}
			c.Channels[i] = n
			if err := checkKeys(c); err != nil {
				return err
			}
			return checkChange(c, was)
		}
		return errNoChannel
	}))
}

func (s *Server) deleteChannel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.finish(w, s.store.update(func(c *Config) error {
		for i := range c.Channels {
			if c.Channels[i].ID == id {
				c.Channels = append(c.Channels[:i], c.Channels[i+1:]...)
				return nil
			}
		}
		return errNoChannel
	}))
}

func (s *Server) preview(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	for _, c := range s.store.get().Channels {
		if c.ID == id {
			b, err := os.ReadFile(s.manager.previewFile(id))
			if err != nil {
				break
			}
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Cache-Control", "no-store")
			w.Write(b)
			return
		}
	}
	w.WriteHeader(http.StatusNotFound)
}

func (s *Server) settings(w http.ResponseWriter, r *http.Request) {
	var q struct {
		InputIP, Encoder, PublicHost string
		MulticastIP, PTPClock        string
		NDIDiscovery, OMTDiscovery   string
		MulticastTTL                 int
		AES67                        bool
		TR10                         *TR10Config // missing: as it was
		NMOSLogin                    *loginInput // missing: as it was
	}
	var login loginData
	if !read(w, r, &q) {
		return
	}
	q.PublicHost = strings.TrimSpace(q.PublicHost)
	q.PTPClock = strings.ToUpper(strings.TrimSpace(q.PTPClock))
	discovery, err := normalizeNDIDiscovery(q.NDIDiscovery)
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	omtDiscovery, err := normalizeOMTDiscovery(q.OMTDiscovery)
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	err = s.store.update(func(c *Config) error {
		if q.InputIP != "" && net.ParseIP(q.InputIP).To4() == nil {
			return errors.New("unknown network port")
		}
		switch q.Encoder {
		case "auto", "cpu", "nvidia", "intel", "vaapi":
		default:
			return errors.New("unknown encoder")
		}
		if q.PublicHost != "" && !hostPattern.MatchString(q.PublicHost) {
			return errors.New("enter only a name or address for the public address, such as tv.example.com")
		}
		if q.MulticastIP != "" && net.ParseIP(q.MulticastIP).To4() == nil {
			return errors.New("unknown network port for multicast")
		}
		if q.MulticastTTL == 0 {
			q.MulticastTTL = multicastTTL(*c)
		}
		if q.MulticastTTL < 1 || q.MulticastTTL > 255 {
			return errors.New("the number of routers multicast may cross must be between 1 and 255")
		}
		if q.PTPClock != "" && !ptpPattern.MatchString(q.PTPClock) {
			return errors.New("enter the PTP clock as its ID and domain, such as 00-1D-C1-FF-FE-12-34-56:0, or leave it empty")
		}
		was := *c
		// The caretaker finds the names of the ports.
		if c.InputIP != q.InputIP {
			c.InputPort = ""
		}
		if c.MulticastIP != q.MulticastIP {
			c.MulticastPort = ""
		}
		c.InputIP, c.Encoder, c.PublicHost = q.InputIP, q.Encoder, q.PublicHost
		c.MulticastIP, c.MulticastTTL, c.AES67, c.PTPClock = q.MulticastIP, q.MulticastTTL, q.AES67, q.PTPClock
		c.NDIDiscovery, c.OMTDiscovery = discovery, omtDiscovery
		if q.TR10 != nil {
			// A page from before an update does not know these settings and must not switch the protection off.
			switch q.TR10.Security {
			case "":
				q.TR10.Security, q.TR10.Host, q.TR10.Issuer = c.TR10.Security, c.TR10.Host, c.TR10.Issuer
			case "off":
				q.TR10.Security = ""
			}
			if err := q.TR10.check(); err != nil {
				return err
			}
			q.TR10.NodeID = c.TR10.NodeID
			if err := q.TR10.newKeys(c.TR10.Keys); err != nil {
				return err
			}
			if q.TR10.SecondPort = ""; q.TR10.SecondIP == c.TR10.SecondIP {
				q.TR10.SecondPort = c.TR10.SecondPort
			}
			if t := q.TR10; t.Enabled && t.Security != "" && (!c.TR10.Enabled || t.Security != c.TR10.Security || t.Host != c.TR10.Host) {
				if _, err := s.certs.nmosCertificate(t.Host); err != nil {
					return err
				}
			}
			if q.NMOSLogin != nil {
				if login, err = q.NMOSLogin.data(q.TR10.Issuer); err != nil {
					return err
				}
			}
			c.TR10 = *q.TR10
			if err := checkKeys(c); err != nil {
				return err
			}
		}
		if err := checkPorts(*c, was); err != nil {
			return err
		}
		return secondPortChanged(c, was)
	})
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	// Only now, or the secret could go to the sign-in server from before.
	if q.TR10 != nil && q.NMOSLogin != nil {
		if e := s.nmos.login.typed(login); e != nil {
			err = fmt.Errorf("saved, but not the sign-in for the registry: %v", e)
		}
		s.nmos.look()
	}
	// The settings are saved, so the channels must follow them whatever fails now.
	// The NDI file comes before apply(), which restarts the NDI programs that read it.
	if e := writeNDIConfig(s.store.get()); e != nil {
		err = fmt.Errorf("saved, but the NDI settings could not be written: %v", e)
	}
	omtNet.useServer(omtDiscovery)
	if e := s.manager.engine.setPublicHost(r.Context()); e != nil {
		err = fmt.Errorf("saved, but the streaming engine did not take the public address yet, the server tries again: %v", e)
	}
	s.manager.apply()
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	reply(w, true)
}

// uploadCertificate stores a certificate for HTTPS, so browsers trust this server.
func (s *Server) uploadCertificate(w http.ResponseWriter, r *http.Request) {
	var q struct{ Certificate, Key string }
	if !read(w, r, &q) {
		return
	}
	if err := s.certs.setSite(q.Certificate, q.Key); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	s.nmos.look()
	reply(w, true)
}

func (s *Server) removeCertificate(w http.ResponseWriter, _ *http.Request) {
	if err := s.certs.removeSite(); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	s.nmos.look()
	reply(w, true)
}

// watchInfo tells the public player what it may play and which servers it
// may play it from, best first. It reveals nothing else.
func (s *Server) watchInfo(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.get()
	for _, c := range cfg.Channels {
		if c.ID == r.PathValue("id") && c.Enabled {
			key := ""
			if c.Login {
				if key = s.viewerKey(cfg, r); key == "" {
					fail(w, http.StatusUnauthorized, errors.New("sign in to watch this channel"))
					return
				}
				w.Header().Set("Cache-Control", "no-store")
			}
			var servers []string
			if cfg.Role == "edge" {
				servers = s.cluster.edgeServers(cfg)
			} else {
				// Edges first; this server only takes viewers when no edge can.
				servers = append(s.cluster.pick(cfg, "", c.Login), "")
			}
			var qualities []int
			if len(servers) == 1 && cfg.Role == "master" { // edges have only the best one
				qualities = s.manager.qualities(c.ID)
				if qualities == nil && c.wantsQualities() {
					qualities = []int{} // not yet: the player asks again
				}
			}
			var bug map[string]any
			if cfg.Role == "master" {
				bug = bugView(cfg.Site.withDefaults(nil))
			}
			reply(w, map[string]any{"name": c.Name, "hls": c.Outputs.HLS, "webrtc": c.Outputs.WebRTC, "servers": servers, "bug": bug, "key": key, "qualities": qualities})
			return
		}
	}
	fail(w, http.StatusNotFound, errors.New("this channel is not available"))
}
