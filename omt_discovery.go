package main

// The client of OMT's discovery server, for networks without multicast DNS.
// The server is told about the own sources and tells about everybody's, each
// as a small XML text in the frames OMT uses for metadata. It enters the
// address a source's connection comes from itself.

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

const omtDiscoveryPort = "6399"

// normalizeOMTDiscovery checks the address of the discovery server, which OMT
// programs write as omt://host:port.
func normalizeOMTDiscovery(s string) (string, error) {
	s = strings.TrimSpace(s)
	if len(s) >= len(omtScheme) && strings.EqualFold(s[:len(omtScheme)], omtScheme) {
		s = s[len(omtScheme):]
	}
	if s = strings.TrimSuffix(s, "/"); s == "" {
		return "", nil
	}
	host, port := s, omtDiscoveryPort
	if h, p, err := net.SplitHostPort(s); err == nil {
		host, port = h, p
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || strings.HasPrefix(host, "-") || !hostPattern.MatchString(host) {
		return "", fmt.Errorf("%q is not the address of an OMT discovery server; enter for example 10.1.1.10 or 10.1.1.10:6399", s)
	}
	return net.JoinHostPort(host, port), nil
}

type omtAddress struct {
	XMLName   xml.Name `xml:"OMTAddress"`
	Name      string   `xml:"Name"`
	Port      int      `xml:"Port"`
	Removed   string   `xml:"Removed,omitempty"`
	Addresses []string `xml:"Addresses>IPAddress"`
}

// omtText puts a text into a frame.
func omtText(text string) []byte {
	b := make([]byte, 16, 16+len(text))
	b[0], b[1] = 1, 1 // the version, and metadata
	binary.LittleEndian.PutUint32(b[12:], uint32(len(text)))
	return append(b, text...) // without a NUL, like the original library
}

// readOMTText returns the next text, and skips frames of other kinds.
func readOMTText(r io.Reader) (string, error) {
	var head [16]byte
	for {
		if _, err := io.ReadFull(r, head[:]); err != nil {
			return "", err
		}
		size := binary.LittleEndian.Uint32(head[12:])
		if head[0] != 1 || size > 1<<16 {
			return "", errors.New("this is no OMT discovery server")
		}
		b := make([]byte, size)
		if _, err := io.ReadFull(r, b); err != nil {
			return "", err
		}
		if head[1] == 1 {
			return string(bytes.TrimRight(b, "\x00")), nil
		}
	}
}

// omtDiscovery is the connection to the discovery server.
type omtDiscovery struct {
	server string
	stop   context.CancelFunc
	wake   chan struct{}         // the own sources changed
	list   map[string]dnsService // what the server told, guarded by omtNetwork.mu
}

// useServer connects to the discovery server; empty goes back to mDNS.
func (o *omtNetwork) useServer(server string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.server != nil && o.server.server == server || o.server == nil && server == "" {
		return
	}
	if o.server != nil {
		o.server.stop()
		o.server = nil
	}
	clear(o.found)
	if server == "" {
		return
	}
	ctx, stop := context.WithCancel(context.Background())
	o.server = &omtDiscovery{server: server, stop: stop, wake: make(chan struct{}, 1), list: map[string]dnsService{}}
	go o.follow(ctx, o.server)
}

// follow keeps the connection to the server.
func (o *omtNetwork) follow(ctx context.Context, d *omtDiscovery) {
	pause := time.Second
	for ctx.Err() == nil {
		began := time.Now()
		err := o.talk(ctx, d)
		o.mu.Lock()
		clear(d.list)
		o.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		calmLog.print("OMT discovery server "+d.server, err.Error())
		if time.Since(began) > time.Minute {
			pause = time.Second
		}
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
		pause = min(2*pause, 30*time.Second)
	}
}

func (o *omtNetwork) talk(ctx context.Context, d *omtDiscovery) error {
	dialer := net.Dialer{Timeout: 5 * time.Second, KeepAlive: 15 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp4", d.server)
	if err != nil {
		return err
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	send := func(text string) error {
		conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_, err := conn.Write(omtText(text))
		return err
	}
	if err := send(`<OMTSubscribe Metadata="true" />`); err != nil {
		return err
	}
	gone := make(chan error, 1)
	go func() {
		for {
			text, err := readOMTText(conn)
			if err != nil {
				gone <- err
				return
			}
			o.heard(d, text)
		}
	}()
	sent := map[omtOffer]bool{}
	for {
		now := map[omtOffer]bool{}
		o.mu.Lock()
		for _, f := range o.offers {
			now[f] = true
		}
		o.mu.Unlock()
		tell := func(f omtOffer, removed string) error {
			text, err := xml.Marshal(omtAddress{Name: f.name, Port: f.port, Removed: removed})
			if err == nil {
				err = send(string(text))
			}
			return err
		}
		for f := range sent {
			if !now[f] {
				delete(sent, f)
				if err := tell(f, "True"); err != nil {
					return err
				}
			}
		}
		for f := range now {
			if !sent[f] {
				sent[f] = true
				if err := tell(f, ""); err != nil {
					return err
				}
			}
		}
		select {
		case <-d.wake:
		case err := <-gone:
			if errors.Is(err, io.EOF) {
				err = errors.New("the server closed the connection")
			}
			return err
		}
	}
}

// heard takes over what the server says about a source.
func (o *omtNetwork) heard(d *omtDiscovery, text string) {
	var a omtAddress
	if xml.Unmarshal([]byte(text), &a) != nil || a.Port < 1 || a.Port > 65535 || len(a.Name) > 256 || !strings.Contains(a.Name, "(") {
		return
	}
	key := strings.ToLower(a.Name)
	o.mu.Lock()
	defer o.mu.Unlock()
	if strings.EqualFold(a.Removed, "true") {
		if d.list[key].Port == a.Port { // it may have moved to another port already
			delete(d.list, key)
			delete(o.found, key)
		}
		return
	}
	for _, s := range a.Addresses {
		if ip := net.ParseIP(s); ip.To4() != nil && len(d.list) < 5000 {
			d.list[key] = dnsService{Name: a.Name, IP: ip.To4().String(), Port: a.Port}
			return
		}
	}
}
