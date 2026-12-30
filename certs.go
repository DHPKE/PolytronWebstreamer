package main

// Every server makes its own certificate on the first start. It encrypts the
// connection between edges and master: an edge asks for it with the server
// name linkServerName and remembers its fingerprint when it connects, so
// after pairing nobody else can pose as the master. The pairing code includes
// the fingerprint and catches a mix-up, but four digits can be guessed by a
// machine in the middle during pairing, so pairing belongs on a trusted
// network. Browsers get a certificate the person uploaded, or the own one with
// a warning when there is none.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const linkServerName = "polytron-edge-link"

type Certs struct {
	dir      string
	self     tls.Certificate
	selfPin  string
	crt, key string // files of self

	mu    sync.RWMutex
	site  *tls.Certificate // uploaded for browsers
	trust nmosTrust        // for NMOS over HTTPS
}

func (c *Certs) selfFiles() (string, string) { return c.crt, c.key }

func (c *Certs) siteFiles() (string, string) {
	return filepath.Join(c.dir, "site.crt"), filepath.Join(c.dir, "site.key")
}

func loadCerts(dataDir string) (*Certs, error) {
	c := &Certs{dir: filepath.Join(dataDir, "tls")}
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return nil, err
	}
	crt, key := filepath.Join(c.dir, "self.crt"), filepath.Join(c.dir, "self.key")
	c.crt, c.key = crt, key
	self, err := tls.LoadX509KeyPair(crt, key)
	if err != nil {
		// Every edge knows this certificate, so a damaged file must not lead to a new one.
		if spare, e := tls.LoadX509KeyPair(crt+".bak", key+".bak"); e == nil {
			log.Printf("the server's certificate cannot be read (%v); using its second copy", err)
			self, err = spare, nil
			if e := errors.Join(copyFile(key+".bak", key), copyFile(crt+".bak", crt)); e != nil {
				c.crt, c.key = crt+".bak", key+".bak"
			}
		}
	}
	if err != nil {
		certPEM, keyPEM, err := makeCert()
		if err != nil {
			return nil, err
		}
		if err := writeFile(key, keyPEM); err != nil {
			return nil, err
		}
		if err := writeFile(crt, certPEM); err != nil {
			return nil, err
		}
		if self, err = tls.X509KeyPair(certPEM, keyPEM); err != nil {
			return nil, err
		}
	}
	c.self, c.selfPin = self, certPin(self.Certificate[0])
	if spare, err := tls.LoadX509KeyPair(crt+".bak", key+".bak"); err != nil || certPin(spare.Certificate[0]) != c.selfPin {
		if err := errors.Join(copyFile(key, key+".bak"), copyFile(crt, crt+".bak")); err != nil {
			log.Printf("second copy of the certificate: %v", err)
		}
	}
	crt, key = c.siteFiles()
	if site, err := tls.LoadX509KeyPair(crt, key); err == nil {
		c.site = &site
	}
	c.loadTrust()
	return c, nil
}

func copyFile(from, to string) error {
	b, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	return writeFile(to, b)
}

func certPin(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

func makeCert() (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, nil, err
	}
	tmpl := x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: hostName()},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(30, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{hostName(), linkServerName, "localhost"},
	}
	for _, p := range networkPorts() {
		tmpl.IPAddresses = append(tmpl.IPAddresses, net.ParseIP(p.IP))
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), nil
}

// pinFor is the fingerprint of the certificate a request was received with,
// empty for plain HTTP.
func (c *Certs) pinFor(r *http.Request) string {
	if r.TLS == nil {
		return ""
	}
	cert, _ := c.get(&tls.ClientHelloInfo{ServerName: r.TLS.ServerName})
	return certPin(cert.Certificate[0])
}

// get picks the certificate for a TLS connection.
func (c *Certs) get(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if hello.ServerName != linkServerName {
		c.mu.RLock()
		site := c.site
		c.mu.RUnlock()
		if site != nil {
			return site, nil
		}
	}
	return &c.self, nil
}

type certInfo struct {
	Names   []string  `json:"names"`
	Expires time.Time `json:"expires"`
}

func (c *Certs) siteInfo() *certInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.site == nil || c.site.Leaf == nil {
		return nil
	}
	l := c.site.Leaf
	names := append([]string{}, l.DNSNames...)
	for _, ip := range l.IPAddresses {
		names = append(names, ip.String())
	}
	if len(names) == 0 {
		names = []string{l.Subject.CommonName}
	}
	return &certInfo{names, l.NotAfter}
}

// setSite checks and stores a certificate for browsers.
func (c *Certs) setSite(certPEM, keyPEM string) error {
	certPEM, keyPEM = strings.TrimSpace(certPEM)+"\n", strings.TrimSpace(keyPEM)+"\n"
	pair, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil {
		return errors.New("the certificate and the key do not fit together or are not PEM files")
	}
	if time.Now().After(pair.Leaf.NotAfter) {
		return errors.New("this certificate has expired")
	}
	crt, key := c.siteFiles()
	if err := writeFile(key, []byte(keyPEM)); err != nil {
		return err
	}
	if err := writeFile(crt, []byte(certPEM)); err != nil {
		return err
	}
	c.mu.Lock()
	c.site = &pair
	c.mu.Unlock()
	return nil
}

func (c *Certs) removeSite() error {
	crt, key := c.siteFiles()
	for _, f := range []string{crt, key} {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	c.mu.Lock()
	c.site = nil
	c.mu.Unlock()
	return nil
}

var errCertChanged = errors.New("the master's certificate has changed, connect this edge again")

// linkTLS trusts only the master certificate with the given fingerprint. With
// an empty pin it trusts any and reports the fingerprint it saw.
func linkTLS(pin string, saw *string) *tls.Config {
	return &tls.Config{
		ServerName:         linkServerName,
		InsecureSkipVerify: true, // checked below against the pin instead
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errCertChanged
			}
			got := certPin(raw[0])
			if saw != nil {
				*saw = got
			}
			if pin != "" && got != pin {
				return errCertChanged
			}
			return nil
		},
	}
}
