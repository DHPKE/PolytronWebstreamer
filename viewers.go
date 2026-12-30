package main

// Viewer logins. A channel with the switch "Only with login" is played only
// with the key of a viewer, which always is in the address as ?key=…, in every
// format. A person gets it by signing in with name and password; VLC, TVs and
// screens have it in the address they were given. The engine lists the address
// of everybody who watches, so mayWatch decides about new viewers and those
// that are there already.

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Viewer is somebody who may watch the channels with login.
type Viewer struct {
	Name string `json:"name"`
	Salt string `json:"salt"`
	Hash string `json:"hash"`
	Key  string `json:"key"` // a new one ends every session and address of before
}

const maxViewers = 1000

var (
	viewerName    = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N} ._@-]{0,59}$`)
	viewerKeyForm = regexp.MustCompile(`^[0-9a-f]{32}$`)
	viewerKeyText = regexp.MustCompile(`\bkey=[0-9a-f]{32}\b`) // in logs

	errNoViewer = errors.New("this viewer does not exist any more")
)

func (c *Config) findViewer(name string) int {
	return slices.IndexFunc(c.Viewers, func(v Viewer) bool { return strings.EqualFold(v.Name, name) })
}

// ownKey lets the administration play the channels with login. Edges get it as
// a viewer without a name, and use it as well.
func (c Config) ownKey() string {
	if i := c.findViewer(""); i >= 0 {
		return c.Viewers[i].Key
	}
	sum := sha256.Sum256([]byte("watch " + c.EngineSecret))
	return hex.EncodeToString(sum[:16])
}

func (c Config) knowsKey(key string) bool {
	if !viewerKeyForm.MatchString(key) {
		return false
	}
	found := subtle.ConstantTimeCompare([]byte(c.ownKey()), []byte(key))
	for _, v := range c.Viewers {
		found |= subtle.ConstantTimeCompare([]byte(v.Key), []byte(key))
	}
	return found == 1
}

// needsLogin is also true for a channel that does not exist.
func (c Config) needsLogin(id string) bool {
	return !slices.ContainsFunc(c.Channels, func(ch Channel) bool { return ch.ID == id && !ch.Login })
}

// mayWatch decides about a viewer: the format must be on, and the address must
// have a key when the channel wants one.
func mayWatch(cfg Config, path, protocol, query string) bool {
	if !allowed(cfg, path, protocol) {
		return false
	}
	_, id, _ := strings.Cut(path, "/")
	if !cfg.needsLogin(id) {
		return true
	}
	q, _ := url.ParseQuery(query)
	return cfg.knowsKey(q.Get("key"))
}

// ---- in the browser ----

// The cookie holds the key itself, so a screen stays signed in when the server
// restarts. Two names for the same reason as with the sessions.
const viewerHTTP, viewerHTTPS = "viewer-http", "viewer-https"

func (s *Server) viewerKey(cfg Config, r *http.Request) string {
	if key := r.URL.Query().Get("key"); cfg.knowsKey(key) {
		return key
	}
	for _, name := range []string{viewerHTTP, viewerHTTPS} {
		for _, c := range r.CookiesNamed(name) {
			if cfg.knowsKey(c.Value) {
				return c.Value
			}
		}
	}
	if s.signedIn(r) {
		return cfg.ownKey()
	}
	return ""
}

func setViewerCookie(w http.ResponseWriter, r *http.Request, key string, age time.Duration) {
	name := viewerHTTP
	if r.TLS != nil {
		name = viewerHTTPS
	}
	http.SetCookie(w, &http.Cookie{Name: name, Value: key, Path: "/", HttpOnly: true, Secure: r.TLS != nil,
		SameSite: http.SameSiteLaxMode, MaxAge: int(age.Seconds())})
}

func (s *Server) viewerSignIn(w http.ResponseWriter, r *http.Request) {
	var q struct{ Name, Password string }
	if !read(w, r, &q) {
		return
	}
	cfg, v := s.store.get(), Viewer{Salt: "00", Hash: "-"} // an unknown name takes as long as a wrong password
	if i := cfg.findViewer(strings.TrimSpace(q.Name)); i >= 0 && cfg.Viewers[i].Name != "" {
		v = cfg.Viewers[i]
	}
	ok, err := s.viewerGate.check(func() bool { return v.matches(q.Password) })
	switch {
	case err != nil:
		fail(w, http.StatusTooManyRequests, err)
	case !ok:
		fail(w, http.StatusForbidden, errors.New("the name or the password is not correct"))
	default:
		setViewerCookie(w, r, v.Key, 365*24*time.Hour)
		reply(w, map[string]string{"key": v.Key}) // inside another website the browser may refuse the cookie
	}
}

func (s *Server) viewerSignOut(w http.ResponseWriter, r *http.Request) {
	for _, name := range []string{viewerHTTP, viewerHTTPS} {
		http.SetCookie(w, &http.Cookie{Name: name, Path: "/", HttpOnly: true, Secure: name == viewerHTTPS, SameSite: http.SameSiteLaxMode, MaxAge: -1})
	}
	reply(w, true)
}

func (v Viewer) matches(password string) bool {
	hash, err := hashPassword(password, v.Salt)
	return err == nil && subtle.ConstantTimeCompare([]byte(hash), []byte(v.Hash)) == 1
}

func (v *Viewer) setPassword(password string) (err error) {
	if len(password) < 8 || len(password) > 200 {
		return errors.New("use at least 8 characters for the password")
	}
	v.Salt, v.Key = randomHex(16), randomHex(16)
	v.Hash, err = hashPassword(password, v.Salt)
	return err
}

// ---- in the administration ----

func (s *Server) addViewer(w http.ResponseWriter, r *http.Request) {
	var q struct{ Name, Password string }
	if !read(w, r, &q) {
		return
	}
	v := Viewer{Name: strings.TrimSpace(q.Name)}
	if !viewerName.MatchString(v.Name) {
		fail(w, http.StatusBadRequest, errors.New("the name can have up to 60 letters, digits, spaces and . _ @ -"))
		return
	}
	if err := v.setPassword(q.Password); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	s.finish(w, s.store.update(func(c *Config) error {
		switch {
		case c.findViewer(v.Name) >= 0:
			return errors.New("there is a viewer with this name already")
		case len(c.Viewers) >= maxViewers:
			return errors.New("there are too many viewers")
		}
		c.Viewers = append(c.Viewers, v)
		return nil
	}))
}

// changeViewer sets a new password, or without one only a new key. Both end
// the sessions and addresses of before.
func (s *Server) changeViewer(w http.ResponseWriter, r *http.Request) {
	var q struct{ Password string }
	if !read(w, r, &q) {
		return
	}
	v := Viewer{Key: randomHex(16)}
	if q.Password != "" {
		if err := v.setPassword(q.Password); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
	}
	s.finish(w, s.store.update(func(c *Config) error {
		i := c.findViewer(r.PathValue("name"))
		if i < 0 {
			return errNoViewer
		}
		c.Viewers[i].Key = v.Key
		if v.Hash != "" {
			c.Viewers[i].Salt, c.Viewers[i].Hash = v.Salt, v.Hash
		}
		return nil
	}))
}

func (s *Server) deleteViewer(w http.ResponseWriter, r *http.Request) {
	s.finish(w, s.store.update(func(c *Config) error {
		i := c.findViewer(r.PathValue("name"))
		if i < 0 {
			return errNoViewer
		}
		c.Viewers = slices.Delete(c.Viewers, i, i+1)
		return nil
	}))
}

// viewersView is for the administration: it makes the addresses with the keys.
func viewersView(cfg Config) []map[string]string {
	list := []map[string]string{}
	for _, v := range cfg.Viewers {
		list = append(list, map[string]string{"name": v.Name, "key": v.Key})
	}
	return list
}

// ---- edges ----

// viewersForEdge gives an edge what it needs to check viewers itself, but only
// when there is a channel with login.
func viewersForEdge(cfg Config) []Viewer {
	if !slices.ContainsFunc(cfg.Channels, func(c Channel) bool { return c.Login }) {
		return nil
	}
	return append([]Viewer{{Key: cfg.ownKey()}}, cfg.Viewers...)
}

// goodViewers are those of the master that can be used.
func goodViewers(list []Viewer) []Viewer {
	var good []Viewer
	for _, v := range list[:min(len(list), maxViewers+1)] {
		if viewerKeyForm.MatchString(v.Key) && (v.Name == "" || viewerName.MatchString(v.Name)) {
			good = append(good, v)
		}
	}
	return good
}
