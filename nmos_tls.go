package main

// NMOS over HTTPS (AMWA BCP-003-01), when it is switched on in the settings.
// Controllers get the certificate that was uploaded for this server, never the
// own one, and there is no way back to plain HTTP: without a certificate that
// fits, NMOS does not start. This server in turn trusts only the installed
// root certificate, not the public ones, so nobody can pose as the registry
// with a certificate anybody can get.

import (
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// checkSecurity looks at the settings for HTTPS.
func (t *TR10Config) checkSecurity() error {
	t.Host, t.Issuer = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(t.Host), ".")), strings.TrimSpace(t.Issuer)
	if t.Security != "" && t.Security != "tls" && t.Security != "auth" {
		return errors.New("unknown protection for NMOS")
	}
	// What is not in use, and perhaps not even shown, must not stop other
	// changes. It is checked when it is needed.
	badHost, badIssuer := t.Host != "" && (!hostPattern.MatchString(t.Host) || net.ParseIP(t.Host) != nil), t.Issuer != "" && issuerURL(t.Issuer) != nil
	uses := t.Enabled && t.Security != ""
	switch {
	case uses && badHost:
		return errors.New("enter the name of this server for NMOS over HTTPS, not an address, such as streamer.example.com")
	case uses && t.Host == "":
		return errors.New("NMOS over HTTPS needs the name of this server that its certificate is for, such as streamer.example.com")
	case uses && t.Security == "auth" && badIssuer:
		return issuerURL(t.Issuer)
	}
	if badHost {
		t.Host = ""
	}
	if badIssuer {
		t.Issuer = ""
	}
	return nil
}

// nmosCertificate gives the uploaded certificate when NMOS controllers can use it.
func (c *Certs) nmosCertificate(host string) (*tls.Certificate, error) {
	c.mu.RLock()
	site := c.site
	c.mu.RUnlock()
	if site == nil || site.Leaf == nil {
		return nil, errors.New("NMOS over HTTPS needs a certificate for this server: upload one under HTTPS certificate")
	}
	// The cipher every NMOS device must know works with RSA keys only.
	if k, ok := site.Leaf.PublicKey.(*rsa.PublicKey); !ok || k.N.BitLen() < 2048 {
		return nil, errors.New("NMOS over HTTPS needs a certificate with an RSA key of at least 2048 bits, the uploaded one has another key")
	}
	if site.Leaf.VerifyHostname(host) != nil {
		return nil, fmt.Errorf("the uploaded certificate is not for %s, the name set for NMOS", host)
	}
	if now := time.Now(); now.After(site.Leaf.NotAfter) {
		return nil, errors.New("the uploaded certificate has expired, NMOS over HTTPS needs a new one")
	} else if now.Before(site.Leaf.NotBefore) {
		return nil, errors.New("the uploaded certificate is not valid yet, or the clock of this server is wrong")
	}
	return site, nil
}

// ---- the root certificate ----

// nmosTrust is what this server trusts as a client. An empty pool trusts nobody.
type nmosTrust struct {
	pool *x509.CertPool
	pin  string // changes with the content, empty: none installed
	info *certInfo
	ends []time.Time
}

// view gives the end of the first certificate that is still valid, or of the
// last one when they all ended.
func (t nmosTrust) view() *certInfo {
	if t.info == nil {
		return nil
	}
	i, now := certInfo{Names: t.info.Names}, time.Now()
	for _, e := range t.ends {
		if valid, had := e.After(now), i.Expires.After(now); i.Expires.IsZero() || valid && (!had || e.Before(i.Expires)) || !valid && !had && e.After(i.Expires) {
			i.Expires = e
		}
	}
	return &i
}

// readTrust reads root certificates. Expired ones stay beside others: a file
// with the old and the new root must go on working when the old one ends.
func readTrust(b []byte) (nmosTrust, error) {
	none := nmosTrust{pool: x509.NewCertPool()}
	t := nmosTrust{pool: x509.NewCertPool(), info: &certInfo{Names: []string{}}}
	for rest := b; ; {
		var p *pem.Block
		if p, rest = pem.Decode(rest); p == nil {
			break
		}
		if strings.Contains(p.Type, "PRIVATE KEY") {
			return none, errors.New("this file contains a private key; choose only the root certificate")
		}
		if p.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(p.Bytes)
		if err != nil || !c.IsCA {
			return none, errors.New("this is not a root certificate")
		}
		t.pool.AddCert(c)
		t.info.Names = append(t.info.Names, cmpName(c))
		t.ends = append(t.ends, c.NotAfter)
	}
	if len(t.info.Names) == 0 {
		return none, errors.New("this is not a certificate in a PEM file")
	}
	sum := sha256.Sum256(b)
	t.pin = hex.EncodeToString(sum[:])
	return t, nil
}

func cmpName(c *x509.Certificate) string {
	if c.Subject.CommonName != "" {
		return c.Subject.CommonName
	}
	return c.Subject.String()
}

func (c *Certs) trustFile() string { return filepath.Join(c.dir, "nmos-ca.pem") }

// loadTrust reads the installed root certificate. An expired one stays
// installed: the connections then fail and say why.
func (c *Certs) loadTrust() {
	c.trust = nmosTrust{pool: x509.NewCertPool()}
	b, err := os.ReadFile(c.trustFile())
	if err != nil {
		return
	}
	if t, err := readTrust(b); err == nil {
		c.trust = t
	} else {
		calmLog.print("NMOS", "root certificate: "+err.Error())
	}
}

func (c *Certs) nmosTrust() nmosTrust {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.trust.pool == nil { // without a pool Go would trust the public ones
		return nmosTrust{pool: x509.NewCertPool()}
	}
	return c.trust
}

func (c *Certs) setTrust(text string) error {
	b := []byte(strings.TrimSpace(text) + "\n")
	t, err := readTrust(b)
	if err != nil {
		return err
	}
	if time.Now().After(t.view().Expires) {
		return errors.New("this root certificate has expired")
	}
	if err := writeFile(c.trustFile(), b); err != nil {
		return err
	}
	c.mu.Lock()
	c.trust = t
	c.mu.Unlock()
	return nil
}

func (c *Certs) removeTrust() error {
	if err := os.Remove(c.trustFile()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	c.mu.Lock()
	c.trust = nmosTrust{pool: x509.NewCertPool()}
	c.mu.Unlock()
	return nil
}

func (s *Server) uploadTrust(w http.ResponseWriter, r *http.Request) {
	var q struct{ Certificate string }
	if !read(w, r, &q) {
		return
	}
	if err := s.certs.setTrust(q.Certificate); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	s.nmos.look()
	reply(w, true)
}

func (s *Server) removeTrust(w http.ResponseWriter, _ *http.Request) {
	if err := s.certs.removeTrust(); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	s.nmos.look()
	reply(w, true)
}

// ---- the node ----

func (n *NMOS) secured() bool { return n.cfg.Security != "" }

func (n *NMOS) proto() string {
	if n.secured() {
		return "https"
	}
	return "http"
}

// host is where others reach this node.
func (n *NMOS) host() string {
	if n.secured() {
		return n.cfg.Host
	}
	return n.cfg.IP
}

func (n *NMOS) serverTLS() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256},
		// Asked for every connection, so a renewed certificate needs no restart
		// and an expired one ends the service.
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return n.certs.nmosCertificate(n.cfg.Host) },
	}
}

// secure prepares a node for HTTPS, and for signing in when that is on.
func (n *NMOS) secure(c *Certs, l *nmosLogin) {
	if n.asks() {
		n.auth = newNMOSAuth(n)
		n.ticket = &nmosTicket{n: n, login: l}
	}
	n.certs = c
	d := net.Dialer{Timeout: 3 * time.Second}
	n.web = &http.Client{Timeout: nmosClient.Timeout, CheckRedirect: nmosClient.CheckRedirect, Transport: &http.Transport{
		TLSClientConfig:     &tls.Config{RootCAs: c.nmosTrust().pool, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 3 * time.Second, IdleConnTimeout: time.Minute, MaxIdleConns: 20,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return d.DialContext(ctx, network, n.names.resolve(addr))
		},
	}}
}

// localNames are the addresses of names found over mDNS. Others are asked from
// the DNS server as usual.
type localNames struct {
	mu sync.Mutex
	ip map[string]string
}

func (l *localNames) note(host, ip string) {
	if !strings.HasSuffix(host, ".local") {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ip == nil || len(l.ip) > 1000 {
		l.ip = map[string]string{}
	}
	l.ip[host] = ip
}

func (l *localNames) resolve(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if ip := l.ip[strings.ToLower(host)]; ip != "" {
		return net.JoinHostPort(ip, port)
	}
	return addr
}

// asks tells whether requests need a sign-in.
func (n *NMOS) asks() bool { return n.cfg.Security == "auth" }

// at is how a found service is addressed: over HTTPS by its name, which its
// certificate is for.
func (n *NMOS) at(s dnsService) string {
	if !n.secured() || s.Host == "" {
		return s.addr()
	}
	n.names.note(s.Host, s.IP)
	return net.JoinHostPort(s.Host, fmt.Sprint(s.Port))
}

// why explains a failed connection when the reason is the encryption.
func (n *NMOS) why(err error) string {
	var unknown x509.UnknownAuthorityError
	var name x509.HostnameError
	var invalid x509.CertificateInvalidError
	switch {
	case err == nil || !n.secured():
		return ""
	case errors.As(err, &unknown) && n.certs.nmosTrust().pin == "":
		return "its certificate cannot be checked, install the root certificate of the network"
	case errors.As(err, &unknown):
		return "its certificate is not signed by the installed root certificate"
	case errors.As(err, &name):
		return "its certificate is for another name"
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return "its certificate has expired or is not valid yet"
	case errors.As(err, &invalid):
		return "its certificate is not valid"
	case errors.Is(err, http.ErrSchemeMismatch):
		return "it does not use HTTPS"
	}
	return ""
}
