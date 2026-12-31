package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTooManyConnections(t *testing.T) {
	ip := ""
	for _, p := range networkPorts() {
		ip = p.IP
	}
	if ip == "" {
		t.Skip("needs a network port")
	}
	inner, err := net.Listen("tcp", ip+":0")
	if err != nil {
		t.Skip(err)
	}
	l := newFairListener(inner)
	l.most = 3
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "yes") })}
	go srv.Serve(l)
	defer srv.Close()
	ask := func() (net.Conn, error) {
		c, err := net.Dial("tcp", inner.Addr().String())
		if err != nil {
			return nil, err
		}
		c.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprint(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		_, err = bufio.NewReader(c).ReadString('\n')
		return c, err
	}
	var open []net.Conn
	for range 3 {
		c, err := ask()
		if err != nil {
			t.Fatal(err)
		}
		open = append(open, c)
	}
	if _, err := ask(); err == nil {
		t.Fatal("a fourth connection was accepted")
	}
	open[0].Close()
	for end := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := ask(); err == nil {
			break
		} else if time.Now().After(end) {
			t.Fatal("the place of a closed connection stays taken")
		}
	}
}

func TestStuckProgramIsLeftBehind(t *testing.T) {
	old := stuckAfter
	stuckAfter = 50 * time.Millisecond
	defer func() { stuckAfter = old }()
	ctx, cancel := context.WithCancel(context.Background())
	hang := make(chan struct{})
	defer close(hang)
	time.AfterFunc(20*time.Millisecond, cancel)
	if err := waitAtMost(ctx, func() error { <-hang; return nil }); err != errStuck {
		t.Error(err)
	}
	other := errors.New("x")
	if err := waitAtMost(context.Background(), func() error { return other }); err != other {
		t.Error(err)
	}
}

// A disk that cannot be written must not stop what the server learns by itself, nor its start.
func TestUnwritableDisk(t *testing.T) {
	dir := t.TempDir()
	s, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.update(func(c *Config) error { c.Role = "edge"; c.InputIP = "192.0.2.1"; return nil }); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"config.json.tmp", "config.json.bak.tmp"} { // so no file can be written, not even by root
		if err := os.Mkdir(filepath.Join(dir, f), 0o700); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(dir, f, "x"), nil, 0o600)
	}
	change := func(c *Config) error { c.InputIP = "192.0.2.2"; return nil }
	if err := s.update(change); err == nil || s.get().InputIP != "192.0.2.1" {
		t.Error("what somebody changes must fail when it cannot be kept:", err)
	}
	if err := s.learned(change); err != nil || s.get().InputIP != "192.0.2.2" {
		t.Error("a new address got lost:", err)
	}
	os.WriteFile(filepath.Join(dir, "config.json"), []byte("{"), 0o600)
	for range 2 {
		if s, err = openStore(dir); err != nil || s.get().Role != "edge" {
			t.Fatal("no start with the copy:", err)
		}
	}
}

func TestDNSCacheLimit(t *testing.T) {
	c := newDNSCache()
	for i := range 20000 {
		c.add([]dnsRecord{{Name: fmt.Sprintf("n%d.local", i), Type: dnsPTR, TTL: 10, Target: "x"}, {Name: "_a._tcp.local", Type: dnsPTR, TTL: 10, Target: fmt.Sprintf("t%d", i%4000)}})
	}
	if len(c.ptr) > 5001 || len(c.ptr["_a._tcp.local"]) > 2000 {
		t.Error(len(c.ptr), len(c.ptr["_a._tcp.local"]))
	}
}
