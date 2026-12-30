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
}

type loginData struct {
	ClientID string `json:"clientID"`
	Secret   string `json:"secret"`
	// Of a client this server registered itself.
	Issuer  string `json:"issuer,omitempty"`
	Expires int64  `json:"expires,omitempty"` // of the secret, 0: never
	// Allows it to register, when the sign-in server asks for that.
	Initial string `json:"initial,omitempty"`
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
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.data
}

func (l *nmosLogin) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.edits
}

func (l *nmosLogin) set(d loginData, byPerson bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, _ := json.Marshal(d)
	err := writeFile(l.path, b)
	if err != nil && byPerson {
		return err
	}
	l.data = d // one this server registered counts also when it cannot be saved, or it would register again and again
	if byPerson {
		l.edits++
	}
	return err
}

// loginView is for browsers: without the secrets.
func (s *nmosService) loginView() map[string]any {
	if s == nil || s.login == nil {
		return nil
	}
	return s.login.view()
}

func (l *nmosLogin) view() map[string]any {
	d := l.get()
	return map[string]any{"clientID": d.ClientID, "own": d.Issuer != "", "initial": d.Initial != ""}
}

// changeLogin stores what a person typed in. Nothing at all goes back to asking for it.
func (s *Server) changeLogin(w http.ResponseWriter, r *http.Request) {
	var q struct{ ClientID, Secret, Initial string }
	if !read(w, r, &q) {
		return
	}
	d := loginData{ClientID: strings.TrimSpace(q.ClientID), Secret: strings.TrimSpace(q.Secret), Initial: strings.TrimSpace(q.Initial)}
	err := error(nil)
	switch {
	case (d.ClientID == "") != (d.Secret == ""):
		err = errors.New("enter the client ID together with its secret")
	case d.ClientID != "" && d.Initial != "":
		err = errors.New("enter either the client ID with its secret, or a token for registering")
	case len(d.ClientID) > 500 || len(d.Secret) > maxToken || len(d.Initial) > maxToken || !visible(d.ClientID+d.Secret) || !visible(strings.ReplaceAll(d.Initial, " ", "\n")):
		err = errors.New("these cannot be the data of the sign-in server")
	}
	if err == nil {
		err = s.nmos.login.set(d, true)
	}
	if err != nil {
		fail(w, http.StatusBadRequest, err)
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
	renew, expires time.Time
}

// get gives a token for the registry. Fresh: the one before was refused.
func (t *nmosTicket) get(ctx context.Context, fresh bool) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	if t.token != "" && !fresh && now.Before(t.renew) {
		return t.token, nil
	}
	token, lasts, err := t.fetch(ctx)
	if err != nil {
		if t.token != "" && !fresh && now.Before(t.expires) { // it is good for a while yet
			t.renew = now.Add(10 * time.Second)
			calmLog.print("NMOS", "the access token could not be renewed yet: "+err.Error())
			return t.token, nil
		}
		t.token = ""
		return "", err
	}
	t.token, t.expires, t.renew = token, now.Add(lasts), now.Add(max(lasts/2, 5*time.Second))
	return token, nil
}

func (t *nmosTicket) fetch(ctx context.Context) (string, time.Duration, error) {
	t.n.auth.mu.Lock()
	servers, problem := t.n.auth.servers, t.n.auth.problem
	t.n.auth.mu.Unlock()
	if len(servers) == 0 {
		return "", 0, errors.New(cmp.Or(problem, "the sign-in server has not answered yet"))
	}
	s := servers[0]
	d := t.login.get()
	// Another sign-in server does not know a client that was registered at the
	// one before, and must not learn its secret.
	if d.ClientID == "" || d.Issuer != "" && !sameIssuer(d.Issuer, s.issuer) || d.Expires != 0 && time.Now().Unix() >= d.Expires {
		var err error
		if d, err = t.register(ctx, s, d.Initial); err != nil {
			return "", 0, fmt.Errorf("this server could not register at the sign-in server: %w", err)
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
	req.SetBasicAuth(url.QueryEscape(d.ClientID), url.QueryEscape(d.Secret))
	var a struct {
		Token   string  `json:"access_token"`
		Type    string  `json:"token_type"`
		Expires float64 `json:"expires_in"`
	}
	if code, err := t.send(req, &a); err != nil {
		if d.Issuer != "" && slices.Contains([]string{"invalid_client", "unauthorized_client", "access_denied"}, code) {
			return "", 0, fmt.Errorf("waiting for approval at the sign-in server, for the client %.100s (%s)", d.ClientID, code)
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

// send returns the error code of the sign-in server, never what was sent.
func (t *nmosTicket) send(req *http.Request, v any) (code string, err error) {
	req.Header.Set("Accept", "application/json")
	res, err := t.n.web.Do(req)
	if err != nil {
		return "", fmt.Errorf("the sign-in server: %w", t.n.plainly(err))
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 256<<10))
	if !good(res.StatusCode) {
		var e struct{ Error string }
		if json.Unmarshal(b, &e); e.Error != "" && len(e.Error) < 100 && visible(e.Error) {
			return e.Error, fmt.Errorf("the sign-in server refused it (%s)", e.Error)
		}
		return "", fmt.Errorf("the sign-in server answered %s", res.Status)
	}
	if json.Unmarshal(b, v) != nil {
		return "", errors.New("the answer of the sign-in server cannot be read")
	}
	return "", nil
}

// register makes this server a client of the sign-in server.
func (t *nmosTicket) register(ctx context.Context, s authServer, initial string) (d loginData, err error) {
	if s.registerURL == "" {
		return d, errors.New("it takes no registrations, enter a client ID and its secret")
	}
	b, _ := json.Marshal(obj{"client_name": "Polytron Webstreamer " + t.n.cfg.NodeID, "grant_types": []string{"client_credentials"},
		"response_types": []string{"none"}, "scope": "registration", "token_endpoint_auth_method": "client_secret_basic"})
	req, err := http.NewRequestWithContext(ctx, "POST", s.registerURL, strings.NewReader(string(b)))
	if err != nil {
		return d, err
	}
	req.Header.Set("Content-Type", "application/json")
	if initial != "" {
		req.Header.Set("Authorization", "Bearer "+initial)
	}
	var a struct {
		ID      string   `json:"client_id"`
		Secret  string   `json:"client_secret"`
		Expires float64  `json:"client_secret_expires_at"`
		Method  string   `json:"token_endpoint_auth_method"`
		Grants  []string `json:"grant_types"`
	}
	if _, err := t.send(req, &a); err != nil {
		return d, err
	}
	if a.ID == "" || a.Secret == "" || len(a.ID) > 500 || len(a.Secret) > maxToken || !visible(a.ID+a.Secret) ||
		a.Method != "" && a.Method != "client_secret_basic" || len(a.Grants) > 0 && !slices.Contains(a.Grants, "client_credentials") {
		return d, errors.New("it does not offer the way this server signs in, enter a client ID and its secret")
	}
	d = loginData{ClientID: a.ID, Secret: a.Secret, Issuer: s.issuer, Expires: int64(min(max(a.Expires, 0), 1<<40)), Initial: initial}
	calmLog.print("NMOS", fmt.Sprintf("registered at the sign-in server as client %.100q", a.ID))
	if err := t.login.set(d, false); err != nil {
		calmLog.print("NMOS", "the registration at the sign-in server could not be saved: "+err.Error())
	}
	return d, nil
}
