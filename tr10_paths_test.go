package main

import (
	"encoding/json"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// SMPTE ST 2110-10 annex B, and VSF TR-08 appendix A.
func TestTwoPathsFromSpecifications(t *testing.T) {
	const annexB = `v=0
o=- 123456 11 IN IP4 192.168.100.2
s=Example of a SMPTE ST2110-20 signal
t=0 0
a=recvonly
a=group:DUP primary secondary
m=video 50000 RTP/AVP 112
c=IN IP4 239.100.9.10/32
a=source-filter: incl IN IP4 239.100.9.10 192.168.100.2
a=rtpmap:112 raw/90000
a=fmtp:112 sampling=YCbCr-4:2:2; width=1280; height=720; exactframerate=60000/1001; depth=10; TCS=SDR; colorimetry=BT709; PM=2110GPM; SSN=ST2110-20:2017; TP=2110TPN
a=ts-refclk:ptp=IEEE1588-2008:39-A7-94-FF-FE-07-CB-D0:37
a=mediaclk:direct=0
a=mid:primary
m=video 50020 RTP/AVP 112
c=IN IP4 239.101.9.10/32
a=source-filter: incl IN IP4 239.101.9.10 192.168.101.2
a=rtpmap:112 raw/90000
a=fmtp:112 sampling=YCbCr-4:2:2; width=1280; height=720; exactframerate=60000/1001; depth=10; TCS=SDR; colorimetry=BT709; PM=2110GPM; SSN=ST2110-20:2017; TP=2110TPN
a=ts-refclk:ptp=IEEE1588-2008:39-A7-94-FF-FE-07-CB-D0:37
a=mediaclk:direct=0
a=mid:secondary`
	s, err := tr10Stream(annexB, "video")
	if err != nil || s.Group != "239.100.9.10" || s.Port != 50000 || s.Source != "192.168.100.2" ||
		s.Path2 != (StreamPath{Group: "239.101.9.10", Source: "192.168.101.2", Port: 50020, TTL: 32, Payload: 112}) {
		t.Errorf("annex B: %+v %v", s, err)
	}
	media := func(name, group, source string) string {
		return "m=video 22000 RTP/AVP 98\nc=IN IP4 " + group + "/64\na=source-filter: incl IN IP4 " + group + " " + source + "\nb=AS:200000\na=rtpmap:98 jxsv/90000\n" +
			"a=fmtp:98 packetmode=0; profile=High444.12; level=2k-1; sublevel=Sublev3bpp; sampling=YCbCr-4:2:2; width=1920; height=1080; exactframerate=60000/1001; depth=10; colorimetry=BT709; TCS=SDR; SSN=ST2110-22:2019; TP=2110TPN\n" +
			"a=ts-refclk:ptp=IEEE1588-2008:08-00-11-FF-FE-21-E1-B0:127\na=mediaclk:direct=0\na=mid:" + name + "\n"
	}
	head := "v=0\no=- 1 1 IN IP4 10.0.81.54\ns=JPEG XS\nt=0 0\n"
	one, two := media("PRIMARY", "237.0.0.50", "10.0.81.54"), media("SECONDARY", "237.64.0.50", "10.0.81.154")
	dup := head + "a=group:DUP PRIMARY SECONDARY\n"
	if s, err := tr10Stream(dup+one+two, "video"); err != nil || s.Group != "237.0.0.50" || s.Path2.Group != "237.64.0.50" || s.Path2.Source != "10.0.81.154" || s.Path2.Payload != 98 {
		t.Errorf("TR-08: %+v %v", s, err)
	}
	// Path 1 is the first in the text, whatever the group line says.
	if s, _ := tr10Stream(head+"a=group:DUP SECONDARY PRIMARY\n"+one+two, "video"); s.Group != "237.0.0.50" || s.Path2.Group != "237.64.0.50" {
		t.Errorf("order: %+v", s)
	}
	for name, sdp := range map[string]string{
		"no group":                                 head + one + two,
		"a section without a name":                 dup + one + strings.Replace(two, "a=mid:SECONDARY\n", "", 1),
		"another picture":                          dup + one + strings.Replace(two, "width=1920", "width=1280", 1),
		"the same place":                           dup + one + strings.NewReplacer("237.64.0.50", "237.0.0.50", "10.0.81.154", "10.0.81.54").Replace(two),
		"second not readable":                      dup + one + strings.Replace(two, "jxsv", "vp8", 1),
		"second on a port that cannot be received": dup + one + strings.Replace(two, "m=video 22000", "m=video 80", 1),
		"only one encrypted":                       dup + one + two + "a=privacy:protocol=RTP; mode=AES-128-CTR; iv=7015359753a652a7; key_generator=fb1b6b3edb235db27551821f253b1c53; key_version=90bb579f; key_id=0001020304050607\n",
	} {
		if s, err := tr10Stream(sdp, "video"); err != nil || s.Group != "237.0.0.50" || s.Path2 != (StreamPath{}) {
			t.Errorf("%s: %+v %v", name, s, err)
		}
	}
	if s, _ := tr10Stream(dup+strings.Replace(one, "jxsv", "vp8", 1)+two, "video"); s.Group != "237.64.0.50" {
		t.Errorf("first not readable: %+v", s)
	}
	if s, _ := tr10Stream(dup+one+two+"a=hkep:1\n", "video"); !s.HDCP {
		t.Error("protection of the second path was missed")
	}
	// Picture and sound, each twice.
	list, err := parseSDP(head + "a=group:DUP PRIMARY SECONDARY\na=group:DUP A1 A2\n" + one +
		"m=audio 5004 RTP/AVP 97\nc=IN IP4 239.1.1.1/32\na=rtpmap:97 L24/48000/2\na=mid:A1\n" + two + "m=audio 5004 RTP/AVP 98\nc=IN IP4 239.1.1.2/32\na=rtpmap:98 L24/48000/2\na=mid:A2\n")
	if err != nil || len(list) != 2 || list[0].Path2.Group != "237.64.0.50" || list[1].Path2.Group != "239.1.1.2" || list[1].Path2.Payload != 98 {
		t.Errorf("picture and sound: %+v %v", list, err)
	}
}

func TestTwoPathsRoundTrip(t *testing.T) {
	for name, s := range sampleStreams() {
		s.Path2 = StreamPath{Group: "239.9.9.9", Source: "10.2.2.2", Port: 5008, TTL: 16, Payload: s.Payload}
		text := buildSDP(s)
		got, err := parseSDP(text)
		if err != nil || len(got) != 1 || !reflect.DeepEqual(got[0], s) {
			t.Errorf("%s: %+v %v", name, got, err)
		}
		if strings.Count(text, "a=ts-refclk:"+s.RefClk) != 2 || strings.Count(text, "\r\na=mid:") != 2 || strings.Index(text, "a=group:DUP") > strings.Index(text, "m=") {
			t.Error(name, text)
		}
		args := strings.Join(tr10StreamArgs(s), " ")
		if !strings.Contains(args, "-group2 239.9.9.9:5008") || !strings.Contains(args, "-source2 10.2.2.2") {
			t.Error(name, args)
		}
		only := strings.Join(tr10StreamArgs(s.without([2]bool{true, false})), " ")
		if strings.Contains(only, "-group ") || !strings.Contains(only, "-group2 ") {
			t.Error(name, only)
		}
		if other := tr10StreamArgs(s.without([2]bool{false, true})); !reflect.DeepEqual(other, tr10StreamArgs(sampleStreams()[name])) {
			t.Error(name, other)
		}
	}
}

func TestTwoPathsGroups(t *testing.T) {
	list := []Channel{{ID: "a", Name: "A", TR10: TR10Output{Video: "jxs", Audio: true}}, {ID: "b", Name: "B", TR10: TR10Output{Video: "raw"}}}
	if err := checkChannels(list, false); err != nil || list[0].TR10.VideoGroup2 != "" {
		t.Fatal(err, list[0].TR10)
	}
	first := list[0].TR10.VideoGroup
	if err := checkChannels(list, true); err != nil {
		t.Fatal(err)
	}
	a, b := list[0].TR10, list[1].TR10
	if a.VideoGroup != first || a.VideoGroup2 != "239.255.41.1:5004" || b.VideoGroup2 != "239.255.41.2:5004" || a.AudioGroup2 != "239.255.51.1:5004" || b.AudioGroup2 != "" {
		t.Error(a, b)
	}
	list[1].TR10.VideoGroup2 = a.VideoGroup
	if checkChannels(list, true) == nil {
		t.Error("the second path of B takes a group of A")
	}
	list[1].TR10.VideoGroup2 = b.VideoGroup
	if err := checkChannels(list, true); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Error("both paths to one group:", err)
	}
	// A channel may not receive its own second path either.
	sdp := func(group string) string {
		s := sampleStreams()["raw"]
		s.Path2 = StreamPath{Group: group, Source: "10.2.2.2", Port: 5004, TTL: 16, Payload: 96}
		return buildSDP(s)
	}
	loop := Channel{Name: "L", URL: tr10Scheme, TR10: TR10Output{Video: "raw", VideoGroup: "239.255.40.7:5004", VideoGroup2: "239.255.41.7:5004"}}
	loop.TR10In.Video.SDP = sdp("239.255.41.7")
	if tr10Loop([]Channel{loop}) == nil {
		t.Error("a loop over the second path")
	}
	loop.TR10In.Video.SDP = sdp("239.255.41.8")
	if err := tr10Loop([]Channel{loop}); err != nil {
		t.Error(err)
	}
}

func TestTwoPorts(t *testing.T) {
	for _, bad := range [][2]string{{"", "192.0.2.9"}, {"192.0.2.1", "192.0.2.1"}, {"192.0.2.1", "x"}} {
		if checkPorts(Config{MulticastIP: bad[0], TR10: TR10Config{Enabled: true, SecondIP: bad[1]}}, Config{}) == nil {
			t.Error(bad)
		}
	}
	if err := checkPorts(Config{MulticastIP: "192.0.2.1", TR10: TR10Config{Enabled: true, SecondIP: "198.51.100.1"}}, Config{}); err != nil {
		t.Error("two ports that are not connected now:", err)
	}
	cfg := Config{MulticastIP: "192.0.2.1"}
	in := TR10Receive{SDP: buildSDP(func() StreamInfo {
		s := sampleStreams()["raw"]
		s.Path2 = StreamPath{Group: "239.9.9.9", Source: "10.2.2.2", Port: 5008, TTL: 16, Payload: 96}
		return s
	}()), PathOff: [2]bool{true, false}}
	if s, err := in.use(cfg, "video"); err != nil || s.Path2.Group != "" || s.Group == "" {
		t.Error("one port:", s, err)
	}
	cfg.TR10.SecondIP = "198.51.100.1"
	if s, err := in.use(cfg, "video"); err != nil || s.Path2.Group != "239.9.9.9" || s.Group != "" {
		t.Error("path 1 off:", s, err)
	}
	in.PathOff = [2]bool{}
	in.Group = "239.5.5.5:6000" // a controller moved the stream to one path
	if s, err := in.use(cfg, "video"); err != nil || s.Path2.Group != "" || s.Group != "239.5.5.5" {
		t.Error("moved:", s, err)
	}
	in.Group, in.Group2 = "", "239.5.5.6:6000"
	if s, err := in.use(cfg, "video"); err != nil || s.Path2.Port != 6000 || s.Path2.Source != "" || s.Group != "" || s.Path2.Payload != 96 {
		t.Error("only path 2:", s, err)
	}
	out := TR10Output{VideoGroup: "239.1.1.1:5004", VideoGroup2: "239.1.1.2:5004", VideoPathOff: [2]bool{true, false}}
	if args := tr10SendTo(cfg, "video", out); !slices.Equal(args, []string{"--video-group2", "239.1.1.2:5004"}) {
		t.Error(args)
	}
	if args := tr10SendTo(Config{}, "video", out); !slices.Equal(args, []string{"--video-group", "239.1.1.1:5004"}) {
		t.Error(args)
	}
}

// The second port comes to a server whose receiver a controller connected, and goes again.
func TestSecondPortChanged(t *testing.T) {
	s := sampleStreams()["raw"]
	first := net.JoinHostPort(s.Group, fmt.Sprint(s.Port))
	s.Path2 = StreamPath{Group: "239.9.9.9", Source: "10.2.2.2", Port: 5008, TTL: 16, Payload: 96}
	was := Config{MulticastIP: "192.0.2.1", Channels: []Channel{{ID: "a", Name: "A", URL: tr10Scheme, TR10: TR10Output{Video: "raw"}}, {ID: "b", Name: "B", URL: tr10Scheme}}}
	was.Channels[0].TR10In.Video = TR10Receive{SDP: buildSDP(s), Group: first, Source: s.Source}
	was.Channels[1].TR10In.Video = TR10Receive{SDP: buildSDP(s), Group: "239.7.7.7:5004"} // moved by the controller
	c := was
	c.Channels = slices.Clone(was.Channels)
	c.TR10.SecondIP = "198.51.100.1"
	if err := secondPortChanged(&c, was); err != nil {
		t.Fatal(err)
	}
	if in := c.Channels[0].TR10In.Video; in.Group2 != "239.9.9.9:5008" || in.Source2 != "10.2.2.2" || c.Channels[1].TR10In.Video.Group2 != "" || c.Channels[0].TR10.VideoGroup2 == "" {
		t.Errorf("%+v", c.Channels)
	}
	c.Channels[0].TR10.VideoPathOff = [2]bool{true, false}
	with := c
	c.TR10.SecondIP = ""
	if err := secondPortChanged(&c, with); err != nil || c.Channels[0].TR10.VideoGroup2 != "" || c.Channels[0].TR10.VideoPathOff != [2]bool{} {
		t.Errorf("%v %+v", err, c.Channels[0].TR10)
	}
	hidden := Config{TR10: TR10Config{SecondIP: "198.51.100.1"}} // TR-10 off, and the first port "Automatic"
	if err := checkPorts(hidden, with); err != nil {
		t.Error(err)
	}
}

func testTwoPaths(t *testing.T) (*NMOS, *Manager) {
	t.Helper()
	n, m := testNMOS(t)
	if err := m.store.update(func(c *Config) error {
		c.TR10.SecondIP = "198.51.100.1"
		return checkChannels(c.Channels, true)
	}); err != nil {
		t.Fatal(err)
	}
	cfg := n.cfg
	cfg.IP2, cfg.MAC2, cfg.PortName2 = "198.51.100.1", "00-11-22-33-44-66", "eth1"
	return newNMOS(cfg, n.backend, nil), m
}

func TestTwoPathsNMOS(t *testing.T) {
	n, m := testTwoPaths(t)
	sender, receiver := nmosID(n.cfg.NodeID, "sender/cam/video"), nmosID(n.cfg.NodeID, "receiver/in/video")
	s, r := nmosConnect+"/single/senders/"+sender, nmosConnect+"/single/receivers/"+receiver
	const now = `"activation":{"mode":"activate_immediate"}`
	legs := func(path string) []obj {
		t.Helper()
		_, b := ask(t, n, "GET", path, "")
		var v struct {
			P []obj `json:"transport_params"`
		}
		if strings.HasSuffix(path, "constraints") {
			json.Unmarshal([]byte(b), &v.P)
		} else {
			json.Unmarshal([]byte(b), &v)
		}
		if len(v.P) != 2 {
			t.Fatalf("%s: %s", path, b)
		}
		return v.P
	}
	patch := func(path, body string, want int) string {
		t.Helper()
		code, b := ask(t, n, "PATCH", path+"/staged", body)
		if code != want {
			t.Errorf("%s: %d %s", body, code, b)
		}
		return b
	}
	for _, x := range []string{s, r} {
		legs(x + "/constraints")
		legs(x + "/staged")
	}
	if p := legs(s + "/active"); p[0]["source_ip"] != "192.0.2.1" || p[1]["source_ip"] != "198.51.100.1" || p[1]["destination_ip"] != "239.255.41.1" || p[1]["rtp_enabled"] != true {
		t.Error(p)
	}
	if b := n.resources[sender].body["interface_bindings"]; !reflect.DeepEqual(b, []string{"eth0", "eth1"}) {
		t.Error(b)
	}
	if i := n.resources[n.cfg.NodeID].body["interfaces"].([]obj); len(i) != 2 || i[1]["port_id"] != "00-11-22-33-44-66" {
		t.Error(i)
	}
	// Requests that do not fit two paths.
	for _, bad := range []string{`[]`, `[{}]`, `[{},{},{}]`, `[{},{"source_ip":"192.0.2.1"}]`, `[{},{"destination_ip":"10.1.1.1"}]`} {
		patch(s, `{"transport_params":`+bad+`}`, 400)
	}
	for _, bad := range []string{`[{},{"interface_ip":"192.0.2.1"}]`, `[{},{"multicast_ip":"auto"}]`, `[{"ext_link_offset_delay":5},{}]`} {
		patch(r, `{"transport_params":`+bad+`}`, 400)
	}
	// Move one path; the other stays. "auto" keeps the group.
	patch(s, `{"transport_params":[{},{"destination_ip":"239.8.8.8","destination_port":7000}],`+now+`}`, 200)
	patch(s, `{"transport_params":[{"destination_ip":"auto"},{"destination_ip":"auto","destination_port":"auto"}],`+now+`}`, 200)
	if o := m.store.get().Channels[0].TR10; o.VideoGroup != "239.255.40.1:5004" || o.VideoGroup2 != "239.8.8.8:5004" || o.VideoOff || o.VideoPathOff != [2]bool{} {
		t.Errorf("%+v", o)
	}
	_, before := ask(t, n, "GET", s+"/transportfile", "")
	// One path off, and on again: the stream stays on, the description too.
	patch(s, `{"transport_params":[{"rtp_enabled":false},{}],`+now+`}`, 200)
	if o := m.store.get().Channels[0].TR10; o.VideoOff || o.VideoPathOff != [2]bool{true, false} {
		t.Errorf("%+v", o)
	}
	if p := legs(s + "/active"); p[0]["rtp_enabled"] != false || p[1]["rtp_enabled"] != true {
		t.Error(p)
	}
	if _, now := ask(t, n, "GET", s+"/transportfile", ""); now != before || !strings.Contains(now, "a=group:DUP primary secondary") {
		t.Error("the description changed with a path:", now)
	}
	// Both off is a stream that is off, and both can be switched on again by themselves.
	patch(s, `{"transport_params":[{"rtp_enabled":false},{"rtp_enabled":false}],`+now+`}`, 200)
	if o := m.store.get().Channels[0].TR10; !o.VideoOff || o.VideoPathOff != [2]bool{} {
		t.Errorf("%+v", o)
	}
	if p := legs(s + "/active"); p[0]["rtp_enabled"] != false || p[1]["rtp_enabled"] != false {
		t.Error(p)
	}
	patch(s, `{"transport_params":[{"rtp_enabled":true},{"rtp_enabled":true}],`+now+`}`, 200)
	if o := m.store.get().Channels[0].TR10; o.VideoOff || o.VideoPathOff != [2]bool{} {
		t.Errorf("%+v", o)
	}

	// A receiver: a description with two paths, one with one, and parameters instead.
	connect := func(sdp, more string) {
		t.Helper()
		b, _ := json.Marshal(sdp)
		patch(r, `{"master_enable":true,"transport_file":{"type":"application/sdp","data":`+string(b)+`},`+more+now+`}`, 200)
	}
	connect(strings.ReplaceAll(before, "239.255.40.1", "239.255.40.9"), "")
	p := legs(r + "/active")
	if p[0]["multicast_ip"] != "239.255.40.9" || p[1]["multicast_ip"] != "239.8.8.8" || p[1]["source_ip"] != "198.51.100.1" || p[1]["rtp_enabled"] != true || p[0]["ext_link_offset_delay"] != 34000.0 {
		t.Error(p)
	}
	if c := legs(r + "/constraints"); !reflect.DeepEqual(c[1]["ext_link_offset_delay"], obj{"minimum": 34000.0, "maximum": 34000.0}) {
		t.Error(c)
	}
	in := func() TR10Receive { return m.store.get().Channels[1].TR10In.Video }
	if x := in(); x.Group != "239.255.40.9:5004" || x.Group2 != "239.8.8.8:5004" || x.Source2 != "198.51.100.1" || x.PathOff != [2]bool{} {
		t.Errorf("%+v", x)
	}
	patch(r, `{"transport_params":[{"rtp_enabled":false},{}],`+now+`}`, 200)
	if x := in(); x.Off || x.PathOff != [2]bool{true, false} {
		t.Errorf("%+v", x)
	}
	connect(buildSDP(sampleStreams()["raw"]), "")
	if p := legs(r + "/active"); p[0]["rtp_enabled"] != true || p[1]["rtp_enabled"] != false || p[1]["multicast_ip"] != nil {
		t.Error("one path:", p)
	}
	n.refresh()
	if p := legs(r + "/active"); p[0]["rtp_enabled"] != true || p[1]["rtp_enabled"] != false {
		t.Error("one path, later:", p)
	}
	if s, err := in().use(m.store.get(), "video"); err != nil || s.Path2.Group != "" || s.Group != "239.1.1.60" {
		t.Error(s, err)
	}
	connect(before, `"transport_params":[{},{"rtp_enabled":false}],`)
	if x := in(); x.PathOff != [2]bool{false, true} {
		t.Errorf("the parameters count more than the file: %+v", x)
	}
	patch(r, `{"master_enable":false,`+now+`}`, 200)
	if x := in(); !x.Off || n.resources[receiver].body["subscription"].(obj)["active"] != false {
		t.Errorf("%+v", x)
	}
}

// Switching one path off and on may not use up a version of the key: the
// receivers on the other path would lose the stream.
func TestTwoPathsEncrypted(t *testing.T) {
	testPEP(t) // prepares keys and folder
	n, m := testTwoPaths(t)
	if err := m.store.update(func(c *Config) error {
		c.TR10.Keys = []TR10Key{{ID: testKeyID, Secret: testSecret}}
		c.Channels[0].TR10.KeyID = testKeyID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	n.refresh()
	s := nmosConnect + "/single/senders/" + nmosID(n.cfg.NodeID, "sender/cam/video")
	version := func() string {
		p := n.ends[nmosID(n.cfg.NodeID, "sender/cam/video")].active.Params
		if len(p) != 2 || p[0]["ext_privacy_key_version"] != p[1]["ext_privacy_key_version"] || p[0]["ext_privacy_iv"] != p[1]["ext_privacy_iv"] {
			t.Fatal("the paths differ:", p)
		}
		return fmt.Sprint(p[0]["ext_privacy_key_version"])
	}
	first := version()
	for _, on := range []string{"false", "true"} {
		if code, b := ask(t, n, "PATCH", s+"/staged", `{"transport_params":[{},{"rtp_enabled":`+on+`}],"activation":{"mode":"activate_immediate"}}`); code != 200 {
			t.Fatal(b)
		}
		if v := version(); v != first {
			t.Errorf("path 2 %s: version %s instead of %s", on, v, first)
		}
	}
}

func TestPathWatch(t *testing.T) {
	var w pathWatch
	both := [2]bool{true, true}
	read := func(l string) (e tr10Event) {
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			t.Fatal(err)
		}
		return e
	}
	if w.view(both) != nil {
		t.Error("nothing was reported yet")
	}
	const good = `{"event":"received_paths","kind":"%s","path_received":[5,5],"path_lost":[0,0],"quiet_ms":[0,0],"apart_us":80,"late":0,"foreign":0,"protected":true}`
	w.note("t", read(fmt.Sprintf(good, "video")), both)
	w.note("t", read(fmt.Sprintf(good, "audio")), both)
	if s := w.view(both); !s.Protected || s.OK != both || s.Note != "" {
		t.Errorf("%+v", s)
	}
	w.note("t", read(`{"event":"received_paths","kind":"video","path_received":[5,5],"path_lost":[0,0],"quiet_ms":[2000,0],"apart_us":0,"late":0,"foreign":0,"protected":false}`), both)
	if s := w.view(both); s.Protected || s.OK != [2]bool{false, true} || s.Note != "the first network does not work" {
		t.Errorf("%+v", s)
	}
	w.note("t", read(`{"event":"received_paths","kind":"video","path_received":[5,5],"path_lost":[0,0],"quiet_ms":[0,0],"apart_us":40000,"late":9,"foreign":0,"protected":false}`), both)
	if s := w.view(both); s.Protected || s.OK != both || !strings.Contains(s.Note, "40 ms") {
		t.Errorf("%+v", s)
	}
	var out pathWatch
	out.note("t", read(`{"event":"sent_paths","kind":"video","path_errors":[0,0],"works":[true,true],"protected":true}`), both)
	if s := out.view([2]bool{true, false}); s.Protected || s.OK != [2]bool{true, false} {
		t.Errorf("a pulled cable: %+v", s)
	}
	if s := out.view(both).oneWay([2]bool{true, false}, [2]bool{}); s.Protected || s.Note == "" {
		t.Errorf("one path of the picture is off: %+v", s)
	}
	if s := out.view(both).oneWay([2]bool{}, [2]bool{}); !s.Protected {
		t.Errorf("%+v", s)
	}
	w.note("t", read(`{"event":"received_paths","kind":"video","path_received":[5,5],"path_lost":[0,0],"quiet_ms":[0,0],"apart_us":4000,"late":9,"foreign":0,"protected":false}`), both)
	if s := w.view(both); s.Protected || s.Note == "" {
		t.Errorf("no reason: %+v", s)
	}
}

// What a port does right now may not start a program or the node anew.
func TestPortsThatFail(t *testing.T) {
	_, m := testTwoPaths(t)
	tr10Ready = true
	defer func() { tr10Ready = false }()
	const first, second = "192.0.2.1", "198.51.100.1"
	set := func(up bool) {
		ports.Lock()
		defer ports.Unlock()
		for ip, name := range map[string]string{first: "eth0", second: "eth1"} {
			p := portInfo{name: name, mac: "00-00-00-00-00-0" + name[3:], known: name, knownMAC: "00-00-00-00-00-0" + name[3:], at: time.Now().Add(time.Hour)}
			if !up {
				p.name, p.mac, p.speed = "", "00-00-00-00-00-00", 0
			}
			if ports.of == nil {
				ports.of = map[string]portInfo{}
			}
			ports.of[ip] = p
		}
	}
	defer func() { ports.Lock(); ports.of = nil; ports.Unlock() }()
	service := &nmosService{m: m}
	look := func() (NMOSConfig, string) {
		cfg := m.store.get()
		v := m.tr10.describe(cfg, cfg.Channels[0])["video"]
		c, on := service.config()
		if !on {
			t.Error("the node stops")
		}
		return c, buildSDP(*v)
	}
	set(true)
	c1, s1 := look()
	set(false)
	if c2, s2 := look(); c1 != c2 || s1 != s2 {
		t.Errorf("%+v\n%+v\n%s\n%s", c1, c2, s1, s2)
	}
	if c1.PortName2 != "eth1" || net.ParseIP(c1.IP2) == nil {
		t.Errorf("%+v", c1)
	}
}
