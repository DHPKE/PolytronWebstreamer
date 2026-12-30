package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// testCA signs certificates for the tests.
type testCA struct {
	cert *x509.Certificate
	key  *rsa.PrivateKey
}

func newTestCA(t *testing.T, name string) *testCA {
	t.Helper()
	key := must(rsa.GenerateKey(rand.Reader, 2048))
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der := must(x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key))
	return &testCA{must(x509.ParseCertificate(der)), key}
}

func (a *testCA) pem() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: a.cert.Raw}))
}

func (a *testCA) sign(key crypto.Signer, until time.Duration, names ...string) (certPEM, keyPEM string) {
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
		NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: time.Now().Add(until), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der := must(x509.CreateCertificate(rand.Reader, tmpl, a.cert, key.Public(), a.key))
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: must(x509.MarshalPKCS8PrivateKey(key))}))
}

func testCerts(t *testing.T) *Certs {
	t.Helper()
	return must(loadCerts(t.TempDir()))
}

var testKey = must(rsa.GenerateKey(rand.Reader, 2048))

func TestNMOSCertificate(t *testing.T) {
	ca, c := newTestCA(t, "Test CA"), testCerts(t)
	fits := func(want string) {
		t.Helper()
		_, err := c.nmosCertificate("node.example.com")
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("got %v, want %q", err, want)
		}
	}
	fits("upload one") // the own certificate is never shown to controllers
	for _, x := range []struct {
		key   crypto.Signer
		names []string
		until time.Duration
		want  string
	}{
		{testKey, []string{"node.example.com"}, time.Hour, ""},
		{testKey, []string{"*.example.com"}, time.Hour, ""},
		{testKey, []string{"other.example.com"}, time.Hour, "not for node.example.com"},
		{must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader)), []string{"node.example.com"}, time.Hour, "RSA"},
		{must(rsa.GenerateKey(rand.Reader, 1024)), []string{"node.example.com"}, time.Hour, "2048"},
		{testKey, []string{"node.example.com"}, -time.Hour, "expired"},
	} {
		cert, key := ca.sign(x.key, x.until, x.names...)
		if x.until < 0 {
			pair := must(tls.X509KeyPair([]byte(cert), []byte(key)))
			c.site = &pair // it expired after it was uploaded
		} else if err := c.setSite(cert, key); err != nil {
			t.Fatal(err)
		}
		fits(x.want)
	}
}

func TestNMOSTrust(t *testing.T) {
	ca, c := newTestCA(t, "Test CA"), testCerts(t)
	cert, key := ca.sign(testKey, time.Hour, "node.example.com")
	for _, bad := range []string{"", "x", cert, ca.pem() + key} {
		if c.setTrust(bad) == nil {
			t.Fatalf("installed as a root: %.40s", bad)
		}
	}
	if c.nmosTrust().pool == nil || (&Certs{}).nmosTrust().pool == nil {
		t.Fatal("without an installed root the public ones would be trusted")
	}
	if err := c.setTrust(ca.pem()); err != nil {
		t.Fatal(err)
	}
	pin := c.nmosTrust().pin
	if again := must(loadCerts(strings.TrimSuffix(c.dir, "/tls"))).nmosTrust(); again.pin != pin || pin == "" || again.info.Names[0] != "Test CA" {
		t.Fatalf("after a restart: %+v", again)
	}
	if c.removeTrust() != nil || c.nmosTrust().pin != "" {
		t.Fatal("the root is still there")
	}
}

// A file with the old and the new root goes on working when the old one ends.
func TestTrustRotation(t *testing.T) {
	c := testCerts(t)
	old := func() string {
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Old CA"}, NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: time.Now().Add(-time.Hour), IsCA: true, BasicConstraintsValid: true}
		return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: must(x509.CreateCertificate(rand.Reader, tmpl, tmpl, &testKey.PublicKey, testKey))}))
	}()
	if c.setTrust(old) == nil {
		t.Error("an expired root was installed")
	}
	ca := newTestCA(t, "New CA")
	for _, both := range []string{old + ca.pem(), ca.pem() + old} {
		if err := c.setTrust(both); err != nil {
			t.Fatal(err)
		}
		if again := must(loadCerts(strings.TrimSuffix(c.dir, "/tls"))).nmosTrust(); again.pin == "" || len(again.view().Names) != 2 || !again.view().Expires.Equal(ca.cert.NotAfter) {
			t.Errorf("%+v", again.info)
		}
	}
	writeFile(c.trustFile(), []byte(old))
	if again := must(loadCerts(strings.TrimSuffix(c.dir, "/tls"))).nmosTrust(); again.view() == nil || again.view().Expires.After(time.Now()) {
		t.Error("an expired root is not shown any more")
	}
}

// Without its certificate a node ends, and comes back with a new one.
func TestNodeNeedsCertificate(t *testing.T) {
	_, m := testNMOS(t)
	ready := tr10Ready
	tr10Ready = true
	defer func() { tr10Ready = ready }()
	port := must(net.Listen("tcp", "127.0.0.1:0"))
	m.store.cfg.MulticastIP = "127.0.0.1"
	m.store.cfg.TR10 = TR10Config{Enabled: true, Security: "tls", Host: "node.example.com", Registry: "127.0.0.1:1", Port: port.Addr().(*net.TCPAddr).Port}
	port.Close()
	ca, certs := newTestCA(t, "Test CA"), testCerts(t)
	s := newNMOSService(m, certs, loadLogin(t.TempDir()))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	runs := func(want bool) {
		t.Helper()
		for range 200 {
			if n, problem := s.current(); (n != nil) == want && (want || problem != "") {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		n, problem := s.current()
		t.Fatal(n != nil, problem)
	}
	runs(false)
	for range 2 {
		if err := certs.setSite(ca.sign(testKey, time.Hour, "node.example.com")); err != nil {
			t.Fatal(err)
		}
		s.look()
		runs(true)
		certs.removeSite()
		s.look()
		runs(false)
	}
}

func TestSecuritySettings(t *testing.T) {
	for _, x := range []struct {
		security, host string
		ok             bool
	}{{"", "", true}, {"tls", "Node.Example.com.", true}, {"tls", "", false}, {"tls", "192.0.2.1", false}, {"tls", "a b", false}, {"on", "node.example.com", false}} {
		if u := (TR10Config{Security: x.security, Host: x.host, Issuer: "nonsense"}); x.security != "on" && (u.check() != nil || u.Issuer != "") {
			t.Errorf("not in use, but it stops other changes: %+v", u)
		}
		c := TR10Config{Enabled: true, Security: x.security, Host: x.host}
		if err := c.check(); (err == nil) != x.ok {
			t.Errorf("%+v: %v", x, err)
		} else if x.ok && x.host != "" && c.Host != "node.example.com" {
			t.Error(c.Host)
		}
	}
}

// secureNode is a node that runs over HTTPS on 127.0.0.1.
func secureNode(t *testing.T, change func(*NMOSConfig)) (*NMOS, *testCA, *http.Client) {
	t.Helper()
	n, _ := testNMOS(t)
	ca, certs := newTestCA(t, "Test CA"), testCerts(t)
	if err := certs.setTrust(ca.pem()); err != nil {
		t.Fatal(err)
	}
	if err := certs.setSite(ca.sign(testKey, time.Hour, "node.example.com")); err != nil {
		t.Fatal(err)
	}
	l := must(net.Listen("tcp", "127.0.0.1:0"))
	cfg := n.cfg
	cfg.IP, cfg.Port, cfg.Security, cfg.Host, cfg.Browse, cfg.Registry = "127.0.0.1", l.Addr().(*net.TCPAddr).Port, "tls", "node.example.com", "dns", "127.0.0.1:1"
	l.Close()
	if change != nil {
		change(&cfg)
	}
	n = newNMOS(cfg, n.backend, nil)
	n.secure(certs, loadLogin(t.TempDir()))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- n.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	web := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "node.example.com"},
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", l.Addr().String())
		}, DisableKeepAlives: true}}
	for range 100 {
		if c, err := net.Dial("tcp", l.Addr().String()); err == nil {
			c.Close()
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return n, ca, web
}

func TestNMOSOverHTTPS(t *testing.T) {
	n, ca, web := secureNode(t, nil)
	res, err := web.Get(n.base() + nmosNode + "/self")
	if err != nil {
		t.Fatal(err)
	}
	var self struct {
		Href string
		API  struct {
			Endpoints []struct {
				Host, Protocol string
				Authorization  bool
			}
		}
	}
	b, _ := io.ReadAll(res.Body)
	json.Unmarshal(b, &self)
	if e := self.API.Endpoints[0]; !strings.HasPrefix(self.Href, "https://node.example.com:") || e.Host != "node.example.com" || e.Protocol != "https" || e.Authorization {
		t.Fatalf("%s", b)
	}
	if bytes.Contains(b, []byte("http://")) {
		t.Fatalf("an address without encryption: %s", b)
	}
	addr := strings.TrimPrefix(n.base(), "https://node.example.com")
	if res, err := http.Get("http://127.0.0.1" + addr + "/x-nmos/node/v1.3/self"); err == nil && res.StatusCode != http.StatusBadRequest {
		t.Fatal("it answers without encryption: ", res.Status)
	}
	// Old versions and other ciphers are refused, the one every device knows works.
	dial := func(c *tls.Config) error {
		c.InsecureSkipVerify = true
		x, err := tls.Dial("tcp", "127.0.0.1"+addr, c)
		if err == nil {
			x.Close()
		}
		return err
	}
	if dial(&tls.Config{MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11}) == nil {
		t.Error("TLS 1.1 is accepted")
	}
	if dial(&tls.Config{MaxVersion: tls.VersionTLS12, CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA}}) == nil {
		t.Error("an old cipher is accepted")
	}
	if err := dial(&tls.Config{MaxVersion: tls.VersionTLS12, CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256}}); err != nil {
		t.Error(err)
	}
	// A renewed certificate is used at once, and without one nobody gets through.
	if err := n.certs.setSite(ca.sign(testKey, 30*time.Minute, "node.example.com")); err != nil {
		t.Fatal(err)
	}
	if res, err := web.Get(n.base() + "/"); err != nil || time.Until(res.TLS.PeerCertificates[0].NotAfter) > 31*time.Minute {
		t.Error("the renewed certificate is not in use", err)
	}
	n.certs.removeSite()
	if _, err := web.Get(n.base() + "/"); err == nil {
		t.Error("it answers without its certificate")
	}
}

// A registry is only used when its certificate comes from the installed root.
func TestRegistryOverHTTPS(t *testing.T) {
	n, _ := testNMOS(t)
	ca, certs := newTestCA(t, "Test CA"), testCerts(t)
	cert, key := ca.sign(testKey, time.Hour, "registry.local")
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusCreated) }))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{must(tls.X509KeyPair([]byte(cert), []byte(key)))}}
	srv.StartTLS()
	defer srv.Close()
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	try := func(host, want string) {
		t.Helper()
		n.cfg.Security = "tls"
		n.secure(certs, nil)
		n.names.note("registry.local", "127.0.0.1")
		c := &client{n: n, base: n.proto() + "://" + net.JoinHostPort(host, port)}
		code := c.health(context.Background())
		if why := n.why(c.failed); want == "" && code != http.StatusCreated || want != "" && (code != 0 || !strings.Contains(why, want)) {
			t.Fatalf("%s: %d %q %v", host, code, why, c.failed)
		}
	}
	try("registry.local", "install the root")
	certs.setTrust(newTestCA(t, "Other CA").pem())
	try("registry.local", "not signed by")
	certs.setTrust(ca.pem())
	try("registry.local", "")
	try("127.0.0.1", "another name")
	plain := httptest.NewServer(http.NotFoundHandler())
	defer plain.Close()
	_, port, _ = net.SplitHostPort(plain.Listener.Addr().String())
	try("127.0.0.1", "does not use HTTPS")
}

func TestFindOverHTTPS(t *testing.T) {
	n, _ := testNMOS(t)
	pick := func(security string) []string {
		n.cfg.Security = security
		n.look = &lookout{first: make(chan struct{}), dns: []dnsService{
			{Host: "plain.example.com", IP: "192.0.2.9", Port: 80, TXT: map[string]string{"pri": "1", "api_ver": "v1.3", "api_proto": "http", "api_auth": "false"}},
			{Host: "safe.local", IP: "192.0.2.8", Port: 443, TXT: map[string]string{"pri": "2", "api_ver": "v1.2,v1.3", "api_proto": "https", "api_auth": "false"}}}}
		close(n.look.first)
		return n.find(context.Background(), nmosRegister)
	}
	if l := pick(""); len(l) != 1 || l[0] != "192.0.2.9:80" {
		t.Error(l)
	}
	if l := pick("tls"); len(l) != 1 || l[0] != "safe.local:443" || n.names.resolve(l[0]) != "192.0.2.8:443" {
		t.Error(l)
	}
	if n.names.resolve("plain.example.com:80") != "plain.example.com:80" {
		t.Error("only .local names are resolved here")
	}
}
