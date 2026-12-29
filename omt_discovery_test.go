package main

import (
	"context"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

func TestNormalizeOMTDiscovery(t *testing.T) {
	for in, want := range map[string]string{"": "", " 10.1.1.10 ": "10.1.1.10:6399", "OMT://omt.lan:7000/": "omt.lan:7000"} {
		if got, err := normalizeOMTDiscovery(in); err != nil || got != want {
			t.Errorf("%q: got %q %v, want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"http://10.1.1.10", "10.1.1.10:99999", "a b", "-x", "10.1.1.10,10.1.1.11"} {
		if got, err := normalizeOMTDiscovery(bad); err == nil {
			t.Errorf("%q must be refused, not %q", bad, got)
		}
	}
}

func newOMTNetwork() *omtNetwork {
	return &omtNetwork{ports: map[string]*omtPort{}, offers: map[string]omtOffer{}, found: map[string]omtSource{}}
}

func TestOMTDiscoveryServer(t *testing.T) {
	addr := os.Getenv("OMT_DISCOVERY") // the original server, when one runs
	heard := make(chan string, 100)
	if addr == "" {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		addr = l.Addr().String()
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				go func() {
					c.Write(append(append([]byte{1, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 3, 0, 0, 0}, 9, 9, 9), omtText("<OMTAddress><Name>OTHER (Cam)</Name><Port>6401</Port><Addresses><IPAddress>::ffff:10.0.0.7</IPAddress></Addresses></OMTAddress>")...))
					for {
						s, err := readOMTText(c)
						if err != nil {
							return
						}
						heard <- s
						if strings.HasPrefix(s, "<OMTAddress>") { // everybody hears it, with the address
							c.Write(omtText(strings.Replace(s, "<Addresses></Addresses>", "<Addresses><IPAddress>127.0.0.1</IPAddress></Addresses>", 1)))
						}
					}
				}()
			}
		}()
	}
	a, b := newOMTNetwork(), newOMTNetwork()
	defer a.useServer("")
	defer b.useServer("")
	a.useServer(addr)
	b.useServer(addr)
	names := func(o *omtNetwork) string {
		var l []string
		for _, s := range o.browse(context.Background(), 0) {
			l = append(l, s.Name+"="+s.addr())
		}
		return strings.Join(l, ",")
	}
	a.set("1", "HOST (A & <B>)", 6400)
	own := "HOST (A & <B>)=127.0.0.1:6400"
	waitFor(t, "the own source: "+names(a), func() bool { return strings.Contains(names(a), own) })
	if os.Getenv("OMT_DISCOVERY") != "" {
		waitFor(t, "the source at another client", func() bool { return strings.Contains(names(b), own) })
	} else if !strings.Contains(names(a), "OTHER (Cam)=10.0.0.7:6401") {
		t.Error("a source of somebody else is missing:", names(a))
	} else if s := <-heard; s != `<OMTSubscribe Metadata="true" />` {
		t.Error("first text:", s)
	}
	if got, err := a.resolve(context.Background(), "host (a & <b>)"); err != nil || got != "127.0.0.1:6400" {
		t.Error("resolve:", got, err)
	}
	a.set("1", "HOST (A & <B>)", 6410)
	waitFor(t, "the new port", func() bool { return strings.Contains(names(a), ":6410") && !strings.Contains(names(a), ":6400") })
	a.set("1", "", 0)
	waitFor(t, "the end", func() bool { return !strings.Contains(names(a), "HOST") && !strings.Contains(names(b), "HOST") })
	if len(a.ports) > 0 {
		t.Error("mDNS runs beside the server")
	}
	a.set("2", "HOST (Bye)", 6402)
	waitFor(t, "a source before the client goes", func() bool { return strings.Contains(names(a), "Bye") })
	if os.Getenv("OMT_DISCOVERY") != "" {
		waitFor(t, "it at the other client", func() bool { return strings.Contains(names(b), "Bye") })
		a.useServer("")
		waitFor(t, "its end with the connection", func() bool { return !strings.Contains(names(b), "Bye") })
	}
	time.Sleep(10 * time.Millisecond)
}
