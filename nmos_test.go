package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testNMOS(t *testing.T) (*NMOS, *Manager) {
	t.Helper()
	sounds = soundFiles{}
	t.Cleanup(func() { sounds = soundFiles{} })
	t.Setenv("RUNTIME_DIRECTORY", t.TempDir())
	if err := sounds.setup(""); err != nil {
		t.Fatal(err)
	}
	st := &Store{path: filepath.Join(t.TempDir(), "config.json")}
	st.cfg = Config{Role: "master", MulticastIP: "192.0.2.1", TR10: TR10Config{Enabled: true}, Channels: []Channel{
		{ID: "cam", Name: "Cam: 1", Enabled: true, TR10: TR10Output{Video: "raw", VideoGroup: "239.255.40.1:5004", Audio: true, AudioGroup: "239.255.50.1:5004"}},
		{ID: "in", Name: "In", Enabled: true, URL: tr10Scheme}}}
	m := &Manager{ctx: canceled, store: st, channels: map[string]*running{}}
	m.tr10Source("cam", Program{Height: 1080, FPS: 50})
	node := "3b8b2a4e-6f0e-4c39-9a53-0c8a0a6f2d11"
	b := tr10Backend{m, node}
	return newNMOS(NMOSConfig{NodeID: node, Label: "host", IP: "192.0.2.1", Port: 8060, MAC: "00-11-22-33-44-55", PortName: "eth0"}, quietBackend{b}, nil), m
}

var canceled = func() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}()

// quietBackend stores changes without starting programs.
type quietBackend struct{ tr10Backend }

func (b quietBackend) SetSender(id string, to []NMOSPlace, on bool) error {
	b.m = &Manager{ctx: canceled, store: b.m.store}
	return b.tr10Backend.SetSender(id, to, on)
}
func (b quietBackend) SetReceiver(id string, r TR10Receive) error {
	b.m = &Manager{ctx: canceled, store: b.m.store}
	return b.tr10Backend.SetReceiver(id, r)
}
func (b quietBackend) Adapt(id, kind, format string) error {
	_, c, _ := b.find(id)
	b.m.tr10.mu.Lock()
	defer b.m.tr10.mu.Unlock()
	s := b.m.tr10.get(c.ID)
	s.kind, s.format, s.instead = kind, format, tr10Choice(c.TR10)
	return nil
}

func ask(t *testing.T, n *NMOS, method, path, body string) (int, string) {
	t.Helper()
	w := httptest.NewRecorder()
	n.Handler().ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	return w.Code, w.Body.String()
}

func TestNMOSResources(t *testing.T) {
	n, m := testNMOS(t)
	if len(n.order) != 2+3*2+2 {
		t.Fatalf("resources: %v", n.order)
	}
	video := nmosID(n.cfg.NodeID, "sender/cam/video")
	before := n.resources[video].version
	device := n.resources[n.deviceID()].version
	n.refresh()
	if n.resources[video].version != before {
		t.Error("a new version although nothing changed")
	}
	if g := n.resources[video].body["tags"].(obj)["urn:x-nmos:tag:grouphint/v1.0"]; !reflect.DeepEqual(g, []string{"Cam  1:Video"}) {
		t.Error("group hint:", g) // the colon separates the parts
	}
	m.store.update(func(c *Config) error { c.Channels[0].TR10.VideoGroup = "239.255.40.9:5004"; return nil })
	n.refresh()
	if n.resources[video].version != before && !strings.Contains(string(must(json.Marshal(n.ends[video].active.Params))), "239.255.40.9") {
		t.Error("a change in the interface does not reach the controllers")
	}
	m.store.update(func(c *Config) error { c.Channels = c.Channels[:1]; return nil })
	n.refresh()
	if len(n.order) != 2+3*2 || n.resources[n.deviceID()].version == device {
		t.Error("a deleted channel stays")
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestNMOSConnection(t *testing.T) {
	n, m := testNMOS(t)
	video, recv := nmosID(n.cfg.NodeID, "sender/cam/video"), nmosID(n.cfg.NodeID, "receiver/in/video")
	path := nmosConnect + "/single/senders/" + video + "/staged"
	if code, b := ask(t, n, "PATCH", path, `{"master_enable":false,"activation":{"mode":"activate_immediate"}}`); code != 200 {
		t.Fatal(code, b)
	}
	if !m.store.get().Channels[0].TR10.VideoOff {
		t.Error("the stream was not switched off")
	}
	for _, bad := range []string{`{"a":1}`, `[]`, `null`, `{"master_enable":null}`, `{"transport_params":[{"destination_ip":"224.0.0.1"}]}`,
		`{"transport_params":[{"destination_port":5004.5}]}`, `{"transport_params":null}`, `{"activation":null}`, `{"activation":{}}`,
		`{"activation":{"mode":"activate_scheduled_relative","requested_time":"99999999999:0"}}`} {
		if code, b := ask(t, n, "PATCH", path, bad); code != 400 {
			t.Errorf("%s: %d %s", bad, code, b)
		}
	}
	// The groups of two streams of this server must differ.
	if code, _ := ask(t, n, "PATCH", path, `{"transport_params":[{"destination_ip":"239.255.50.1"}],"activation":{"mode":"activate_immediate"}}`); code != 500 {
		t.Error("two streams on one group:", code)
	}
	if c := m.store.get().Channels[0].TR10; c.VideoGroup != "239.255.40.1:5004" {
		t.Error("a refused activation changed the settings", c)
	}
	_, sdp := ask(t, n, "GET", nmosConnect+"/single/senders/"+video+"/transportfile", "")
	q, _ := json.Marshal(obj{"sender_id": video, "master_enable": true, "transport_file": obj{"data": sdp, "type": "application/sdp"},
		"transport_params": []obj{{"multicast_ip": "239.1.2.3", "destination_port": 6001}}, "activation": obj{"mode": "activate_immediate"}})
	if code, b := ask(t, n, "PATCH", nmosConnect+"/single/receivers/"+recv+"/staged", string(q)); code != 200 {
		t.Fatal(code, b)
	}
	in := m.store.get().Channels[1].TR10In.Video
	if s, err := in.stream("video"); err != nil || s.Group != "239.1.2.3" || s.Port != 6001 || s.Source != "192.0.2.1" || in.Sender != video {
		t.Errorf("the parameters come before the SDP: %+v %v", in, err)
	}
	// A planned activation of a channel that is deleted meanwhile does nothing.
	if code, _ := ask(t, n, "PATCH", path, `{"activation":{"mode":"activate_scheduled_relative","requested_time":"0:50000000"}}`); code != 202 {
		t.Error("planned:", code)
	}
	m.store.update(func(c *Config) error { c.Channels = nil; return nil })
	n.refresh()
	time.Sleep(100 * time.Millisecond)
	if code, _ := ask(t, n, "GET", path, ""); code != 404 {
		t.Error("deleted sender:", code)
	}
}

// Requests, refreshes and the registry use the same state (run with -race).
func TestNMOSAtOnce(t *testing.T) {
	n, m := testNMOS(t)
	video := nmosID(n.cfg.NodeID, "sender/cam/video")
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := range 25 {
				switch (i + k) % 6 {
				case 0:
					ask(t, n, "GET", nmosNode+"/senders", "")
				case 1:
					ask(t, n, "PATCH", nmosConnect+"/single/senders/"+video+"/staged", `{"activation":{"mode":"activate_scheduled_relative","requested_time":"0:1000"}}`)
				case 2:
					ask(t, n, "PUT", nmosCompat+"/senders/"+video+"/constraints/active", `{"constraint_sets":[{"urn:x-nmos:cap:format:frame_width":{"enum":[1280]}}]}`)
				case 3:
					n.refresh()
				case 4:
					n.snapshot()
				case 5:
					m.tr10Source("cam", Program{Height: 720, FPS: float64(25 + k%2*25)})
				}
			}
		}()
	}
	wg.Wait()
	n.mu.Lock() // no planned activation may write to the folder of the test when it is gone
	defer n.mu.Unlock()
	for _, e := range n.ends {
		e.stop()
	}
}

func TestNMOSConstraints(t *testing.T) {
	i := StreamInfo{Kind: "video", Codec: "raw", Width: 1920, Height: 1080, RateN: 30000, RateD: 1001, Sampling: "YCbCr-4:2:2", Depth: 10}
	for text, want := range map[string]bool{
		`[]`: true, `[{"urn:x-nmos:cap:format:frame_width":{"enum":[1280,1920]}}]`: true,
		`[{"urn:x-nmos:cap:format:frame_width":{"maximum":1280}}]`:                                                                   false,
		`[{"urn:x-nmos:cap:format:grain_rate":{"enum":[{"numerator":60000,"denominator":2002}]}}]`:                                   true,
		`[{"urn:x-nmos:cap:format:grain_rate":{"minimum":{"numerator":30}}}]`:                                                        false,
		`[{"urn:x-nmos:cap:format:frame_width":{"enum":[1]}},{"urn:x-nmos:cap:format:media_type":{"enum":["video/raw"]}}]`:           true,
		`[{"urn:x-nmos:cap:meta:enabled":false,"urn:x-nmos:cap:format:media_type":{"enum":["video/raw"]}}]`:                          false,
		`[{"urn:x-nmos:cap:format:media_type":{"enum":["video/jxsv"]},"urn:x-nmos:cap:format:profile":{"enum":["High444.12"]}}]`:     false,
		`[{"urn:x-nmos:cap:format:color_sampling":{"enum":["YCbCr-4:2:2"]},"urn:x-nmos:cap:format:component_depth":{"minimum":10}}]`: true,
	} {
		var sets []obj
		if err := json.Unmarshal([]byte(text), &sets); err != nil {
			t.Fatal(err)
		}
		if ok, _, _ := keeps(i, sets); ok != want {
			t.Errorf("%s: %v", text, ok)
		}
		for _, s := range sets {
			if err := checkConstraints(s, constraintNames("video")); err != nil {
				t.Errorf("%s: %v", text, err)
			}
		}
	}
}

func TestDNSMessages(t *testing.T) {
	m := mdns{host: "polytron-1.local", ip: net.IPv4(192, 0, 2, 1).To4()}
	want := dnsMessage{Answer: true, Questions: []dnsQuestion{{Name: "a.b", Type: dnsPTR, QU: true}},
		Records: m.records("_nmos-node._tcp.local", mdnsOffer{name: "Main. Studio", port: 8060, txt: []string{"api_ver=v1.3", "pri=100"}}, 120)}
	got, err := unpackDNS(want.pack())
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%v\n got %+v\nwant %+v", err, got, want)
	}
	c := newDNSCache()
	c.add(got.Records)
	list, missing := c.services("_NMOS-node._tcp.local")
	if len(missing) > 0 || len(list) != 1 || list[0].Name != "Main. Studio" || list[0].addr() != "192.0.2.1:8060" || list[0].TXT["pri"] != "100" {
		t.Errorf("%+v %v", list, missing)
	}
	c.add([]dnsRecord{{Name: "_nmos-node._tcp.local", Type: dnsPTR, Target: want.Records[0].Target}})
	if list, _ := c.services("_nmos-node._tcp.local"); len(list) != 0 {
		t.Error("a farewell was not noticed")
	}
}

func FuzzDNS(f *testing.F) {
	m := mdns{host: "h.local", ip: net.IPv4(192, 0, 2, 1).To4()}
	f.Add(dnsMessage{Answer: true, Records: m.records("_a._tcp.local", mdnsOffer{name: "x", txt: []string{"a=b"}}, 1)}.pack())
	f.Add([]byte("\x00\x00\x84\x00\x00\x00\x00\x01\x00\x00\x00\x00\xc0\x0c\x00\x0c\x00\x01\x00\x00\x00\x01\x00\x02\xc0\x0c"))
	f.Fuzz(func(t *testing.T, b []byte) {
		msg, err := unpackDNS(b)
		if err != nil {
			return
		}
		c := newDNSCache()
		c.add(msg.Records)
		for _, r := range msg.Records {
			c.services(r.Name)
		}
		msg.pack()
	})
}

func FuzzNMOSPatch(f *testing.F) {
	f.Add(`{"master_enable":true,"transport_params":[{"destination_ip":"239.1.1.1"}]}`, true)
	f.Add(`{"constraint_sets":[{"urn:x-nmos:cap:format:grain_rate":{"enum":[{"numerator":1,"denominator":0}]}}]}`, false)
	f.Fuzz(func(t *testing.T, body string, patch bool) {
		if strings.Contains(body, "scheduled") {
			return
		}
		n, _ := testNMOS(t)
		video := nmosID(n.cfg.NodeID, "sender/cam/video")
		method, path := http.MethodPatch, nmosConnect+"/single/senders/"+video+"/staged"
		if !patch {
			method, path = http.MethodPut, nmosCompat+"/senders/"+video+"/constraints/active"
		}
		if code, b := ask(t, n, method, path, body); code == 0 || !json.Valid([]byte(b)) {
			t.Error(code, b)
		}
	})
}

// A client that announces a body and does not send it must not hold up others.
func TestNMOSSlowClient(t *testing.T) {
	n, _ := testNMOS(t)
	srv := httptest.NewServer(n.Handler())
	defer srv.Close()
	_, ids := ask(t, n, "GET", "/x-nmos/connection/v1.1/single/senders", "")
	id := strings.Trim(strings.Split(ids, ",")[0], "[\"/ \n]")
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "PATCH /x-nmos/connection/v1.1/single/senders/%s/staged HTTP/1.1\r\nHost: x\r\nContent-Length: 50\r\n\r\n", id)
	time.Sleep(200 * time.Millisecond)
	done := make(chan int, 1)
	go func() { code, _ := ask(t, n, "GET", "/x-nmos/node/v1.3/self", ""); done <- code }()
	select {
	case code := <-done:
		if code != 200 {
			t.Error(code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the node waits for the slow client")
	}
}

// IS-05: an activation is carried out also when nothing changed.
func TestActivatedAgain(t *testing.T) {
	var starts [2]atomic.Int32
	start := func(i int) *proc {
		return startProc(context.Background(), procSpec{key: "x", label: "x", command: func(context.Context) (string, []string, error) {
			starts[i].Add(1)
			return "sleep", []string{"60"}, nil
		}})
	}
	r := &running{tr10: start(0), ingest: start(1)} // the sender receives ancillary data
	defer r.tr10.stop()
	defer r.ingest.stop()
	m := &Manager{channels: map[string]*running{"cam": r}}
	waitFor(t, "start", func() bool { return r.tr10.age() > 0 && r.ingest.age() > 0 })
	m.tr10Again("cam", "data", true) // it has only just started
	m.tr10Again("", "video", false)
	for _, p := range []*proc{r.tr10, r.ingest} {
		p.mu.Lock()
		p.started = p.started.Add(-time.Minute)
		p.mu.Unlock()
	}
	m.tr10Again("cam", "video", false) // a sender goes on, see TestSwitchedWhileRunning
	m.tr10Again("cam", "data", true)
	m.tr10Again("cam", "data", true)
	waitFor(t, "second start", func() bool { return starts[0].Load() == 2 && r.tr10.age() > 0 })
	m.tr10Again("cam", "video", true)
	m.tr10Again("cam", "audio", true) // right after the picture
	waitFor(t, "second start of the input", func() bool { return starts[1].Load() == 2 && r.ingest.age() > 0 })
	if n := starts[0].Load(); n != 2 {
		t.Errorf("the sender started %d times", n)
	}
}

// Found by the IPMX test tool: "auto" stayed in the active parameters when the
// stream already had what "auto" stands for.
func TestNMOSToolFindings(t *testing.T) {
	n, _ := testNMOS(t)
	video, recv := nmosID(n.cfg.NodeID, "sender/cam/video"), nmosID(n.cfg.NodeID, "receiver/in/video")
	single := nmosConnect + "/single/senders/" + video
	for range 2 {
		if code, b := ask(t, n, "PATCH", single+"/staged", `{"transport_params":[{"destination_ip":"auto","destination_port":"auto"}],"activation":{"mode":"activate_immediate"}}`); code != 200 {
			t.Fatal(code, b)
		}
		if _, b := ask(t, n, "GET", single+"/active", ""); strings.Contains(b, "auto") || !strings.Contains(b, "239.255.40.1") {
			t.Error("active:", b)
		}
	}
	version := func() string { return n.resources[video].body["caps"].(obj)["version"].(string) }
	v := version()
	n.refresh()
	if v == "" || v != version() {
		t.Error("the abilities of the sender have no steady version")
	}
	ask(t, n, "PATCH", nmosConnect+"/single/receivers/"+recv+"/staged", `{"transport_params":[{"destination_port":6002}],"activation":{"mode":"activate_immediate"}}`)
	if p := n.ends[recv].active.Params[0]["destination_port"]; p != 6002 {
		t.Error("the port of a receiver without a group:", p)
	}
	_, sdp := ask(t, n, "GET", single+"/transportfile", "")
	on, _ := json.Marshal(obj{"sender_id": video, "master_enable": true, "transport_file": obj{"data": sdp, "type": "application/sdp"}, "activation": obj{"mode": "activate_immediate"}})
	staged := nmosConnect + "/single/receivers/" + recv + "/staged"
	ask(t, n, "PATCH", staged, string(on))
	if s := n.resources[recv].body["subscription"].(obj); s["active"] != true || *s["sender_id"].(*string) != video {
		t.Error("connected:", s)
	}
	ask(t, n, "PATCH", staged, `{"master_enable":false,"activation":{"mode":"activate_immediate"}}`)
	if b := string(must(json.Marshal(n.resources[recv].body["subscription"]))); b != `{"active":false,"sender_id":null}` {
		t.Error("switched off:", b)
	}
}
