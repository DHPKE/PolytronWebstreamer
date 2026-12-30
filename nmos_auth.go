package main

// Sign-in for the NMOS interface (AMWA IS-10 and BCP-003-02): controllers show
// an access token of the network's sign-in server with every request, and this
// server checks its signature, for whom it is, how long it is valid and what it
// allows. Everything that is not allowed is refused. Decisions:
//   - Only sign-in servers named in the settings or in the DNS are trusted.
//     IS-10 suggests asking the server a token names; that would let everybody
//     make this server connect anywhere.
//   - The name in a token is compared without regard to capital letters.
//   - There is no allowance for clocks that differ, as IS-10 names none.

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	nmosAuthService = "_nmos-auth._tcp"
	maxToken        = 8 << 10
	authAgain       = 10 * time.Second // between two extra requests for keys
)

// issuerURL checks the address of a sign-in server.
func issuerURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || !hostPattern.MatchString(u.Hostname()) || u.User != nil || strings.ContainsAny(s, "?# ") {
		return errors.New("enter the sign-in server as its address (issuer), such as https://auth.example.com")
	}
	return nil
}

// ---- the sign-in servers ----

type authServer struct {
	issuer                         string // as tokens name it
	keysURL, tokenURL, registerURL string
	keys                           []*rsa.PublicKey
	old                            bool // it did not answer the last time
}

type nmosAuth struct {
	n    *NMOS
	kick chan struct{}

	mu      sync.Mutex
	servers []authServer // best first
	problem string
	busy    bool      // keys are being fetched
	asked   time.Time // because of a token
}

func newNMOSAuth(n *NMOS) *nmosAuth {
	return &nmosAuth{n: n, kick: make(chan struct{}, 1), busy: true}
}

// run keeps the keys fresh.
func (a *nmosAuth) run(ctx context.Context) {
	pause := 5 * time.Second
	for ctx.Err() == nil {
		err := a.refresh(ctx)
		a.mu.Lock()
		a.busy, a.problem = false, ""
		if err != nil {
			a.problem = err.Error()
		}
		a.mu.Unlock()
		wait := time.Hour - time.Duration(rand.Int64N(int64(time.Minute)))
		if err != nil {
			if ctx.Err() == nil {
				calmLog.print("NMOS", "sign-in: "+err.Error())
			}
			wait = pause + time.Duration(rand.Int64N(int64(pause)))
			pause = min(pause*2, 5*time.Minute)
		} else {
			pause = 5 * time.Second
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		case <-a.kick:
		}
	}
}

// candidates are the addresses of the sign-in servers, best first.
func (a *nmosAuth) candidates(ctx context.Context) []string {
	if a.n.cfg.Issuer != "" {
		return []string{a.n.cfg.Issuer}
	}
	type server struct {
		url string
		pri int
	}
	var list []server
	for _, s := range browseDNS(ctx, nmosAuthService) {
		pri, err := strconv.Atoi(s.TXT["pri"])
		if err != nil || s.TXT["api_proto"] != "https" || !slices.Contains(strings.Split(s.TXT["api_ver"], ","), "v1.0") {
			continue
		}
		u := "https://" + net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
		if x := strings.Trim(s.TXT["api_selector"], "/"); x != "" {
			u += "/" + x
		}
		if issuerURL(u) == nil {
			list = append(list, server{u, pri})
		}
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].pri < list[j].pri })
	var urls []string
	for _, s := range list[:min(len(list), 5)] {
		urls = append(urls, s.url)
	}
	return urls
}

// refresh asks the sign-in servers for their keys. The old ones stay when that fails.
func (a *nmosAuth) refresh(ctx context.Context) error {
	urls := a.candidates(ctx)
	if len(urls) == 0 {
		return errors.New("no sign-in server found in the DNS")
	}
	a.mu.Lock()
	old := slices.Clone(a.servers)
	a.mu.Unlock()
	var list []authServer
	var failed error
	for _, u := range urls {
		s, err := a.load(ctx, u)
		if err != nil {
			failed = fmt.Errorf("the sign-in server %s: %w", u, err)
			i := slices.IndexFunc(old, func(o authServer) bool { return sameIssuer(o.issuer, u) })
			if i < 0 {
				continue
			}
			s = old[i]
			s.old = true
		}
		if !slices.ContainsFunc(list, func(o authServer) bool { return o.issuer == s.issuer }) {
			list = append(list, s)
		}
	}
	if len(list) > 0 {
		a.mu.Lock()
		a.servers = list
		a.mu.Unlock()
	}
	return failed
}

// sameIssuer compares addresses, whether or not they name the usual port or end with a slash.
func sameIssuer(a, b string) bool {
	plain := func(s string) string {
		u, err := url.Parse(s)
		if err != nil {
			return s
		}
		return strings.TrimSuffix(strings.ToLower(u.Host), ":443") + strings.TrimSuffix(u.EscapedPath(), "/")
	}
	return plain(a) == plain(b)
}

// load reads what a sign-in server says about itself (RFC 8414), and its keys.
func (a *nmosAuth) load(ctx context.Context, issuer string) (s authServer, err error) {
	u, err := url.Parse(issuer)
	if err != nil {
		return s, err
	}
	var meta struct {
		Issuer       string
		Keys         string `json:"jwks_uri"`
		Token        string `json:"token_endpoint"`
		Registration string `json:"registration_endpoint"`
	}
	if err := a.get(ctx, "https://"+u.Host+"/.well-known/oauth-authorization-server"+strings.TrimSuffix(u.EscapedPath(), "/"), &meta); err != nil {
		return s, err
	}
	if issuerURL(meta.Issuer) != nil || !sameIssuer(meta.Issuer, issuer) {
		return s, fmt.Errorf("it calls itself %.200q", meta.Issuer)
	}
	for _, x := range []string{meta.Keys, meta.Token, meta.Registration} {
		if v, err := url.Parse(x); x != "" && (err != nil || v.Scheme != "https" || v.Host == "" || v.User != nil) {
			return s, errors.New("it names an address without encryption")
		}
	}
	if meta.Keys == "" {
		return s, errors.New("it does not say where its keys are")
	}
	var raw json.RawMessage
	if err := a.get(ctx, meta.Keys, &raw); err != nil {
		return s, err
	}
	keys, err := readKeys(raw)
	if err != nil {
		return s, err
	}
	return authServer{issuer: meta.Issuer, keysURL: meta.Keys, tokenURL: meta.Token, registerURL: meta.Registration, keys: keys}, nil
}

func (a *nmosAuth) get(ctx context.Context, url string, v any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	res, err := a.n.web.Do(req)
	if err != nil {
		return a.n.plainly(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("it answered %s", res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20+1))
	if err != nil || len(b) > 1<<20 || json.Unmarshal(b, v) != nil {
		return errors.New("its answer cannot be read")
	}
	return nil
}

// plainly gives a failed connection in words.
func (n *NMOS) plainly(err error) error {
	if x := n.why(err); x != "" {
		return errors.New(x)
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return errors.New("its name is not known to the DNS server")
	}
	return errors.New("it does not answer")
}

// readKeys takes the RSA keys for signatures out of a JSON Web Key Set.
func readKeys(b []byte) ([]*rsa.PublicKey, error) {
	var set struct {
		Keys []struct{ Kty, Use, Alg, N, E string }
	}
	if json.Unmarshal(b, &set) != nil {
		return nil, errors.New("its keys cannot be read")
	}
	var list []*rsa.PublicKey
	for _, k := range set.Keys {
		if k.Kty != "RSA" || k.Use != "" && k.Use != "sig" || k.Alg != "" && k.Alg != "RS512" || len(k.N) > 2000 || len(k.E) > 8 || len(list) >= 32 {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(strings.TrimRight(k.N, "="))
		e, err2 := base64.RawURLEncoding.DecodeString(strings.TrimRight(k.E, "="))
		if err1 != nil || err2 != nil {
			continue
		}
		p := &rsa.PublicKey{N: new(big.Int).SetBytes(n)}
		x := new(big.Int).SetBytes(e)
		if p.N.BitLen() < 2048 || p.N.BitLen() > 8192 || x.BitLen() > 31 || x.Int64() < 3 || x.Bit(0) == 0 {
			continue
		}
		p.E = int(x.Int64())
		list = append(list, p)
	}
	if len(list) == 0 {
		return nil, errors.New("it has no key for tokens signed with RS512")
	}
	return list, nil
}

// state is for the interface: empty when all is well.
func (a *nmosAuth) state() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case len(a.servers) > 0:
		return ""
	case a.problem != "":
		return "nobody can use NMOS now: " + a.problem
	}
	return "waiting for the sign-in server"
}

// ask has the keys fetched again because a token does not fit. It says whether
// it is worth waiting for them.
func (a *nmosAuth) ask() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.busy {
		return true
	}
	if !a.asked.IsZero() && time.Since(a.asked) < authAgain {
		return false
	}
	a.busy, a.asked = true, time.Now()
	select {
	case a.kick <- struct{}{}:
	default:
	}
	return true
}

// ---- tokens ----

// noAccess is why a request is refused.
type noAccess struct {
	code int
	kind string // of RFC 6750, empty: there was no token
	text string
}

func (e noAccess) Error() string { return e.text }

func badToken(format string, a ...any) error {
	return noAccess{http.StatusUnauthorized, "invalid_token", fmt.Sprintf(format, a...)}
}

// token is what a request showed. Until it is verified its content is only a claim.
type token struct {
	mark                    string // to find it in the log without showing it
	issuer, subject, client string
	expires                 float64
	claims                  map[string]json.RawMessage
}

// jsonObject reads an object with the exact names it has. The usual way would
// take "EXP" for "exp", and the last one of two.
func jsonObject(b []byte) (map[string]json.RawMessage, error) {
	bad := errors.New("not a JSON object")
	d := json.NewDecoder(bytes.NewReader(b))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, bad
	}
	m := map[string]json.RawMessage{}
	for d.More() {
		t, err := d.Token()
		name, ok := t.(string)
		if _, twice := m[name]; err != nil || !ok || twice {
			return nil, bad
		}
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return nil, bad
		}
		m[name] = v
	}
	if _, err := d.Token(); err != nil {
		return nil, bad
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, bad
	}
	return m, nil
}

// claim reads one value. There: it is in the token at all.
func claim[T any](m map[string]json.RawMessage, name string) (v T, there bool, err error) {
	raw, there := m[name]
	if !there {
		return v, false, nil
	}
	if string(raw) == "null" {
		return v, true, errors.New("null")
	}
	return v, true, json.Unmarshal(raw, &v)
}

// readToken takes a token apart (RFC 7515): nothing in it is trusted yet.
func readToken(s string) (t token, signed, sig []byte, err error) {
	if len(s) > maxToken {
		return t, nil, nil, badToken("the token is too long")
	}
	sum := sha256.Sum256([]byte(s))
	t.mark = hex.EncodeToString(sum[:8])
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return t, nil, nil, badToken("this is not a signed token")
	}
	var b [3][]byte
	for i, p := range parts {
		if strings.ContainsAny(p, "\r\n") { // which the decoder would skip
			return t, nil, nil, badToken("the token cannot be read")
		}
		if b[i], err = base64.RawURLEncoding.Strict().DecodeString(p); err != nil {
			return t, nil, nil, badToken("the token cannot be read")
		}
	}
	head, err := jsonObject(b[0])
	if err != nil {
		return t, nil, nil, badToken("the token cannot be read")
	}
	if alg, _, err := claim[string](head, "alg"); err != nil || alg != "RS512" {
		return t, nil, nil, badToken("the token is not signed with RS512")
	}
	if _, there := head["crit"]; there {
		return t, nil, nil, badToken("the token needs something this server does not know")
	}
	if t.claims, err = jsonObject(b[1]); err != nil {
		return t, nil, nil, badToken("the token cannot be read")
	}
	var there bool
	for name, to := range map[string]*string{"iss": &t.issuer, "sub": &t.subject} {
		if *to, there, err = claim[string](t.claims, name); err != nil || !there || *to == "" {
			return t, nil, nil, badToken("the token has no %q", name)
		}
	}
	for _, name := range []string{"client_id", "azp"} {
		id, _, err := claim[string](t.claims, name)
		if err != nil {
			return t, nil, nil, badToken("the token has no readable %q", name)
		}
		if t.client == "" {
			t.client = id
		}
	}
	if t.client == "" {
		return t, nil, nil, badToken("the token does not name its client")
	}
	return t, []byte(parts[0] + "." + parts[1]), b[2], nil
}

// verify checks the signature, then what the token says about itself.
func (a *nmosAuth) verify(s string) (token, error) {
	t, signed, sig, err := readToken(s)
	if err != nil {
		return t, err
	}
	a.mu.Lock()
	servers := a.servers
	a.mu.Unlock()
	later := noAccess{http.StatusServiceUnavailable, "", "the keys of the sign-in server are being fetched, try again"}
	if len(servers) == 0 {
		a.ask()
		return t, later
	}
	i := slices.IndexFunc(servers, func(x authServer) bool { return x.issuer == t.issuer })
	if i < 0 {
		return t, badToken("the token is from a sign-in server that is not trusted here")
	}
	sum := sha512.Sum512(signed)
	if !slices.ContainsFunc(servers[i].keys, func(k *rsa.PublicKey) bool {
		return rsa.VerifyPKCS1v15(k, crypto.SHA512, sum[:], sig) == nil
	}) {
		if a.ask() { // perhaps the sign-in server has a new key
			return t, later
		}
		return t, badToken("the signature of the token is wrong")
	}
	return t, t.valid(a.n.cfg.Host, time.Now())
}

// valid checks the time and for which servers a token is.
func (t *token) valid(host string, at time.Time) error {
	now := float64(at.UnixMilli()) / 1000
	clock := "; the clock of this server says " + at.UTC().Format("2006-01-02 15:04:05") + " UTC"
	exp, there, err := claim[float64](t.claims, "exp")
	if err != nil || !there {
		return badToken("the token does not say how long it is valid")
	}
	if t.expires = exp; now >= exp {
		return badToken("the token has expired%s", clock)
	}
	for _, name := range []string{"iat", "nbf"} {
		if from, _, err := claim[float64](t.claims, name); err != nil {
			return badToken("the token cannot be read")
		} else if from > now {
			return badToken("the token is not valid yet%s", clock)
		}
	}
	list, there, err := claim[[]string](t.claims, "aud")
	if err != nil {
		var one string
		one, _, err = claim[string](t.claims, "aud")
		list = []string{one}
	}
	if err != nil || !there {
		return badToken("the token does not say for which servers it is")
	}
	if !slices.ContainsFunc(list, func(x string) bool { return isFor(x, host) }) {
		return noAccess{http.StatusForbidden, "insufficient_scope", "the token is for other servers"}
	}
	return nil
}

// isFor tells whether an entry of "aud", such as https://*.example.com, means a host.
func isFor(aud, host string) bool {
	aud = strings.ToLower(aud)
	if x, ok := strings.CutPrefix(aud, "https://"); ok {
		aud = x
	} else {
		aud = strings.TrimPrefix(aud, "http://")
	}
	return aud != "" && !strings.ContainsAny(aud, ":/?#@") && glob(aud, strings.ToLower(host))
}

// glob compares with a pattern in which * stands for anything.
func glob(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	last := len(parts) - 1
	s, ok := strings.CutPrefix(s, parts[0])
	for _, p := range parts[1:last] {
		var after string
		var found bool
		if _, after, found = strings.Cut(s, p); !found {
			return false
		}
		s = after
	}
	return ok && strings.HasSuffix(s, parts[last])
}

// allows tells whether a token permits a request. The path is the cleaned one,
// in parts, that the request is answered with.
func (t *token) allows(method string, p []string) bool {
	if len(p) < 2 || p[0] != "x-nmos" {
		return false
	}
	right := "write"
	if method == http.MethodGet || method == http.MethodHead {
		right = "read"
	}
	raw, there := t.claims["x-nmos-"+p[1]]
	if right == "read" && len(p) <= 3 { // the start pages of an API
		if there {
			return true
		}
		scope, _, err := claim[string](t.claims, "scope")
		return err == nil && slices.Contains(strings.Fields(scope), p[1])
	}
	rights, err := jsonObject(raw)
	if !there || err != nil {
		return false
	}
	list, _, err := claim[[]string](rights, right)
	if err != nil {
		return false
	}
	rest := strings.Join(p[min(len(p), 3):], "/")
	return slices.ContainsFunc(list, func(x string) bool {
		// "single/receivers/*" is meant to include the list itself. For writing the path must fit exactly.
		return glob(x, rest) || right == "read" && glob(x, rest+"/")
	})
}

// control gives the paths of the device model a token is good for (BCP-003-02, IS-12).
func (t *token) control() (*ncRights, error) {
	r := &ncRights{until: time.Unix(int64(min(t.expires, 1<<40)), 0)}
	raw, there := t.claims["x-nmos-control"]
	rights, err := jsonObject(raw)
	if there && err == nil {
		if r.read, _, err = claim[[]string](rights, "read"); err == nil {
			r.write, _, err = claim[[]string](rights, "write")
		}
	}
	if !there || err != nil || len(r.read)+len(r.write) == 0 {
		return nil, noAccess{http.StatusForbidden, "insufficient_scope", "the token does not allow this"}
	}
	return r, nil
}

// permit decides about a request. Path is the cleaned one, in parts. The
// control protocol gets the rights of the token, for every command.
func (n *NMOS) permit(r *http.Request, p []string) (rights *ncRights, err error) {
	reads := r.Method == http.MethodGet || r.Method == http.MethodHead
	if reads && (p[0] == "" || p[0] == "x-nmos" && len(p) == 1) {
		return nil, nil // says only which interfaces there are
	}
	var t token
	head := r.Header.Values("Authorization")
	kind, value := "", ""
	if len(head) == 1 {
		kind, value, _ = strings.Cut(head[0], " ")
	} else if q := r.URL.Query()["access_token"]; len(head) == 0 && len(q) == 1 && isControl(p) {
		kind, value = "Bearer", q[0] // a browser cannot send the header with a WebSocket (IS-10)
	}
	switch {
	case n.auth == nil:
		err = noAccess{http.StatusServiceUnavailable, "", "the sign-in is not ready"}
	case len(head) > 1:
		err = badToken("more than one sign-in")
	case !strings.EqualFold(kind, "Bearer"):
		err = noAccess{http.StatusUnauthorized, "", "sign in first: this needs an access token"}
	default:
		if t, err = n.auth.verify(strings.TrimSpace(value)); err == nil && isControl(p) {
			rights, err = t.control()
		} else if err == nil && !t.allows(r.Method, p) {
			err = noAccess{http.StatusForbidden, "insufficient_scope", "the token does not allow this"}
		}
	}
	// IS-10 asks for a record of every decision, so nothing is held back here.
	what := "allowed"
	if err != nil {
		what = "refused, " + err.Error()
	}
	who := ""
	if t.mark != "" {
		who = "; token " + t.mark
	}
	if t.client != "" {
		who += fmt.Sprintf(" for client %.100q, user %.100q, from %.200q", t.client, t.subject, t.issuer)
	}
	if t.expires > 0 {
		who += ", until " + time.Unix(int64(min(t.expires, 1<<40)), 0).UTC().Format(time.RFC3339)
	}
	log.Printf("NMOS access: %.20q %.300q by %s: %s%s", r.Method, r.URL.Path, r.RemoteAddr, what, who)
	return rights, err
}

// deny answers a refused request (RFC 6750 section 3).
func (n *NMOS) deny(w http.ResponseWriter, err error) {
	e := noAccess{http.StatusUnauthorized, "", err.Error()}
	errors.As(err, &e)
	if e.code == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "5")
	} else {
		x := fmt.Sprintf(`Bearer realm="%s"`, n.cfg.Host)
		if e.kind != "" {
			x += fmt.Sprintf(`, error="%s"`, e.kind)
		}
		w.Header().Set("WWW-Authenticate", x)
	}
	nmosFail(w, refuse(e.code, "%s", e.text))
}
