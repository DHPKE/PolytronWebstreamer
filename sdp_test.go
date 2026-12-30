package main

import (
	"reflect"
	"strings"
	"testing"
)

func sampleStreams() map[string]StreamInfo {
	video := StreamInfo{Kind: "video", Name: "Studio 1", Origin: "10.1.1.60", Source: "10.1.1.60", Group: "239.1.1.60", Port: 5004, TTL: 16,
		Width: 1920, Height: 1080, RateN: 60, RateD: 1, Sampling: "YCbCr-4:2:2", Depth: 10, Colorimetry: "BT709", TCS: "SDR", Range: "NARROW",
		RefClk: "localmac=00-20-FC-32-2F-40", MediaClk: "direct=0", TR10: true, Payload: 96, SessionID: 7, SessionVersion: 9}
	jxs, raw, h264, h265 := video, video, video, video
	jxs.Codec, jxs.Profile, jxs.Level, jxs.Sublevel, jxs.BitrateKbit = "jxs", "High444.12", "2k-1", "Sublev4bpp", 520000
	raw.Codec, raw.RateN, raw.RateD, raw.Interlaced = "raw", 30000, 1001, true
	h264.Codec, h264.Sampling, h264.Depth, h264.ProfileLevelID, h264.Sprop, h264.BitrateKbit = "h264", "YCbCr-4:2:0", 8, "640C2A", "Z2QAKg==,aO48gA==", 12500
	h264.Profile, h264.Level = "HighConstrained", "4.2"
	h265.Codec, h265.SpropVPS, h265.SpropSPS, h265.SpropPPS, h265.BitrateKbit = "h265", "QAE=", "QgE=", "RAE=", 9000
	h265.ProfileID, h265.LevelID, h265.Compat, h265.Constraints, h265.Profile, h265.Level = 1, 123, "60000000", "900000000000", "Main", "Main-4.1"
	audio := StreamInfo{Kind: "audio", Codec: "L24", Name: "Studio 1", Origin: "10.1.1.60", Source: "10.1.1.60", Group: "239.2.1.60", Port: 5004, TTL: 16,
		Channels: 2, Rate: 48000, PtimeUS: 1000, RefClk: "ptp=IEEE1588-2008:EC-46-70-FF-FE-10-FF-B0:127", MediaClk: "direct=0", TR10: true, Payload: 97, SessionID: 7, SessionVersion: 9}
	short := audio
	short.PtimeUS, short.Channels, short.Codec = 125, 8, "L16"
	data := StreamInfo{Kind: "data", Codec: "smpte291", Name: "Studio 1", Origin: "10.1.1.60", Source: "10.1.1.60", Group: "239.3.1.60", Port: 5004, TTL: 16,
		RateN: 60000, RateD: 1001, RefClk: "localmac=00-20-FC-32-2F-40", MediaClk: "direct=0", TR10: true, Payload: 98, SessionID: 7, SessionVersion: 9}
	return map[string]StreamInfo{"data": data, "jxs": jxs, "raw": raw, "h264": h264, "h265": h265, "audio": audio, "short": short}
}

func TestSDPRoundTrip(t *testing.T) {
	for name, s := range sampleStreams() {
		text := buildSDP(s)
		got, err := parseSDP(text)
		if err != nil || len(got) != 1 {
			t.Fatalf("%s: %v\n%s", name, err, text)
		}
		if !reflect.DeepEqual(got[0], s) {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got[0], s)
		}
	}
}

func TestSDPText(t *testing.T) {
	l := sampleStreams()
	for name, want := range map[string][]string{
		"jxs": {"m=video 5004 RTP/AVP 96\r\n", "c=IN IP4 239.1.1.60/16\r\n", "b=AS:520000\r\n", "a=source-filter: incl IN IP4 239.1.1.60 10.1.1.60\r\n", "a=rtpmap:96 jxsv/90000\r\n",
			"packetmode=0", "profile=High444.12", "sublevel=Sublev4bpp", "exactframerate=60;", "TP=2110TPW; IPMX; measuredpixclk=124416000; vtotal=1080; htotal=1920\r\n", "a=mediaclk:direct=0\r\n"},
		"raw":   {"exactframerate=30000/1001;", "interlace;", "PM=2110GPM", "SSN=ST2110-20:2017"},
		"h264":  {"b=AS:12500\r\n", "a=rtpmap:96 H264/90000", "packetization-mode=1; profile-level-id=640C2A;", "TP=2110TPW; IPMX;"},
		"h265":  {"a=rtpmap:96 H265/90000", "profile-id=1; level-id=123; interop-constraints=900000000000; profile-compatibility-indicator=60000000; tx-mode=SRST;"},
		"audio": {"a=rtpmap:97 L24/48000/2\r\n", "a=fmtp:97 channel-order=SMPTE2110.(ST); IPMX; measuredsamplerate=48000\r\n", "a=ptime:1\r\n"},
		"short": {"channel-order=SMPTE2110.(U08)", "a=ptime:0.12\r\n"},
	} {
		text := buildSDP(l[name])
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("%s: %q is missing in\n%s", name, w, text)
			}
		}
	}
	if strings.Contains(buildSDP(l["raw"]), "b=AS") {
		t.Error("an uncompressed stream has no b= line")
	}
}

// Examples from the specifications and from other makers' devices.
func TestSDPOthers(t *testing.T) {
	const jxs = `v=0
o=- 1443716955 1443716955 IN IP4 192.168.1.2
s=SMPTE ST2110-22 JPEG XS
t=0 0
m=video 30000 RTP/AVP 112
c=IN IP4 224.1.1.1/64
b=AS:116000
a=source-filter: incl IN IP4 224.1.1.1 192.168.1.2
a=rtpmap:112 jxsv/90000
a=fmtp:112 packetmode=0; profile=High444.12; level=1k-1; sublevel=Sublev3bpp; sampling=YCbCr-4:2:2; width=1280; height=720; exactframerate=60000/1001; depth=10; colorimetry=BT709; TCS=SDR; RANGE=FULL; SSN=ST2110-22:2019; TP=2110TPN
a=mediaclk:direct=0
a=ts-refclk:localmac=40-a3-6b-a0-2b-d2`
	// AES67 as Dante devices write it: address, clock and filter for the whole session.
	const aes = "v=0\r\no=- 1 2 IN IP4 192.168.5.7\r\ns=Desk : 2\r\nc=IN IP4 239.69.1.2/32\r\nt=0 0\r\na=keywds:Dante\r\n" +
		"a=ts-refclk:ptp=IEEE1588-2008:00-1D-C1-FF-FE-12-34-56:0\r\na=mediaclk:direct=142410716\r\nm=audio 5004 RTP/AVP 97\r\na=rtpmap:97 L24/48000/2\r\na=ptime:1\r\n"
	const twice = "v=0\r\no=- 1 1 IN IP4 10.0.0.1\r\ns=Two ways\r\nt=0 0\r\na=group:DUP primary secondary\r\n" +
		"m=audio 5004 RTP/AVP 98\r\nc=IN IP4 239.1.0.1/32\r\na=rtpmap:98 L16/48000/8\r\na=ptime:0.125\r\na=mid:primary\r\n" +
		"m=audio 5004 RTP/AVP 98\r\nc=IN IP4 239.2.0.1/32\r\na=rtpmap:98 L16/48000/8\r\na=ptime:0.125\r\na=mid:secondary\r\n"
	v, err := parseSDP(jxs)
	if err != nil || v[0].Payload != 112 || v[0].RateN != 60000 || v[0].Origin != "192.168.1.2" || v[0].TR10 || v[0].Level != "1k-1" {
		t.Errorf("JPEG XS example: %+v %v", v, err)
	}
	a, err := parseSDP(aes)
	if err != nil || a[0].Group != "239.69.1.2" || a[0].Origin != "192.168.5.7" || a[0].MediaClk != "direct=142410716" || !strings.HasPrefix(a[0].RefClk, "ptp=") {
		t.Errorf("AES67 example: %+v %v", a, err)
	}
	d, err := parseSDP(twice)
	if err != nil || len(d) != 1 || d[0].Group != "239.1.0.1" || d[0].PtimeUS != 125 {
		t.Errorf("stream sent twice: %+v %v", d, err)
	}
}

func TestSDPRefused(t *testing.T) {
	good := buildSDP(sampleStreams()["raw"])
	for old, bad := range map[string]string{
		"width=1920": "width=99999", "height=1080": "height=-1", "exactframerate=30000/1001": "exactframerate=1/0", "239.1.1.60/16": "nowhere/16",
		"5004": "70000", "raw/90000": "raw/1", "depth=10": "depth=x", "sampling=YCbCr-4:2:2": "sampling=$(id)", "m=video": "m=text",
	} {
		if s, err := parseSDP(strings.Replace(good, old, bad, 1)); err == nil {
			t.Errorf("%s was accepted: %+v", bad, s)
		}
	}
	for _, text := range []string{"", "v=0", strings.Repeat("m=video 1 RTP/AVP 96\n", 17), strings.Repeat("a", maxSDP+1)} {
		if _, err := parseSDP(text); err == nil {
			t.Errorf("%.20q was accepted", text)
		}
	}
	if s := buildSDP(StreamInfo{Kind: "audio", Name: "a\r\nm=video 1"}); strings.Contains(s, "\nm=video") {
		t.Error("a name can add lines")
	}
}

func FuzzSDP(f *testing.F) {
	for _, s := range sampleStreams() {
		f.Add(buildSDP(s))
	}
	f.Fuzz(func(t *testing.T, text string) {
		list, err := parseSDP(text)
		if err != nil {
			return
		}
		for _, s := range list {
			if s.Port < 1 || s.Port > 65534 || s.Width < 0 || s.Width > 8192 || s.Channels > 64 || strings.ContainsAny(s.Sampling+s.Profile+s.RefClk, " \r\n'\"") {
				t.Fatalf("not checked: %+v", s)
			}
			if _, err := parseSDP(buildSDP(s)); err != nil && s.Origin != "" && s.Codec != "h264" && s.Codec != "h265" {
				t.Fatalf("cannot read back: %v\n%s", err, buildSDP(s))
			}
		}
	})
}
