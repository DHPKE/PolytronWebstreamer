package main

import (
	"slices"
	"strings"
	"testing"
)

// Error correction in the descriptions, both ways. The helper's part is in tools/tr10-bridge/test.c.
func TestFECDescription(t *testing.T) {
	for name, s := range sampleStreams() {
		if strings.Contains(buildSDP(s), "FECPROFILE") {
			t.Errorf("%s: correction that is off is named", name)
		}
		s.FEC = true
		text := buildSDP(s)
		l, err := parseSDP(text)
		if err != nil || !l[0].FEC || !slices.Contains(tr10StreamArgs(l[0]), "--"+s.Kind+"-fec") {
			t.Errorf("%s: %v\n%s", name, err, text)
		}
		// A pattern this server does not know: the stream itself can be received.
		if l, err = parseSDP(strings.Replace(text, "profile-a", "profile-b", 1)); err != nil || l[0].FEC {
			t.Errorf("%s: %v", name, err)
		}
		// Only one of two paths has it.
		s.Path2 = StreamPath{Group: "239.9.9.9", Source: "10.2.2.2", Port: 5004, TTL: 16, Payload: s.Payload}
		if l, err = parseSDP(strings.Replace(buildSDP(s), "FECPROFILE=profile-a", "X=y", 1)); err != nil || l[0].Path2.Group == "" || !l[0].FEC {
			t.Errorf("%s: %v %+v", name, err, l)
		}
	}
	// As in appendix B of TR-10-6.
	const text = "v=0\no=- 1 1 IN IP4 25.25.30.151\ns=A\nt=0 0\nm=video 10000 RTP/AVP 96\nc=IN IP4 239.20.0.1/128\na=rtpmap:96 raw/90000\n" +
		"a=fmtp:96 sampling=YCbCr-4:2:2; width=1920; height=1080; exactframerate=60000/1001; depth=10; TCS=SDR; colorimetry=BT709; PM=2110GPM; SSN=ST2110-20:2017; TP=2110TPN; FECPROFILE=profile-a; IPMX; measuredpixclk=1485501040; vtotal=1125; htotal=2200\n"
	if l, err := parseSDP(text); err != nil || !l[0].FEC || !l[0].TR10 {
		t.Error(err, l)
	}
}

func TestFECRates(t *testing.T) {
	hd := tr10Format{1920, 1080, 50, 1}
	for _, x := range []struct { // what the helper reports, and what the port has to carry
		o          TR10Output
		kbit, port int
	}{
		{TR10Output{Video: "jxs"}, 427505, 431308},
		{TR10Output{Video: "jxs", FEC: true}, 427645, 431308 * 17 / 16},
		{TR10Output{Video: "jxs", KeyID: "a"}, 430079, 431308},
		{TR10Output{Video: "jxs", KeyID: "a", FEC: true}, 430245, 431308 * 17 / 16},
		{TR10Output{Video: "jxs", BPP: 3, FEC: true}, 0, 323481 * 2}, // 28 packets a millisecond
	} {
		if got := tr10Expect(x.o, hd).kbit; x.kbit != 0 && got != x.kbit {
			t.Errorf("%+v: %d instead of %d kbit/s", x.o, got, x.kbit)
		}
		if got := tr10PortKbit(x.o, hd); got != x.port {
			t.Errorf("%+v: %d instead of %d kbit/s for the port", x.o, got, x.port)
		}
	}
	coded := TR10Output{Video: "h264", Mbit: 10, FEC: true}
	if tr10PortKbit(coded, hd) != 2*tr10Kbit(coded, hd) {
		t.Error("each packet of H.264 goes out twice")
	}
}

func TestFECPorts(t *testing.T) {
	list := []Channel{{ID: "a", Name: "A", TR10: TR10Output{Video: "h264", VideoGroup: "239.1.1.1:5004", Audio: true, AudioGroup: "239.1.1.1:5006"}}}
	if err := checkMulticast(list, false); err != nil {
		t.Fatal(err)
	}
	list[0].TR10.FEC = true
	if err := checkMulticast(list, false); err == nil {
		t.Error("the correction of the picture goes to the port of the sound")
	}
	list[0].TR10.AudioGroup = "239.1.1.1:5008"
	if err := checkMulticast(list, false); err != nil {
		t.Error(err)
	}
	list[0].TR10.VideoGroup = "239.1.1.1:65534"
	if err := checkMulticast(list, false); err == nil {
		t.Error("there is no port for the correction")
	}
	raw := sampleStreams()["raw"]
	n := &NMOS{senders: map[string]NMOSSender{"s": {Info: raw}}}
	if n.lastPort("s") != 65534 || n.lastPort("receiver") != 65534 {
		t.Error("without correction every even port is good")
	}
	without := n.linkOffset(NMOSReceiver{Kind: "video", Info: &raw})
	raw.FEC = true
	n.senders["s"] = NMOSSender{Info: raw}
	if n.lastPort("s") != 65533 {
		t.Error("NMOS offers a port that has no room for the correction")
	}
	if with := n.linkOffset(NMOSReceiver{Kind: "video", Info: &raw}); with != without+12_000 {
		t.Error("the delay does not count the wait for the correction", without, with)
	}
}
