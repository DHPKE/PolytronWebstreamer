package main

// This server's own sign-in at the NMOS registry (AMWA IS-10, BCP-003-02): it
// gets an access token from the network's sign-in server and shows it to the
// registry, and to nobody else. The client ID and its secret are typed in, or
// this server asks for them itself (RFC 7591), which a person may have to
// approve there. They are kept in a file of their own and never shown again.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// nmosLogin is what this server signs in with.
type nmosLogin struct {
	path string

	mu    sync.Mutex
	data  loginData
	edits int // by a person
	// When to register again at a sign-in server whose answer was of no use, and
	// why. It may have made a client each time.
	later map[string]registerLater
}

type registerLater struct {
	at    time.Time
	why   string
	pause time.Duration
}

// loginData always says for which sign-in server something is: no other one
// may learn it.
type loginData struct {
	Typed   loginClient            `json:"typed,omitzero"`
	Initial loginClient            `json:"initial,omitzero"` // its Secret allows this server to register
	Own     map[string]loginClient `json:"own,omitempty"`    // that it registered itself, by issuer
}

type loginClient struct {
	ID      string `json:"id,omitempty"`
	Secret  string `json:"secret,omitempty"`
	Issuer  string `json:"issuer,omitempty"`  // empty: the first one it is sent to
	Expires int64  `json:"expires,omitempty"` // of the secret, 0: never
}

// fits tells whether a sign-in server may see it.
func (c loginClient) fits(issuer string) bool {
	return c.Secret != "" && (c.Issuer == "" || sameIssuer(c.Issuer, issuer))
}

func loadLogin(dataDir string) *nmosLogin {
	l := &nmosLogin{path: filepath.Join(dataDir, "nmos-oauth.json")}
	b, err := os.ReadFile(l.path)
	if err == nil {
		err = json.Unmarshal(b, &l.data)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		calmLog.print("NMOS", "the saved sign-in cannot be read, enter it again")
	}
	return l
}

func (l *nmosLogin) get() loginData {
	d, _ := l.now()
	return d
}

// now also says how often a person changed it.
func (l *nmosLogin) now() (loginData, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	d := l.data
	d.Own = maps.Clone(d.Own)
	return d, l.edits
}

func (l *nmosLogin) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.edits
}

// typed replaces everything with what a person entered.
func (l *nmosLogin) typed(d loginData) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, _ := json.Marshal(d)
	if err := writeFile(l.path, b); err != nil {
		return err
	}
	l.data, l.later = d, nil
	l.edits++
	return nil
}

// change keeps what this server learned. It counts also when it cannot be
// saved, or this server would register again and again.
func (l *nmosLogin) change(fn func(d *loginData)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.data.Own = maps.Clone(l.data.Own) // others may be reading the old one
	fn(&l.data)
	b, _ := json.Marshal(l.data)
	if err := writeFile(l.path, b); err != nil {
		calmLog.print("NMOS", "the registration at the sign-in server could not be saved: "+err.Error())
	}
}

func (l *nmosLogin) wait(issuer string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if x := l.later[issuer]; time.Now().Before(x.at) {
		return fmt.Errorf("%s (next try at %s UTC)", x.why, x.at.UTC().Format("15:04"))
	}
	return nil
}

const longestPause = 6 * time.Hour

// postpone waits at least so long, and twice as long each time it happens again.
func (l *nmosLogin) postpone(issuer string, d time.Duration, why string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.later == nil || len(l.later) > 20 {
		l.later = map[string]registerLater{}
	}
	d = min(max(d, 2*l.later[issuer].pause), longestPause)
	l.later[issuer] = registerLater{time.Now().Add(d), why, d}
}

// loginView is for browsers: without the secrets.
func (s *nmosService) loginView() map[string]any {
	if s == nil || s.login == nil {
		return nil
	}
	return s.login.view()
}

func (l *nmosLogin) view() map[string]any {
	d, own := l.get(), []string{}
	for _, k := range slices.Sorted(maps.Keys(d.Own)) {
		own = append(own, d.Own[k].ID)
	}
	return map[string]any{"clientID": d.Typed.ID, "own": strings.Join(own, ", "), "initial": d.Initial.Secret != ""}
}

// loginInput is what a person typed in, for the sign-in server in the same settings.
type loginInput struct{ ClientID, Secret, Initial string }

func (q loginInput) data(issuer string) (d loginData, err error) {
	id, secret, initial := strings.TrimSpace(q.ClientID), strings.TrimSpace(q.Secret), strings.TrimSpace(q.Initial)
	switch {
	case (id == "") != (secret == ""):
		return d, errors.New("enter the client ID together with its secret")
	case id != "" && initial != "":
		return d, errors.New("enter either the client ID with its secret, or a token for registering")
	case len(id) > 500 || len(secret) > maxToken || len(initial) > maxToken || !visible(id+secret+initial) || strings.Contains(initial, " "):
		return d, errors.New("these cannot be the data of the sign-in server")
	}
	if id != "" {
		d.Typed = loginClient{ID: id, Secret: secret, Issuer: issuer}
	}
	if initial != "" {
		d.Initial = loginClient{Secret: initial, Issuer: issuer}
	}
	return d, nil
}

// forgetLogin makes this server begin anew: it then registers itself.
func (s *Server) forgetLogin(w http.ResponseWriter, _ *http.Request) {
	if err := s.nmos.login.typed(loginData{}); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	s.nmos.look()
	reply(w, true)
}

// visible: only characters that can be printed.
func visible(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r < ' ' || r > '~' })
}

// ---- the access token ----

// nmosTicket holds the present access token.
type nmosTicket struct {
	n     *NMOS
	login *nmosLogin

	mu             sync.Mutex
	token          string
	from           string // the sign-in server that gave it
	renew, expires time.Time
}

// inherit takes over what the node before had, when it signed in the same way.
// A change of the clock or of an address then works also while the sign-in
// server is away.
func (n *NMOS) inherit(old *NMOS) {
	if old == nil || !n.asks() || !old.asks() || n.cfg.Issuer != old.cfg.Issuer || n.cfg.Trust != old.cfg.Trust {
		return
	}
	old.auth.mu.Lock()
	n.auth.servers = slices.Clone(old.auth.servers)
	old.auth.mu.Unlock()
	if n.cfg.Login != old.cfg.Login {
		return
	}
	t := old.ticket
	t.mu.Lock()
	defer t.mu.Unlock()
	n.ticket.token, n.ticket.from, n.ticket.renew, n.ticket.expires = t.token, t.from, t.renew, t.expires
}

// get gives a token for the registry. Fresh: the one before was refused.
func (t *nmosTicket) get(ctx context.Context, fresh bool) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	if t.token != "" && !fresh && now.Before(t.renew) {
		return t.token, nil
	}
	alive := t.token != "" && now.Before(t.expires)
	token, from, lasts, err := t.fetch(ctx, alive)
	if err != nil {
		if alive && !fresh { // it is good for a while yet
			t.renew = now.Add(10 * time.Second)
			calmLog.print("NMOS", "the access token could not be renewed yet: "+err.Error())
			return t.token, nil
		}
		t.token = ""
		return "", err
	}
	t.token, t.from, t.expires, t.renew = token, from, now.Add(lasts), now.Add(max(lasts/2, 5*time.Second))
	return token, nil
}

// away: a sign-in server gave no answer, so another one may be asked.
type away struct{ error }

// fetch gets a token. While the present one is good, only the server that gave
// it is asked: another server means another client, and a registry binds a node
// to its client. Afterwards the others come too, but this server becomes a new
// client there only when those before it are away.
func (t *nmosTicket) fetch(ctx context.Context, alive bool) (token, from string, lasts time.Duration, err error) {
	t.n.auth.mu.Lock()
	servers, problem := slices.Clone(t.n.auth.servers), t.n.auth.problem
	t.n.auth.mu.Unlock()
	if alive {
		servers = slices.DeleteFunc(servers, func(s authServer) bool { return s.issuer != t.from })
	}
	if len(servers) == 0 {
		return "", "", 0, errors.New(cmp.Or(problem, "the sign-in server has not answered yet"))
	}
	slices.SortStableFunc(servers, func(a, b authServer) int { // those that answered last time first
		switch {
		case a.old == b.old:
			return 0
		case b.old:
			return -1
		}
		return 1
	})
	var first, other error
	allAway := true
	for _, s := range servers {
		d, edits := t.login.now()
		if edits != t.n.cfg.Login { // perhaps meant for another sign-in server than ours
			return "", "", 0, errors.New("the sign-in was changed, starting again")
		}
		known := d.Own[s.issuer].Secret != ""
		if d.Typed.Secret != "" {
			if known = d.Typed.Issuer != ""; !d.Typed.fits(s.issuer) {
				other = fmt.Errorf("the client ID in the settings is for the sign-in server %.200s, not for %.200s: enter the one for this server", d.Typed.Issuer, s.issuer)
				continue
			}
		}
		if !allAway && !known {
			continue
		}
		token, lasts, err := t.fetchFrom(ctx, s, d)
		if err == nil {
			return token, s.issuer, lasts, nil
		}
		if first == nil {
			first = err
		}
		if ctx.Err() != nil {
			break
		}
		allAway = allAway && errors.As(err, new(away))
	}
	return "", "", 0, cmp.Or(first, other)
}

func (t *nmosTicket) fetchFrom(ctx context.Context, s authServer, d loginData) (string, time.Duration, error) {
	c, own := d.Typed, false
	if c.Secret == "" {
		c, own = d.Own[s.issuer], true
		if c.Secret == "" || c.Expires != 0 && time.Now().Unix() >= c.Expires {
			var err error
			if c, err = t.register(ctx, s, d.Initial); err != nil {
				return "", 0, fmt.Errorf("this server could not register at the sign-in server: %w", err)
			}
		}
	}
	if s.tokenURL == "" {
		return "", 0, errors.New("the sign-in server does not say where it gives tokens")
	}
	form := url.Values{"grant_type": {"client_credentials"}, "scope": {"registration"}}
	req, err := http.NewRequestWithContext(ctx, "POST", s.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(c.ID), url.QueryEscape(c.Secret))
	var a struct {
		Token   string  `json:"access_token"`
		Type    string  `json:"token_type"`
		Expires float64 `json:"expires_in"`
	}
	code, err := t.send(req, &a)
	if !own && c.Issuer == "" && arrived(err) { // it knows the secret now, so no other one may
		t.login.change(func(d *loginData) {
			if d.Typed == c {
				d.Typed.Issuer = s.issuer
			}
		})
	}
	if err != nil {
		if own && slices.Contains([]string{"invalid_client", "unauthorized_client", "access_denied"}, code) {
			return "", 0, fmt.Errorf(`waiting for approval at the sign-in server, for the client %.100s (%s); if it was deleted there, use "Register again"`, c.ID, code)
		}
		return "", 0, fmt.Errorf("no access token: %w", err)
	}
	if a.Token == "" || len(a.Token) > maxToken || !visible(a.Token) || strings.Contains(a.Token, " ") || !strings.EqualFold(a.Type, "Bearer") {
		return "", 0, errors.New("the sign-in server gave no usable access token")
	}
	if !(a.Expires > 0) {
		a.Expires = 30 // the shortest one
	}
	return a.Token, time.Duration(min(a.Expires, 30*24*3600) * float64(time.Second)), nil
}

// lost: the sign-in server may have done what it was asked for.
type lost struct{ error }

func (e away) Unwrap() error { return e.error }

// arrived tells whether the sign-in server may have read the request.
func arrived(err error) bool { return !errors.As(err, new(away)) || errors.As(err, new(lost)) }

// send returns the error code of the sign-in server, never what was sent.
func (t *nmosTicket) send(req *http.Request, v any) (code string, err error) {
	req.Header.Set("Accept", "application/json")
	res, err := t.n.web.Do(req)
	if err != nil {
		why := fmt.Errorf("the sign-in server: %w", t.n.plainly(err))
		var dial *net.OpError
		var dns *net.DNSError
		if errors.As(err, &dial) && dial.Op == "dial" || errors.As(err, &dns) || t.n.why(err) != "" {
			return "", away{why}
		}
		return "", away{lost{why}}
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 256<<10))
	if !good(res.StatusCode) {
		if res.StatusCode >= 500 { // out of order, or something in front of it is
			return "", away{lost{fmt.Errorf("the sign-in server answered %s", res.Status)}}
		}
		var e struct{ Error string }
		if json.Unmarshal(b, &e); e.Error != "" && len(e.Error) < 100 && visible(e.Error) {
			return e.Error, fmt.Errorf("the sign-in server refused it (%s)", e.Error)
		}
		return "", fmt.Errorf("the sign-in server answered %s", res.Status)
	}
	if json.Unmarshal(b, v) != nil {
		return "", lost{errors.New("the answer of the sign-in server cannot be read")}
	}
	return "", nil
}

// register makes this server a client of the sign-in server.
func (t *nmosTicket) register(ctx context.Context, s authServer, initial loginClient) (c loginClient, err error) {
	if s.registerURL == "" {
		return c, errors.New("it takes no registrations, enter a client ID and its secret")
	}
	if err := t.login.wait(s.issuer); err != nil {
		return c, err
	}
	b, _ := json.Marshal(obj{"client_name": "Polytron Webstreamer " + t.n.cfg.NodeID, "grant_types": []string{"client_credentials"},
		"response_types": []string{"none"}, "scope": "registration", "token_endpoint_auth_method": "client_secret_basic"})
	req, err := http.NewRequestWithContext(ctx, "POST", s.registerURL, strings.NewReader(string(b)))
	if err != nil {
		return c, err
	}
	req.Header.Set("Content-Type", "application/json")
	if initial.fits(s.issuer) {
		req.Header.Set("Authorization", "Bearer "+initial.Secret)
	}
	var a struct {
		ID      string   `json:"client_id"`
		Secret  string   `json:"client_secret"`
		Expires float64  `json:"client_secret_expires_at"`
		Method  string   `json:"token_endpoint_auth_method"`
		Grants  []string `json:"grant_types"`
	}
	_, err = t.send(req, &a)
	if initial.Secret != "" && initial.Issuer == "" && arrived(err) {
		t.login.change(func(d *loginData) {
			if d.Initial == initial {
				d.Initial.Issuer = s.issuer
			}
		})
	}
	if err != nil {
		if errors.As(err, new(lost)) && ctx.Err() == nil {
			t.login.postpone(s.issuer, time.Minute, err.Error())
		}
		return c, err
	}
	if a.ID == "" || a.Secret == "" || len(a.ID) > 500 || len(a.Secret) > maxToken || !visible(a.ID+a.Secret) ||
		a.Method != "" && a.Method != "client_secret_basic" || len(a.Grants) > 0 && !slices.Contains(a.Grants, "client_credentials") {
		err := errors.New("it does not offer the way this server signs in, enter a client ID and its secret")
		t.login.postpone(s.issuer, longestPause, err.Error())
		return c, err
	}
	calmLog.print("NMOS", fmt.Sprintf("registered at the sign-in server as client %.100q", a.ID))
	c = loginClient{ID: a.ID, Secret: a.Secret, Issuer: s.issuer, Expires: int64(min(max(a.Expires, 0), 1<<40))}
	if c.Expires < time.Now().Add(time.Hour).Unix() { // a wrong clock, or a time from now: not worth a new client each time
		c.Expires = 0
	}
	t.login.change(func(d *loginData) {
		if d.Own == nil || len(d.Own) >= 10 {
			d.Own = map[string]loginClient{}
		}
		d.Own[s.issuer] = c
	})
	return c, nil
}
