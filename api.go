package main

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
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

	mu       sync.Mutex
	sessions map[string]time.Time
	scanning sync.Mutex
	login    sync.Mutex // one password check at a time slows down guessing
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
	only("master", "POST /api/scan", s.scan)
	only("master", "GET /api/ndi/sources", s.listNDI)
	only("master", "POST /api/channels", s.addChannels)
	only("master", "PUT /api/channels/{id}", s.changeChannel)
	only("master", "DELETE /api/channels/{id}", s.deleteChannel)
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
	// Encoders that send WebRTC (WHIP) to a pushed channel.
	mux.Handle("/in/", engineProxy(engineWebRTC))
	return secure(mux)
}

// balance sends a player that opens an HLS address on the master, such as VLC
// or a TV, to the least busy edge. The player page chooses a server itself
// and marks its requests with a query, so those stay where they are.
func (s *Server) balance(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.URL.RawQuery == "" && strings.HasSuffix(r.URL.Path, "/index.m3u8") {
			if cfg := s.store.get(); cfg.Role == "master" {
				if edges := s.cluster.pick(cfg, ""); len(edges) > 0 {
					w.Header().Set("Cache-Control", "no-store")
					http.Redirect(w, r, edges[0]+r.URL.EscapedPath(), http.StatusFound)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func engineProxy(addr string) http.Handler {
	return &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "http", Host: addr})
			r.Out.Header.Del("Cookie")
			for _, c := range r.In.Cookies() {
				if c.Name != "session" {
					r.Out.AddCookie(c)
				}
			}
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) },
	}
}

func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		if !strings.HasPrefix(r.URL.Path, "/live/") && !strings.HasPrefix(r.URL.Path, "/rtc/") {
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
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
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

func (s *Server) signedIn(r *http.Request) bool {
	c, err := r.Cookie("session")
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	until, ok := s.sessions[c.Value]
	return ok && time.Now().Before(until)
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
	http.SetCookie(w, &http.Cookie{Name: "session", Value: id, Path: "/", HttpOnly: true, Secure: r.TLS != nil,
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
	s.login.Lock()
	ok := s.store.get().checkPassword(q.Password)
	if !ok {
		time.Sleep(500 * time.Millisecond)
	}
	s.login.Unlock()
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
	s.login.Lock()
	ok := s.store.get().checkPassword(q.Current)
	if !ok {
		time.Sleep(500 * time.Millisecond)
	}
	s.login.Unlock()
	if !ok {
		fail(w, http.StatusForbidden, errors.New("the current password is not correct"))
		return
	}
	salt := randomHex(16)
	hash, err := hashPassword(q.New, salt)
	if err == nil {
		err = s.store.update(func(c *Config) error {
			c.PasswordSalt, c.PasswordHash = salt, hash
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
	if c, err := r.Cookie("session"); err == nil {
		s.mu.Lock()
		delete(s.sessions, c.Value)
		s.mu.Unlock()
	}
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
			"role": "edge", "channels": cfg.Channels, "status": status, "master": master,
			"found":   s.cluster.foundMasters(),
			"outputs": map[string]int{"rtmp": portRTMP, "srt": portSRT, "rtsp": portRTSP},
			"https":   https,
		})
		return
	}
	s.cluster.edgeViewers(status)
	edges, requests := s.cluster.masterView(cfg)
	reply(w, map[string]any{
		"role":     "master",
		"channels": cfg.Channels,
		"status":   status,
		"edges":    edges,
		"requests": requests,
		"settings": map[string]any{"inputIP": cfg.InputIP, "encoder": cfg.Encoder, "publicHost": cfg.PublicHost,
			"multicastIP": cfg.MulticastIP, "multicastTTL": multicastTTL(cfg), "aes67": cfg.AES67, "ptpClock": cfg.PTPClock,
			"ndiDiscovery": cfg.NDIDiscovery},
		"announced": s.announcer.sessionsView(),
		"site":      cfg.Site.withDefaults(cfg.Channels),
		"https":     https,
		"machine": map[string]any{"ports": networkPorts(), "encoders": s.manager.encoders,
			"ndi": ndiVersion, "ndiProblem": ndiProblem},
		"outputs": map[string]int{"rtmp": portRTMP, "srt": portSRT, "rtsp": portRTSP},
	})
}

func (s *Server) scan(w http.ResponseWriter, r *http.Request) {
	var q struct{ Address string }
	if !read(w, r, &q) {
		return
	}
	var addrs []string
	var err error
	switch a := strings.TrimSpace(q.Address); {
	case strings.EqualFold(a, "ndi"):
		// All NDI sources on the network.
		var list []string
		if list, err = ndiSources(r.Context()); err == nil && len(list) == 0 {
			err = errors.New("no NDI sources were found on the network")
		}
		for _, n := range list {
			addrs = append(addrs, ndiScheme+n)
		}
	case len(a) > len(ndiScheme) && strings.EqualFold(a[:len(ndiScheme)], ndiScheme):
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
	found, err := scan(r.Context(), addrs, s.store.get().InputIP)
	if err != nil {
		fail(w, http.StatusBadGateway, err)
		return
	}
	reply(w, map[string]any{"searched": len(addrs), "found": found})
}

func (s *Server) listNDI(w http.ResponseWriter, r *http.Request) {
	list, err := ndiSources(r.Context())
	if err != nil {
		fail(w, http.StatusBadGateway, err)
		return
	}
	reply(w, map[string]any{"sources": append([]string{}, list...)})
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
		return checkChannels(c.Channels)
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
			if n.Convert != "auto" && n.Convert != "always" && n.Convert != "never" {
				return errors.New("unknown conversion setting")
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
			c.Channels[i] = n
			return checkChannels(c.Channels)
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
		NDIDiscovery                 string
		MulticastTTL                 int
		AES67                        bool
	}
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
	hostChanged := false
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
		hostChanged = c.PublicHost != q.PublicHost
		c.InputIP, c.Encoder, c.PublicHost = q.InputIP, q.Encoder, q.PublicHost
		c.MulticastIP, c.MulticastTTL, c.AES67, c.PTPClock = q.MulticastIP, q.MulticastTTL, q.AES67, q.PTPClock
		c.NDIDiscovery = discovery
		return nil
	})
	if err == nil {
		// Before apply() restarts the NDI programs, so they read the new file.
		if e := writeNDIConfig(s.store.get()); e != nil {
			err = fmt.Errorf("saved, but the NDI settings could not be written: %v", e)
		}
	}
	if err == nil && hostChanged {
		if e := s.manager.engine.setPublicHost(r.Context()); e != nil {
			err = fmt.Errorf("saved, but the streaming engine did not take the public address: %v", e)
		}
	}
	s.finish(w, err)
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
	reply(w, true)
}

func (s *Server) removeCertificate(w http.ResponseWriter, _ *http.Request) {
	if err := s.certs.removeSite(); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	reply(w, true)
}

// watchInfo tells the public player what it may play and which servers it
// may play it from, best first. It reveals nothing else.
func (s *Server) watchInfo(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.get()
	for _, c := range cfg.Channels {
		if c.ID == r.PathValue("id") && c.Enabled {
			var servers []string
			if cfg.Role == "edge" {
				servers = s.cluster.edgeServers(cfg)
			} else {
				// Edges first; this server only takes viewers when no edge can.
				servers = append(s.cluster.pick(cfg, ""), "")
			}
			var bug map[string]any
			if cfg.Role == "master" {
				bug = bugView(cfg.Site.withDefaults(nil))
			}
			reply(w, map[string]any{"name": c.Name, "hls": c.Outputs.HLS, "webrtc": c.Outputs.WebRTC, "servers": servers, "bug": bug})
			return
		}
	}
	fail(w, http.StatusNotFound, errors.New("this channel is not available"))
}
