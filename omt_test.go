package main

import (
	"context"
	"net"
	"slices"
	"strings"
	"testing"
)

func TestOMTInput(t *testing.T) {
	for in, want := range map[string]string{
		"omt://STUDIO (Camera 1)": "omt://STUDIO (Camera 1)",
		"OMT:// STUDIO (Cam) ":    "omt://STUDIO (Cam)",
		"omt://10.1.1.5:6400":     "omt://10.1.1.5:6400",
		"omt://studio.lan:6401/":  "omt://studio.lan:6401",
	} {
		if got, err := normalizeInput(in); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	for _, bad := range []string{"omt://", "omt://studio", "omt://studio:0", "omt://a b:6400", "omt://(x)", "omt://--source:1"} {
		if got, err := normalizeInput(bad); err == nil {
			t.Errorf("%q was accepted as %q", bad, got)
		}
	}
	list, err := omtProgram(`{"width":1920,"height":1080,"rateN":60000,"rateD":1001,"interlaced":false,"deep":true,"colour":709,"audio":true}`, "STUDIO (Cam)")
	if err != nil || len(list) != 1 {
		t.Fatal(err)
	}
	p := list[0]
	if p.Name != "Cam" || p.PixFmt != "p216le" || p.Colour != "bt709" || mapAudio(p) != "1:a:0" || !needsConvert(Channel{Convert: "never"}, p) {
		t.Errorf("%+v", p)
	}
	path, args, err := ffmpegCommand(context.Background(), "omt://10.1.1.5:6400", true, []string{omtInput})
	if err != nil || path != *omtBridgePath || !slices.Equal(args, []string{"receive", "--source", "10.1.1.5:6400", "--audio", "--", *ffmpegPath, omtInput}) {
		t.Errorf("%s %q %v", path, args, err)
	}
}

func TestOMTName(t *testing.T) {
	if n := omtFullName("studio", "Camera 1"); n != "STUDIO (Camera 1)" {
		t.Error(n)
	}
	if n := omtFullName("studio", strings.Repeat("ä", 50)); len(n) > 63 || !strings.HasSuffix(n, "ä)") {
		t.Errorf("%d %s", len(n), n)
	}
	c := Channel{Name: "Studio", Outputs: Outputs{OMT: true}}
	c.URL = omtScheme + strings.ToLower(omtName(c))
	if omtLoop(c) == nil {
		t.Error("a channel receiving its own OMT output was accepted")
	}
	c.Outputs.OMT = false
	if err := omtLoop(c); err != nil {
		t.Error(err)
	}
}

func TestFrameRate(t *testing.T) {
	for fps, want := range map[float64][2]int{25: {25, 1}, 50.0004: {50, 1}, 29.97: {30000, 1001}, 30: {30, 1}, 59.94: {60000, 1001}, 23.976: {24000, 1001}, 12.5: {12500, 1000}, 0: {25, 1}} {
		if n, d := frameRate(fps); n != want[0] || d != want[1] {
			t.Errorf("%v: %d/%d", fps, n, d)
		}
	}
}

// Several sources of one kind are offered side by side.
func TestMDNSOffers(t *testing.T) {
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	m := &mdns{conn: c, ip: net.IPv4(127, 0, 0, 1).To4(), host: "omt-x.local", offers: map[string]mdnsOffer{}, listens: map[chan dnsMessage]bool{}}
	kind := omtService + ".local"
	for i, n := range []string{"X (A)", "X (B. 2)"} {
		m.offers[offerKey(kind, n)] = mdnsOffer{kind: kind, name: n, port: 6400 + i}
	}
	client, err := net.DialUDP("udp4", nil, c.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	m.answer(dnsMessage{ID: 7, Questions: []dnsQuestion{{Name: kind, Type: dnsPTR}}}, client.LocalAddr().(*net.UDPAddr))
	b := make([]byte, dnsMax)
	n, err := client.Read(b)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := unpackDNS(b[:n])
	if err != nil {
		t.Fatal(err)
	}
	// The host alone, and the host together with one source.
	for i, q := range [][]dnsQuestion{{{Name: "omt-x.local", Type: dnsA}},
		{{Name: escapeLabel("X (A)") + "." + kind, Type: dnsSRV}, {Name: "omt-x.local", Type: dnsA}}} {
		m.answer(dnsMessage{ID: 8, Questions: q}, client.LocalAddr().(*net.UDPAddr))
		n, err := client.Read(b)
		if err != nil {
			t.Fatal(err)
		}
		if a, err := unpackDNS(b[:n]); err != nil || len(a.Records) != []int{1, 4}[i] {
			t.Errorf("%d: %+v %v", i, a.Records, err)
		}
	}
	cache := newDNSCache()
	cache.add(msg.Records)
	list, missing := cache.services(kind)
	if len(missing) > 0 || len(list) != 2 || list[0].Name != "X (A)" || list[1].Name != "X (B. 2)" || list[1].Port != 6401 {
		t.Errorf("%+v %+v", list, missing)
	}
}
