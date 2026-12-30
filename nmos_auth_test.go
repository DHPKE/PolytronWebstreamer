package main

import (
	"bytes"
	"cmp"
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
	taiOffset() // says once that the machine does not know it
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
	method     string
	fail       func(r *http.Request, typ string) bool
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
			answer(w, 201, obj{"client_id": "own", "client_secret": "own secret", "client_secret_expires_at": 0, "grant_types": []string{"client_credentials"}, "token_endpoint_auth_method": cmp.Or(a.method, "client_secret_basic")})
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
		case a.fail != nil && a.fail(r, string(b)):
			w.WriteHeader(503)
		case r.Method == "DELETE":
			p := strings.Split(r.URL.Path, "/")
			for k := range a.got {
				if strings.Contains(k, "/"+p[len(p)-1]+"/") {
					delete(a.got, k)
				}
			}
			w.WriteHeader(204)
		default:
			var q struct {
				Type string
				Data struct{ ID, Version string }
			}
			json.Unmarshal(b, &q)
			for k := range a.got { // the new version replaces the old one
				if strings.HasPrefix(k, q.Type+"/"+q.Data.ID+"/") {
					delete(a.got, k)
				}
			}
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
		n.cfg.Login = login.count()
		n.secure(certs, login)
		return &client{n: n, base: "https://" + a.registry + "/x-nmos/registration/v1.3", addr: a.registry, registered: &registered{sent: map[string]string{}}}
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
	login.typed(loginData{Initial: loginClient{Secret: "start"}})
	c = start()
	n.auth.refresh(ctx)
	for range 3 {
		if c.register(ctx) || !strings.Contains(n.explain(c), "waiting for approval") {
			t.Fatal(n.explain(c))
		}
	}
	a.set(func() { a.approved = true })
	if !c.register(ctx) || a.registers != 1 {
		t.Fatal(n.explain(c), a.registers)
	}
	if d := loadLogin(dir).get(); d.Own[a.issuer].ID != "own" || d.Initial.Issuer != a.issuer {
		t.Fatalf("saved: %+v", d)
	}
	if x := must(os.Stat(filepath.Join(dir, "nmos-oauth.json"))); x.Mode().Perm() != 0o600 {
		t.Error(x.Mode())
	}
	// The typed one, with characters that must be written in a special way.
	login.typed(loginData{Typed: loginClient{ID: "typed", Secret: "s:e&c ret"}})
	c = start()
	n.auth.refresh(ctx)
	if !c.register(ctx) || len(a.tokens) != 2 {
		t.Fatal(n.explain(c), len(a.tokens))
	}
	if d := loadLogin(dir).get(); d.Typed.Issuer != a.issuer {
		t.Fatalf("not tied to the server that accepted it: %+v", d)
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
	for _, d := range []loginData{{Own: map[string]loginClient{"https://before.example.com": {ID: "own", Secret: "own secret"}}, Initial: loginClient{Secret: "start", Issuer: "https://before.example.com"}},
		{Typed: loginClient{ID: "typed", Secret: "s:e&c ret", Issuer: "https://before.example.com"}}} {
		login.typed(d)
		c = start()
		n.auth.refresh(ctx)
		before := len(a.tokens)
		if c.health(ctx) != 0 || a.registers != 1 || len(a.tokens) != before || c.failed == nil {
			t.Error(n.explain(c), a.registers)
		}
	}
	// An answer that cannot be used does not lead to one client after the other.
	login.typed(loginData{Initial: loginClient{Secret: "start"}})
	a.set(func() { a.method = "client_secret_post" })
	c = start()
	n.auth.refresh(ctx)
	for range 3 {
		if c.health(ctx) != 0 || a.registers != 2 || !strings.Contains(n.explain(c), "does not offer the way") {
			t.Error(n.explain(c), a.registers)
		}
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
		c := TR10Config{Enabled: true, Security: "auth", Host: "node.example.com", Issuer: issuer}
		if err := c.check(); (err == nil) != ok {
			t.Errorf("%s: %v", issuer, err)
		}
	}
	for in, ok := range map[loginInput]bool{{"a", "", ""}: false, {"", "a", ""}: false, {"a", "b", "c"}: false, {"a\nb", "b", ""}: false, {"", "", "a b"}: false,
		{"", "", "a\r\nb"}: false, {}: true, {" id ", "hidden", ""}: true, {"", "", "x"}: true} {
		if _, err := in.data(""); (err == nil) != ok {
			t.Errorf("%q: %v", in, err)
		}
	}
	l := loadLogin(t.TempDir())
	l.typed(must(loginInput{" id ", "hidden", ""}.data("https://auth.example.com")))
	if l.count() != 1 || l.get().Typed != (loginClient{ID: "id", Secret: "hidden", Issuer: "https://auth.example.com"}) {
		t.Error(l.count(), l.get())
	}
	if b := string(must(json.Marshal(l.view()))); strings.Contains(b, "hidden") || !strings.Contains(b, `"clientID":"id"`) {
		t.Error(b)
	}
	s := &Server{nmos: &nmosService{m: &Manager{tr10Notify: func() {}}, login: l}}
	w := httptest.NewRecorder()
	if s.forgetLogin(w, nil); w.Code != 200 || l.count() != 2 || l.get().Typed.ID != "" {
		t.Error(w.Code, l.get())
	}
	// Each lost answer waits longer, up to a limit.
	for _, want := range []time.Duration{1, 2, 4} {
		l.postpone("a", time.Minute, "x")
		if d := time.Until(l.later["a"].at); d < want*time.Minute-time.Second || d > want*time.Minute || l.wait("a") == nil || l.wait("b") != nil {
			t.Error(want, d)
		}
	}
	for range 20 {
		l.postpone("a", time.Minute, "x")
	}
	if l.later["a"].pause != longestPause {
		t.Error(l.later["a"].pause)
	}
}

// Two sign-in servers: the second one is asked when the first one is away.
func TestTwoSignInServers(t *testing.T) {
	ca, certs := newTestCA(t, "Test CA"), testCerts(t)
	certs.setTrust(ca.pem())
	a, b := newAuthNet(t, ca), newAuthNet(t, ca)
	login := loadLogin(t.TempDir())
	login.typed(loginData{Initial: loginClient{Secret: "start"}})
	n, _ := testNMOS(t)
	n.cfg.Security, n.cfg.Host = "auth", "node.example.com"
	n.cfg.Login = login.count()
	n.secure(certs, login)
	ctx := context.Background()
	sa, sb := must(n.auth.load(ctx, a.issuer)), must(n.auth.load(ctx, b.issuer))
	n.auth.servers = []authServer{sa, sb}
	get := func(from *authNet) error {
		t.Helper()
		tok, err := n.ticket.get(ctx, true)
		if (err == nil) != from.tokens[tok] {
			t.Fatal("a token of the other one", err)
		}
		return err
	}
	if err := get(a); err == nil || !strings.Contains(err.Error(), "waiting for approval") || b.registers != 0 {
		t.Fatal(err, b.registers)
	}
	a.approved = true
	if err := get(a); err != nil {
		t.Fatal(err)
	}
	// The token is good: nobody else is asked, whatever is wrong with the first one.
	dead, old, ended := sa, sa, func() { n.ticket.expires, n.ticket.renew = time.Time{}, time.Time{} }
	dead.tokenURL = "https://localhost:1/token"
	old.old = true
	for _, list := range [][]authServer{{dead, sb}, {sb, dead}, {sb}} {
		n.auth.servers = list
		n.ticket.renew = time.Time{}
		if tok, err := n.ticket.get(ctx, false); err != nil || !a.tokens[tok] || len(b.tokens) != 0 || b.registers != 0 {
			t.Fatal(err, b.registers)
		}
	}
	n.auth.servers = []authServer{old, sb}
	if err := get(a); err != nil {
		t.Fatal(err)
	}
	// It ended: the second one takes over, without ever seeing the token for registering at the first one.
	ended()
	n.auth.servers = []authServer{dead, sb}
	if _, err := n.ticket.get(ctx, false); err == nil || b.registers != 0 {
		t.Fatal("registered with the token of the first one")
	}
	login.change(func(d *loginData) { d.Own[b.issuer] = loginClient{ID: "typed", Secret: "s:e&c ret"} })
	if err := get(b); err != nil {
		t.Fatal(err)
	}
	// The first one is back, but the present token is of the second one.
	n.auth.servers = []authServer{sa, sb}
	if err := get(b); err != nil {
		t.Fatal(err)
	}
	ended()
	if err := get(a); err != nil || a.registers != 1 {
		t.Fatal(err, a.registers)
	}
	// The first one answers, but refuses: the second one knows this server already.
	a.set(func() { a.approved = false })
	ended()
	if err := get(b); err != nil {
		t.Fatal(err)
	}
	// Another node takes over what this one had.
	next, _ := testNMOS(t)
	next.cfg = n.cfg
	next.secure(certs, login)
	if next.inherit(n); len(next.auth.servers) != 2 || next.ticket.token != n.ticket.token || next.ticket.from != sb.issuer {
		t.Error("nothing taken over")
	}
	next.cfg.Issuer = "https://other.example.com"
	next.secure(certs, login)
	if next.inherit(n); len(next.auth.servers) != 0 || next.ticket.token != "" {
		t.Error("taken over from another sign-in server")
	}
	// Something new was typed in, perhaps for other settings than those of this node.
	before := len(a.tokens) + len(b.tokens)
	login.typed(loginData{Typed: loginClient{ID: "typed", Secret: "s:e&c ret"}})
	ended()
	if _, err := n.ticket.get(ctx, false); err == nil || len(a.tokens)+len(b.tokens) != before || login.get().Typed.Issuer != "" {
		t.Error("used by a node with older settings", err)
	}
}

// A secret without a sign-in server belongs to the first one that may have read it.
func TestSecretStaysWithOne(t *testing.T) {
	ca, certs := newTestCA(t, "Test CA"), testCerts(t)
	certs.setTrust(ca.pem())
	b := newAuthNet(t, ca)
	reached := 0
	gone := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached++
		c, _, _ := w.(http.Hijacker).Hijack() // it was read, and no answer comes
		c.Close()
	}))
	cert := must(tls.X509KeyPair(func() ([]byte, []byte) { c, k := ca.sign(testKey, time.Hour, "localhost"); return []byte(c), []byte(k) }()))
	gone.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	gone.StartTLS()
	defer gone.Close()
	at := strings.Replace(gone.URL, "127.0.0.1", "localhost", 1)
	ctx := context.Background()
	for _, d := range []loginData{{Typed: loginClient{ID: "typed", Secret: "s:e&c ret"}}, {Initial: loginClient{Secret: "start"}}} {
		login := loadLogin(t.TempDir())
		login.typed(d)
		n, _ := testNMOS(t)
		n.cfg.Security, n.cfg.Host, n.cfg.Login = "auth", "node.example.com", login.count()
		n.secure(certs, login)
		a := authServer{issuer: at, tokenURL: at + "/token", registerURL: at + "/register"}
		n.auth.servers = []authServer{a, must(n.auth.load(ctx, b.issuer))}
		reached = 0
		for range 2 {
			if _, err := n.ticket.get(ctx, false); err == nil || len(b.tokens) != 0 || b.registers != 0 {
				t.Errorf("sent to both: %v", err)
			}
		}
		if x := login.get(); reached == 0 || cmp.Or(x.Typed.Issuer, x.Initial.Issuer) != at {
			t.Errorf("%d %+v", reached, x)
		}
	}
	if reached != 1 {
		t.Error("registered again at once: ", reached)
	}
}

// A sign-in server that is out of order is not asked for one client after the
// other, whatever it writes, and the next one is asked.
func TestSignInServerOutOfOrder(t *testing.T) {
	ca, certs := newTestCA(t, "Test CA"), testCerts(t)
	certs.setTrust(ca.pem())
	b := newAuthNet(t, ca)
	b.approved = true
	reached, code := map[string]int{}, 500
	broken := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached[r.URL.Path]++
		w.WriteHeader(code)
		io.WriteString(w, `{"error":"server_error"}`)
	}))
	broken.TLS = &tls.Config{Certificates: []tls.Certificate{must(tls.X509KeyPair(func() ([]byte, []byte) { c, k := ca.sign(testKey, time.Hour, "localhost"); return []byte(c), []byte(k) }()))}}
	broken.StartTLS()
	defer broken.Close()
	at := strings.Replace(broken.URL, "127.0.0.1", "localhost", 1)
	ctx, login := context.Background(), loadLogin(t.TempDir())
	n, _ := testNMOS(t)
	n.cfg.Security, n.cfg.Host = "auth", "node.example.com"
	n.secure(certs, login)
	a := authServer{issuer: at, tokenURL: at + "/token", registerURL: at + "/register"}
	n.auth.servers = []authServer{a}
	for range 3 {
		if _, err := n.ticket.get(ctx, false); err == nil || !strings.Contains(err.Error(), "500") {
			t.Error(err)
		}
	}
	if reached["/register"] != 1 {
		t.Error("registered again at once: ", reached)
	}
	// It has a client there, but gets no token: the next server is asked.
	login.change(func(d *loginData) {
		d.Own = map[string]loginClient{at: {ID: "x", Secret: "y"}, b.issuer: {ID: "typed", Secret: "s:e&c ret"}}
	})
	n.auth.servers = append(n.auth.servers, must(n.auth.load(ctx, b.issuer)))
	if tok, err := n.ticket.get(ctx, false); err != nil || !b.tokens[tok] || reached["/token"] != 1 {
		t.Error(err, reached)
	}
}

// The sign-in is saved with the settings, or not at all.
func TestSettingsWithLogin(t *testing.T) {
	_, m := testNMOS(t)
	m.engine = &Engine{store: m.store, hosts: "[]"}
	login := loadLogin(t.TempDir())
	s := &Server{store: m.store, manager: m, certs: testCerts(t), nmos: newNMOSService(m, testCerts(t), login)}
	save := func(tr10, more string) int {
		w := httptest.NewRecorder()
		s.settings(w, httptest.NewRequest("PUT", "/api/settings", strings.NewReader(`{"encoder":"auto","tr10":`+tr10+more+`}`)))
		return w.Code
	}
	// TR-10 stays off here, so no certificate is needed.
	a, b := `{"security":"auth","issuer":"https://a.example.com"}`, `{"security":"auth","issuer":"https://b.example.com"}`
	want := func(what string, count int, c loginClient) {
		t.Helper()
		if login.count() != count || login.get().Typed != c {
			t.Errorf("%s: %d %+v", what, login.count(), login.get().Typed)
		}
	}
	first := loginClient{ID: "one", Secret: "s1", Issuer: "https://a.example.com"}
	save(a, `,"nmosLogin":{"clientID":"one","secret":"s1"}`)
	want("saved", 1, first)
	save(a, "")
	want("without it", 1, first)
	if save(b, `,"multicastTTL":999,"nmosLogin":{"clientID":"two","secret":"s2"}`) != 400 || m.store.get().TR10.Issuer != "https://a.example.com" {
		t.Error("the settings were not refused")
	}
	want("settings refused", 1, first)
	if save(b, `,"nmosLogin":{"clientID":"two"}`) != 400 || m.store.get().TR10.Issuer != "https://a.example.com" {
		t.Error("the sign-in was not refused")
	}
	want("sign-in refused", 1, first)
	save(b, `,"nmosLogin":{"clientID":"two","secret":"s2"}`)
	want("changed", 2, loginClient{ID: "two", Secret: "s2", Issuer: "https://b.example.com"})
}

// After a failure at one registry the next one gets everything, and what went
// is taken back there.
func TestRegisterFailureLeavesNothingBehind(t *testing.T) {
	n, m := testNMOS(t)
	bad, got, order := false, map[string]string{}, []string{}
	reg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Type string
			Data struct{ ID, Version string }
		}
		json.NewDecoder(r.Body).Decode(&q)
		p := strings.Split(r.URL.Path, "/")
		switch {
		case r.Method == "DELETE":
			delete(got, p[len(p)-1])
			order = append(order, p[len(p)-2])
			w.WriteHeader(204)
		case strings.Contains(r.URL.Path, "/health/"):
		case bad && q.Type != "node":
			w.WriteHeader(500)
		case bad:
			w.WriteHeader(201)
		case got[q.Data.ID] != "":
			got[q.Data.ID] = q.Data.Version
			w.WriteHeader(200)
		default:
			got[q.Data.ID] = q.Data.Version
			w.WriteHeader(201)
		}
	}))
	defer reg.Close()
	ctx := context.Background()
	c := &client{n: n, base: reg.URL + "/x-nmos/registration/v1.3", registered: &registered{sent: map[string]string{}}}
	same := func(what string) {
		t.Helper()
		list := n.snapshot()
		for _, r := range list {
			if got[r.id] != r.version {
				t.Errorf("%s: %s is %q, not %q", what, r.kind, got[r.id], r.version)
			}
		}
		if len(got) != len(list) || len(c.order) != len(list) {
			t.Errorf("%s: %d there, %d noted, %d wanted", what, len(got), len(c.order), len(list))
		}
	}
	if !c.register(ctx) {
		t.Fatal("not registered")
	}
	same("first")
	// A sender goes, and another registry takes only the new node.
	m.store.update(func(c *Config) error { c.Channels[0].TR10.Audio = false; return nil })
	n.refresh()
	if bad = true; c.register(ctx) {
		t.Fatal("registered at the broken one")
	}
	if bad = false; !c.sync(ctx) {
		t.Fatal("not sent")
	}
	same("back at the first")
	for range 3 { // it knows the node, so it is taken back and sent again
		if !c.register(ctx) {
			t.Fatal("not registered again")
		}
	}
	same("again")
	order = nil
	if c.leave(); len(got) != 0 || order[len(order)-1] != "nodes" {
		t.Error("the node must go last: ", order)
	}
}

// Whatever a registry did not take is sent again, and what it did not give back is taken back again.
func TestRegistryFailsHalfway(t *testing.T) {
	ca, certs := newTestCA(t, "Test CA"), testCerts(t)
	certs.setTrust(ca.pem())
	a := newAuthNet(t, ca)
	login := loadLogin(t.TempDir())
	login.typed(loginData{Typed: loginClient{ID: "typed", Secret: "s:e&c ret"}})
	n, m := testNMOS(t)
	n.cfg.Security, n.cfg.Host = "auth", "node.example.com"
	n.cfg.Login = login.count()
	n.secure(certs, login)
	ctx, cancel := context.WithCancel(context.Background())
	n.auth.servers = []authServer{must(n.auth.load(ctx, a.issuer))}
	n.cfg.Registry = a.registry
	n.cfg.IP = "127.0.0.1"
	done := make(chan struct{})
	n.reg.wake()
	go func() { n.discover(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	all := func(want bool, what string) {
		t.Helper()
		for range 400 {
			ok := true
			a.set(func() {
				for _, r := range n.snapshot() {
					ok = ok && a.got[r.kind+"/"+r.id+"/"+r.version]
				}
				ok = ok && len(a.got) == len(n.snapshot())
			})
			if ok == want {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("%s: %v", what, a.got)
	}
	all(true, "registered")
	// The registry restarts empty and fails once in the middle of the new registration.
	posts := 0
	a.set(func() {
		a.got = map[string]bool{}
		a.fail = func(r *http.Request, _ string) bool {
			if r.Method == "POST" {
				posts++
			}
			return posts == 4
		}
	})
	n.reg.wake()
	all(true, "after a failure halfway")
	if posts < 5 {
		t.Fatal("nothing failed")
	}
	// A sender goes while the registry refuses to forget it.
	refused := 0
	a.set(func() {
		a.fail = func(r *http.Request, _ string) bool {
			if r.Method == "DELETE" {
				refused++
			}
			return r.Method == "DELETE" && refused < 3
		}
	})
	m.store.update(func(c *Config) error { c.Channels[0].TR10.Audio = false; return nil })
	n.refresh()
	all(true, "a sender that went")
	if refused < 3 {
		t.Fatal(refused)
	}
}
