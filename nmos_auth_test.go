package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha512"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const testIssuer = "https://auth.example.com"

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// signToken signs what is given, also nonsense.
func signToken(key *rsa.PrivateKey, header, claims string) string {
	s := b64([]byte(header)) + "." + b64([]byte(claims))
	sum := sha512.Sum512([]byte(s))
	return s + "." + b64(must(rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA512, sum[:])))
}

const rs512 = `{"alg":"RS512","typ":"JWT"}`

// testClaims are good ones, with changes: nil leaves one out.
func testClaims(change map[string]any) string {
	now := time.Now().Unix()
	c := map[string]any{"iss": testIssuer, "sub": "operator@example.com", "aud": []string{"https://*.example.com"}, "client_id": "controller", "exp": now + 60, "iat": now - 1,
		"scope": "node connection", "x-nmos-node": map[string]any{"read": []string{"*"}}, "x-nmos-connection": map[string]any{"read": []string{"*"}, "write": []string{"*"}}}
	for k, v := range change {
		if c[k] = v; v == nil {
			delete(c, k)
		}
	}
	return string(must(json.Marshal(c)))
}

// authNode asks for tokens signed with testKey.
func authNode(t *testing.T) *NMOS {
	t.Helper()
	n, _ := testNMOS(t)
	n.cfg.Security, n.cfg.Host = "auth", "node.example.com"
	n.secure(testCerts(t), loadLogin(t.TempDir()))
	n.auth.busy, n.auth.servers = false, []authServer{{issuer: testIssuer, keys: []*rsa.PublicKey{&testKey.PublicKey}}}
	return n
}

func askWith(n *NMOS, method, path, body string, head ...string) *httptest.ResponseRecorder {
	w, r := httptest.NewRecorder(), httptest.NewRequest(method, path, strings.NewReader(body))
	for _, h := range head {
		r.Header.Add("Authorization", h)
	}
	n.Handler().ServeHTTP(w, r)
	return w
}

func TestTokens(t *testing.T) {
	n := authNode(t)
	now := time.Now().Unix()
	other := must(rsa.GenerateKey(rand.Reader, 2048))
	good := signToken(testKey, rs512, testClaims(nil))
	parts := strings.Split(good, ".")
	claims := func(k string, v any) string { return signToken(testKey, rs512, testClaims(map[string]any{k: v})) }
	const self, conn = "/x-nmos/node/v1.3/self", "/x-nmos/connection/v1.1/single/senders/"
	hs := func() string { // signed with the public key as if it were a shared one
		h := b64([]byte(`{"alg":"HS512"}`)) + "." + parts[1]
		s := sha512.Sum512([]byte(h))
		return h + "." + b64(s[:])
	}()
	for _, x := range []struct {
		name, token, path string
		code              int
	}{
		{"good", good, self, 200},
		{"azp instead of client_id", signToken(testKey, rs512, testClaims(map[string]any{"client_id": nil, "azp": "x"})), self, 200},
		{"one audience as text", claims("aud", "https://node.example.com"), self, 200},
		{"audience without a scheme, in capitals", claims("aud", []string{"x", "NODE.example.com"}), self, 200},
		{"without iat", claims("iat", nil), self, 200},
		{"scope for the start page", claims("x-nmos-connection", nil), "/x-nmos/connection/v1.1/", 200},
		{"scope for more", claims("x-nmos-connection", nil), conn, 403},
		{"another API", claims("x-nmos-node", nil), self, 403},
		{"no API at all", signToken(testKey, rs512, testClaims(map[string]any{"scope": "registration", "x-nmos-node": nil})), "/x-nmos/node/", 403},
		{"expired", claims("exp", now-1), self, 401},
		{"no end", claims("exp", nil), self, 401},
		{"end as text", claims("exp", "9999999999"), self, 401},
		{"end null", claims("exp", json.RawMessage("null")), self, 401},
		{"issued later", claims("iat", now+30), self, 401},
		{"not before", claims("nbf", now+30), self, 401},
		{"no audience", claims("aud", nil), self, 401},
		{"other audience", claims("aud", []string{"https://*.example.org"}), self, 403},
		{"audience with a port", claims("aud", []string{"https://node.example.com:8060"}), self, 403},
		{"audience with a path", claims("aud", []string{"https://node.example.com/x-nmos"}), self, 403},
		{"empty audience", claims("aud", []string{}), self, 403},
		{"no client", claims("client_id", nil), self, 401},
		{"no subject", claims("sub", nil), self, 401},
		{"other issuer", claims("iss", "https://evil.example.com"), self, 401},
		{"issuer almost right", claims("iss", testIssuer+"/"), self, 401},
		{"capitals", signToken(testKey, rs512, strings.Replace(testClaims(nil), `"exp"`, `"EXP"`, 1)), self, 401},
		{"twice", signToken(testKey, rs512, strings.Replace(testClaims(map[string]any{"exp": now - 5}), `{`, `{"exp":9999999999,`, 1)), self, 401},
		{"more after it", signToken(testKey, rs512, testClaims(nil)+"{}"), self, 401},
		{"alg none", b64([]byte(`{"alg":"none"}`)) + "." + parts[1] + ".", self, 401},
		{"alg HS512", hs, self, 401},
		{"alg RS256", signToken(testKey, `{"alg":"RS256"}`, testClaims(nil)), self, 401},
		{"alg in capitals", signToken(testKey, `{"ALG":"RS512"}`, testClaims(nil)), self, 401},
		{"alg twice", signToken(testKey, `{"alg":"none","alg":"RS512"}`, testClaims(nil)), self, 401},
		{"crit", signToken(testKey, `{"alg":"RS512","crit":["b64"],"b64":false}`, testClaims(nil)), self, 401},
		{"two parts", parts[0] + "." + parts[1], self, 401},
		{"four parts", good + ".x", self, 401},
		{"padding", parts[0] + "=." + parts[1] + "." + parts[2], self, 401},
		{"line break", parts[0] + "." + parts[1] + "\n." + parts[2], self, 401},
		{"nonsense", "3b8b2a4e-6f0e-4c39", self, 401},
		{"too long", good + strings.Repeat("A", maxToken), self, 401},
	} {
		w := askWith(n, "GET", x.path, "", "Bearer "+x.token)
		if w.Code != x.code {
			t.Errorf("%s: %d instead of %d: %s", x.name, w.Code, x.code, w.Body)
		}
		kind := map[int]string{401: `Bearer realm="node.example.com", error="invalid_token"`, 403: `Bearer realm="node.example.com", error="insufficient_scope"`}[x.code]
		if got := w.Header().Get("WWW-Authenticate"); got != kind {
			t.Errorf("%s: %q", x.name, got)
		}
	}
	// A wrong signature: the keys are fetched again first, then it is refused.
	for i, code := range []int{503, 503, 401} {
		if i == 2 {
			n.auth.busy = false
		}
		w := askWith(n, "GET", self, "", "Bearer "+signToken(other, rs512, testClaims(nil)))
		if w.Code != code || code == 503 && w.Header().Get("Retry-After") != "5" {
			t.Errorf("wrong signature, request %d: %d", i, w.Code)
		}
	}
	changed := parts[0] + "." + b64([]byte(strings.Replace(testClaims(nil), "controller", "attacker", 1))) + "." + parts[2]
	if w := askWith(n, "GET", self, "", "Bearer "+changed); w.Code != 401 {
		t.Error("changed content: ", w.Code)
	}
	// Good ones work meanwhile.
	if w := askWith(n, "GET", self, "", "bearer "+good); w.Code != 200 {
		t.Error("while keys are fetched: ", w.Code)
	}
}

func TestAccess(t *testing.T) {
	n := authNode(t)
	rights := func(api string, v any) string {
		return "Bearer " + signToken(testKey, rs512, testClaims(map[string]any{"scope": nil, "x-nmos-node": nil, "x-nmos-connection": nil, "x-nmos-" + api: v}))
	}
	type m = map[string]any
	all := rights("connection", m{"read": []string{"*"}, "write": []string{"*"}})
	reads := rights("connection", m{"read": []string{"*"}})
	senders := rights("connection", m{"read": []string{"single/senders/*"}, "write": []string{"single/senders/*"}})
	id := n.bodies("sender")[0]["id"].(string)
	stage := "/x-nmos/connection/v1.1/single/senders/" + id + "/staged"
	for _, x := range []struct {
		method, path, head string
		code               int
	}{
		{"GET", "/", "", 200}, {"GET", "/x-nmos", "", 200}, {"GET", "/x-nmos/", "", 200}, {"HEAD", "/", "", 200},
		{"POST", "/", "", 401}, {"DELETE", "/x-nmos", "", 401}, {"POST", "/", all, 403},
		{"OPTIONS", stage, "", 200},
		{"GET", "/x-nmos/node", "", 401}, {"GET", "/x-nmos/node/v1.3/self", "", 401}, {"PATCH", stage, "", 401}, {"GET", "/other", "", 401}, {"GET", "//x-nmos//node/v1.3/self", "", 401},
		{"GET", "/x-nmos/../x-nmos/node/v1.3/self", "", 401}, {"GET", "/x-nmos/%2e%2e/x-nmos/node/v1.3/self", "", 401}, {"TRACE", stage, "", 401},
		{"GET", "/x-nmos/node/v1.3/self", "Basic YTpi", 401}, {"GET", "/x-nmos/node/v1.3/self", all, 403},
		{"PATCH", stage, all, 200}, {"PATCH", stage, senders, 200}, {"PATCH", stage, reads, 403}, {"GET", stage, reads, 200},
		{"GET", "/x-nmos/connection/v1.1/single/senders", senders, 200}, {"GET", "/x-nmos/connection/v1.1/single/receivers/", senders, 403},
		{"POST", "/x-nmos/connection/v1.1/bulk/senders", senders, 403}, {"POST", "/x-nmos/connection/v1.1/bulk/senders", all, 200},
		{"POST", "/x-nmos/connection/v1.1/single/senders/../../bulk/senders", senders, 403}, {"POST", "/x-nmos/connection/v1.1/single/senders/%2e%2e/%2e%2e/bulk/senders", senders, 403},
		{"POST", "/x-nmos/connection/v1.1/single%2Fsenders%2F..%2F..%2Fbulk/senders", senders, 403},
		{"GET", "/x-nmos/node/v1.3/self", rights("node", m{"READ": []string{"*"}}), 403}, {"GET", "/x-nmos/node/v1.3/self", rights("node", "*"), 403},
		{"GET", "/x-nmos/node/v1.3/self", rights("node", m{"write": []string{"*"}}), 403}, {"GET", "/x-nmos/node/v1.3/self", rights("node", m{"read": []string{"sel"}}), 403},
	} {
		var head []string
		if x.head != "" {
			head = []string{x.head}
		}
		body := ""
		if x.method == "PATCH" {
			body = `{"master_enable":true}`
		} else if strings.Contains(x.path, "bulk") {
			body = `[]`
		}
		w := askWith(n, x.method, x.path, body, head...)
		if w.Code != x.code {
			t.Errorf("%s %s (%.30s): %d instead of %d %s", x.method, x.path, x.head, w.Code, x.code, w.Body)
		}
		if x.head == "" && w.Code == 401 && w.Header().Get("WWW-Authenticate") != `Bearer realm="node.example.com"` {
			t.Error(w.Header())
		}
	}
	if w := askWith(n, "GET", stage, "", all, all); w.Code != 401 {
		t.Error("two sign-ins: ", w.Code)
	}
	if w := askWith(n, "PATCH", stage, strings.Repeat(" ", 2<<20), all); w.Code != 413 {
		t.Error("too large: ", w.Code)
	}
	n.auth = nil
	if w := askWith(n, "GET", stage, "", all); w.Code != 503 {
		t.Error("without the sign-in: ", w.Code)
	}
	n.auth = newNMOSAuth(n) // before the first keys
	if w := askWith(n, "GET", stage, "", all); w.Code != 503 {
		t.Error("without keys: ", w.Code)
	}
	if w := askWith(n, "GET", stage, ""); w.Code != 401 {
		t.Error("without keys and without a token: ", w.Code)
	}
}

func TestAccessIsLogged(t *testing.T) {
	var b bytes.Buffer
	log.SetOutput(&b)
	defer log.SetOutput(os.Stderr)
	n := authNode(t)
	good := signToken(testKey, rs512, testClaims(nil))
	for range 3 {
		askWith(n, "GET", "/x-nmos/node/v1.3/self", "", "Bearer "+good)
	}
	askWith(n, "GET", "/x-nmos/node/v1.3/a%0Ab", "")
	text := b.String()
	if strings.Count(text, "allowed") != 3 || strings.Count(text, "refused") != 1 || !strings.Contains(text, `client "controller", user "operator@example.com"`) || strings.Count(text, "\n") != 4 {
		t.Error(text)
	}
	for _, part := range strings.Split(good, ".") {
		if strings.Contains(text, part[:20]) {
			t.Error("the token is in the log")
		}
	}
}

func TestGlob(t *testing.T) {
	for _, x := range []struct {
		p, s string
		ok   bool
	}{{"", "", true}, {"*", "", true}, {"*", "a/b", true}, {"a*", "ba", false}, {"*a", "ab", false}, {"a*a", "a", false}, {"a*b*c", "axxbyyc", true}, {"a*b*c", "ac", false},
		{"single/*/staged", "single/senders/1/staged", true}, {"*.example.com", "example.com", false}, {"a**b", "ab", true}, {"a.c", "abc", false}} {
		if glob(x.p, x.s) != x.ok {
			t.Errorf("%q %q", x.p, x.s)
		}
	}
}

func TestKeySets(t *testing.T) {
	jwk := func(k *rsa.PublicKey, more string) string {
		return `{"kty":"RSA","n":"` + b64(k.N.Bytes()) + `","e":"` + b64(big.NewInt(int64(k.E)).Bytes()) + `"` + more + `}`
	}
	small := &must(rsa.GenerateKey(rand.Reader, 1024)).PublicKey
	for _, x := range []struct {
		keys string
		n    int
	}{{jwk(&testKey.PublicKey, `,"use":"sig","alg":"RS512","kid":"1"`), 1}, {jwk(&testKey.PublicKey, ""), 1}, {jwk(&testKey.PublicKey, `,"use":"enc"`), 0}, {jwk(&testKey.PublicKey, `,"alg":"RS256"`), 0},
		{jwk(small, ""), 0}, {jwk(&rsa.PublicKey{N: testKey.N, E: 1}, ""), 0}, {jwk(&rsa.PublicKey{N: testKey.N, E: 4}, ""), 0}, {`{"kty":"EC"}`, 0}, {`{"kty":"RSA"}`, 0}, {``, 0},
		{strings.TrimSuffix(strings.Repeat(jwk(&testKey.PublicKey, "")+",", 50), ","), 32}} {
		l, err := readKeys([]byte(`{"keys":[` + x.keys + `]}`))
		if len(l) != x.n || (err == nil) != (x.n > 0) {
			t.Errorf("%.80s: %d %v", x.keys, len(l), err)
		}
	}
}

func FuzzToken(f *testing.F) {
	for _, h := range []string{rs512, `{"alg":"RS512","crit":[]}`, `{}`, `[`} {
		f.Add(h, testClaims(nil), "single/senders/x", "node.example.com")
	}
	f.Add(rs512, `{"iss":"a","sub":"b","azp":"c","exp":1e300,"aud":"**","x-nmos-a":{"read":["*a*b"]}}`, "", "")
	f.Fuzz(func(t *testing.T, head, claims, path, host string) {
		x, _, _, err := readToken(b64([]byte(head)) + "." + b64([]byte(claims)) + "." + b64([]byte("x")))
		if err != nil {
			return
		}
		x.valid(host, time.Now())
		x.allows("GET", strings.Split(path, "/"))
		x.allows("PATCH", append([]string{"x-nmos", "connection", "v1.1"}, strings.Split(path, "/")...))
		readToken(head)
	})
}

// authNet is a sign-in server and a registry with certificates of one root.
type authNet struct {
	mu         sync.Mutex
	key        *rsa.PrivateKey
	lasts      int // of the tokens, in seconds
	clients    map[string]string
	registers  int
	approved   bool
	tokens     map[string]bool
	refuse     int // the registry's answer to everything
	got        map[string]bool
	issuer     string
	registry   string
	fetches    int
	otherNames bool
}

func newAuthNet(t *testing.T, ca *testCA) *authNet {
	t.Helper()
	a := &authNet{key: testKey, lasts: 60, clients: map[string]string{"typed": "s:e&c ret"}, approved: true, tokens: map[string]bool{}, got: map[string]bool{}}
	start := func(h http.HandlerFunc) string {
		cert, key := ca.sign(testKey, time.Hour, "localhost")
		s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a.mu.Lock()
			defer a.mu.Unlock()
			h(w, r)
		}))
		s.TLS = &tls.Config{Certificates: []tls.Certificate{must(tls.X509KeyPair([]byte(cert), []byte(key)))}}
		s.StartTLS()
		t.Cleanup(s.Close)
		_, port, _ := net.SplitHostPort(s.Listener.Addr().String())
		return "localhost:" + port
	}
	answer := func(w http.ResponseWriter, code int, v any) { w.WriteHeader(code); json.NewEncoder(w).Encode(v) }
	addr := start(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server/realm":
			iss := a.issuer
			if a.otherNames {
				iss = "https://evil.example.com"
			}
			b := strings.TrimSuffix(a.issuer, "/realm")
			answer(w, 200, obj{"issuer": iss, "jwks_uri": b + "/keys", "token_endpoint": b + "/token", "registration_endpoint": b + "/register"})
		case "/keys":
			a.fetches++
			answer(w, 200, obj{"keys": []obj{{"kty": "RSA", "n": b64(a.key.N.Bytes()), "e": "AQAB"}}})
		case "/register":
			var q map[string]any
			json.NewDecoder(r.Body).Decode(&q)
			if r.Header.Get("Authorization") != "Bearer start" || q["scope"] != "registration" {
				answer(w, 401, obj{"error": "invalid_token"})
				return
			}
			a.registers++
			a.clients["own"], a.approved = "own secret", false
			answer(w, 201, obj{"client_id": "own", "client_secret": "own secret", "client_secret_expires_at": 0, "grant_types": []string{"client_credentials"}, "token_endpoint_auth_method": "client_secret_basic"})
		case "/token":
			id, secret, _ := r.BasicAuth()
			r.ParseForm()
			if want, ok := a.clients[id]; !ok || queryText(secret) != want || r.PostForm.Get("grant_type") != "client_credentials" || r.PostForm.Get("scope") != "registration" {
				answer(w, 401, obj{"error": "invalid_client"})
				return
			}
			if id == "own" && !a.approved {
				answer(w, 400, obj{"error": "unauthorized_client"})
				return
			}
			tok := "token-" + newUUID()
			a.tokens[tok] = true
			answer(w, 200, obj{"access_token": tok, "token_type": "bearer", "expires_in": a.lasts})
		default:
			w.WriteHeader(404)
		}
	})
	a.issuer = "https://" + addr + "/realm"
	a.registry = start(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch {
		case a.refuse != 0:
			w.WriteHeader(a.refuse)
		case !a.tokens[tok]:
			w.WriteHeader(401)
		case strings.Contains(r.URL.Path, "/health/"):
			if len(a.got) == 0 {
				w.WriteHeader(404)
			}
		case r.Method == "DELETE":
			w.WriteHeader(204)
		default:
			var q struct {
				Type string
				Data struct{ ID, Version string }
			}
			json.Unmarshal(b, &q)
			a.got[q.Type+"/"+q.Data.ID+"/"+q.Data.Version] = true
			w.WriteHeader(201)
		}
	})
	return a
}

func queryText(s string) string {
	return strings.NewReplacer("%3A", ":", "%26", "&", "+", " ").Replace(s)
}

func (a *authNet) set(fn func()) { a.mu.Lock(); defer a.mu.Unlock(); fn() }

func TestLogin(t *testing.T) {
	ca, certs, dir := newTestCA(t, "Test CA"), testCerts(t), t.TempDir()
	certs.setTrust(ca.pem())
	a := newAuthNet(t, ca)
	login := loadLogin(dir)
	n, _ := testNMOS(t)
	n.cfg.Security, n.cfg.Host, n.cfg.Issuer = "auth", "node.example.com", a.issuer
	start := func() *client {
		n.secure(certs, login)
		return &client{n: n, base: "https://" + a.registry + "/x-nmos/registration/v1.3", addr: a.registry, sent: map[string]string{}}
	}
	ctx := context.Background()
	c := start()
	if c.register(ctx) || !strings.Contains(n.explain(c), "has not answered yet") {
		t.Fatal(n.explain(c))
	}
	if err := n.auth.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	// Without data it may not register, with the initial token it can but must be approved.
	if c.register(ctx) || !strings.Contains(n.explain(c), "could not register at the sign-in server") {
		t.Fatal(n.explain(c))
	}
	login.set(loginData{Initial: "start"}, true)
	for range 3 {
		if c.register(ctx) || !strings.Contains(n.explain(c), "waiting for approval") {
			t.Fatal(n.explain(c))
		}
	}
	a.set(func() { a.approved = true })
	if !c.register(ctx) || a.registers != 1 {
		t.Fatal(n.explain(c), a.registers)
	}
	if d := loadLogin(dir).get(); d.ClientID != "own" || !sameIssuer(d.Issuer, a.issuer) {
		t.Fatalf("saved: %+v", d)
	}
	if x := must(os.Stat(filepath.Join(dir, "nmos-oauth.json"))); x.Mode().Perm() != 0o600 {
		t.Error(x.Mode())
	}
	// The typed one, with characters that must be written in a special way.
	login.set(loginData{ClientID: "typed", Secret: "s:e&c ret"}, true)
	c = start()
	n.auth.refresh(ctx)
	if !c.register(ctx) || len(a.tokens) != 2 {
		t.Fatal(n.explain(c), len(a.tokens))
	}
	c.health(ctx)
	if len(a.tokens) != 2 {
		t.Error("a new token for every request")
	}
	// Withdrawn tokens are replaced at once.
	a.set(func() { a.tokens = map[string]bool{} })
	if c.health(ctx) != 200 || len(a.tokens) != 1 {
		t.Error("the withdrawn token was not replaced")
	}
	// Renewed at half of its life, and used on while the sign-in server is away.
	n.ticket.renew = time.Now().Add(-time.Second)
	a.set(func() { a.clients["typed"] = "changed" })
	if c.health(ctx) != 200 || time.Until(n.ticket.renew) < 5*time.Second {
		t.Error("a token that is still good was given up")
	}
	n.ticket.renew, n.ticket.expires = time.Time{}, time.Time{}
	if c.health(ctx) != 0 || !strings.Contains(n.explain(c), "invalid_client") || strings.Contains(n.explain(c), "ret") {
		t.Error(n.explain(c))
	}
	a.set(func() { a.clients["typed"] = "s:e&c ret" })
	// What a registry refuses because of the sign-in must be sent again later.
	for _, code := range []int{401, 403} {
		c.sent = map[string]string{}
		a.set(func() { a.refuse = code })
		if c.sync(ctx) || len(c.sent) != 0 || !strings.Contains(n.explain(c), "refuses the sign-in") {
			t.Errorf("%d: %v %q", code, c.sent, n.explain(c))
		}
		a.set(func() { a.refuse = 0 })
		if !c.sync(ctx) || len(c.sent) == 0 {
			t.Errorf("after %d", code)
		}
	}
	// A client that was registered at one sign-in server is not shown to another.
	login.set(loginData{ClientID: "own", Secret: "own secret", Issuer: "https://before.example.com"}, true)
	c = start()
	n.auth.refresh(ctx)
	if c.health(ctx) != 0 || a.registers != 1 || !strings.Contains(n.explain(c), "could not register") {
		t.Error(n.explain(c))
	}
	// A server that calls itself something else is not trusted.
	a.set(func() { a.otherNames = true })
	c = start()
	if err := n.auth.refresh(ctx); err == nil || !strings.Contains(err.Error(), "calls itself") || len(n.auth.servers) != 0 {
		t.Error(err)
	}
}

func TestNewKeys(t *testing.T) {
	ca, certs := newTestCA(t, "Test CA"), testCerts(t)
	certs.setTrust(ca.pem())
	a := newAuthNet(t, ca)
	n, _ := testNMOS(t)
	n.cfg.Security, n.cfg.Host, n.cfg.Issuer = "auth", "node.example.com", a.issuer
	n.secure(certs, loadLogin(t.TempDir()))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { n.auth.run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	try := func(key *rsa.PrivateKey) int {
		tok := signToken(key, rs512, testClaims(map[string]any{"iss": a.issuer}))
		return askWith(n, "GET", "/x-nmos/node/v1.3/self", "", "Bearer "+tok).Code
	}
	wait := func(key *rsa.PrivateKey, want int) {
		t.Helper()
		for range 200 {
			if c := try(key); c == want {
				return
			} else if c != 503 {
				t.Fatal(c)
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("no answer")
	}
	wait(testKey, 200)
	next := must(rsa.GenerateKey(rand.Reader, 2048))
	a.set(func() { a.key = next })
	wait(next, 200)
	if try(testKey) != 401 { // so soon the keys are not fetched again
		t.Error("the withdrawn key still works")
	}
	for range 20 {
		try(testKey)
	}
	a.set(func() {
		if a.fetches != 2 {
			t.Error("fetched ", a.fetches)
		}
	})
}

func TestLoginSettings(t *testing.T) {
	for issuer, ok := range map[string]bool{"": true, "https://auth.example.com": true, "https://auth.example.com:8443/realms/a": true, "http://auth.example.com": false, "auth.example.com": false,
		"https://u:p@auth.example.com": false, "https://auth.example.com/?a": false, "https://": false} {
		c := TR10Config{Security: "auth", Host: "node.example.com", Issuer: issuer}
		if err := c.check(); (err == nil) != ok {
			t.Errorf("%s: %v", issuer, err)
		}
	}
	m := &Manager{tr10Notify: func() {}}
	s := &Server{nmos: &nmosService{m: m, login: loadLogin(t.TempDir())}}
	put := func(body string) int {
		w := httptest.NewRecorder()
		s.changeLogin(w, httptest.NewRequest("PUT", "/api/nmos/login", strings.NewReader(body)))
		return w.Code
	}
	for body, code := range map[string]int{`{"clientID":"a"}`: 400, `{"secret":"a"}`: 400, `{"clientID":"a","secret":"b","initial":"c"}`: 400, `{"clientID":"a\nb","secret":"b"}`: 400, `{"initial":"a\r\nb"}`: 400, `{}`: 200} {
		if got := put(body); got != code {
			t.Errorf("%s: %d", body, got)
		}
	}
	if put(`{"clientID":" id ","secret":"hidden"}`) != 200 || s.nmos.login.count() != 2 {
		t.Error(s.nmos.login.count())
	}
	if b := string(must(json.Marshal(s.nmos.loginView()))); strings.Contains(b, "hidden") || !strings.Contains(b, `"clientID":"id"`) {
		t.Error(b)
	}
}
