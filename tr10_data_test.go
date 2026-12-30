package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func dataSDP() string { return buildSDP(sampleStreams()["data"]) }

func TestDataDescription(t *testing.T) {
	text := dataSDP()
	for _, want := range []string{"m=video 5004 RTP/AVP 98\r\n", "a=rtpmap:98 smpte291/90000\r\n", "a=fmtp:98 SSN=ST2110-40:2018; exactframerate=60000/1001; IPMX\r\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("%q is missing in\n%s", want, text)
		}
	}
	// As others write it (RFC 8331 section 4), next to a picture.
	const line = "a=rtpmap:98 smpte291/90000\r\na=fmtp:98 DID_SDID={0x61,0x02};DID_SDID={0x41,0x05};VPID_Code=133\r\n"
	other := strings.Replace(text, text[strings.Index(text, "a=rtpmap"):strings.Index(text, "a=ts-refclk")], line, 1)
	for name, sdp := range map[string]string{"alone": other, "after a picture": buildSDP(sampleStreams()["raw"]) + other[strings.Index(other, "m="):]} {
		s, err := tr10Stream(sdp, "data")
		if err != nil || s.Codec != "smpte291" || s.RateN != 0 || s.Group != "239.3.1.60" {
			t.Errorf("%s: %+v %v", name, s, err)
		}
		if v, err := tr10Stream(sdp, "video"); (err == nil) != (name != "alone") || err == nil && v.Codec != "raw" {
			t.Errorf("%s: the picture is %+v %v", name, v, err)
		}
	}
	if s, err := tr10Stream(strings.Replace(text, "60000/1001", "0/1", 1), "data"); err == nil {
		t.Errorf("%+v", s)
	}
	s, _ := tr10Stream(text, "data")
	if got := strings.Join(tr10StreamArgs(s), " "); got != "--data smpte291 --data-group 239.3.1.60:5004 --data-pt 98 --data-source 10.1.1.60" {
		t.Error(got)
	}
}

// dataNMOS has a channel that passes on what it receives.
func dataNMOS(t *testing.T) (*NMOS, *Manager) {
	t.Helper()
	tr10Ready = true
	t.Cleanup(func() { tr10Ready = false })
	n, m := testNMOS(t)
	l := sampleStreams()
	m.store.cfg.Channels[1].TR10In = TR10Input{Video: TR10Receive{SDP: buildSDP(l["raw"])}, Data: TR10Receive{SDP: dataSDP()}}
	m.tr10Source("in", Program{Width: 1920, Height: 1080, FPS: 25, audioIndex: -1})
	return n, m
}

func (m *Manager) setOutput(t *testing.T, i int, o TR10Output) Channel {
	t.Helper()
	if err := m.store.update(func(c *Config) error { c.Channels[i].TR10 = o; return checkChange(c, c.Channels) }); err != nil {
		t.Fatal(err)
	}
	return m.store.get().Channels[i]
}

// Without a TR-10 input, without a picture or sound to go with, and while the switch is off there is nothing of it.
func TestDataOnlyPassedOn(t *testing.T) {
	n, m := dataNMOS(t)
	send, recv := nmosID(n.cfg.NodeID, "sender/in/data"), nmosID(n.cfg.NodeID, "receiver/in/data")
	raw := TR10Output{Video: "raw", Data: true}
	m.store.cfg.Channels[1].Outputs.HLS = true
	key := ingestKey(m.store.get(), m.store.get().Channels[1], false)
	for _, x := range []struct {
		name    string
		channel int
		o       TR10Output
		there   bool
	}{{"off", 1, TR10Output{Video: "raw"}, false}, {"alone", 1, TR10Output{Data: true}, false}, {"another input", 0, raw, false}, {"on", 1, raw, true}} {
		c := m.setOutput(t, x.channel, x.o)
		in := m.store.get().Channels[1]
		if args, err := tr10DataArgs(m.store.get(), in); err != nil || slices.Contains(args, "--data") != x.there {
			t.Errorf("%s: %v %v", x.name, args, err)
		}
		// The input and so all other outputs have nothing to do with it.
		if _, args, err := tr10ReceiveArgs(m.store.get(), in, true); err != nil || slices.Contains(args, "--data") || ingestKey(m.store.get(), in, false) != key {
			t.Errorf("%s: %v %v", x.name, args, err)
		}
		n.refresh()
		if (n.resources[send] != nil) != x.there || (n.resources[recv] != nil) != x.there {
			t.Errorf("%s: controllers see something else", x.name)
		}
		if groups := tr10Groups(m.store.get().Channels[1]); slices.Contains(groups, "239.3.1.60:5004") != x.there {
			t.Errorf("%s: %v", x.name, groups)
		}
		if (c.TR10.DataGroup != "") != x.there {
			t.Errorf("%s: %+v", x.name, c.TR10)
		}
	}
}

func TestDataResources(t *testing.T) {
	n, m := dataNMOS(t)
	c := m.setOutput(t, 1, TR10Output{Video: "raw", Data: true, FEC: true})
	n.refresh()
	i := m.tr10.describe(m.store.get(), c)["data"]
	if i == nil || i.Group != "239.255.60.1" || i.RateN != 25 || i.Payload != dataPayload || !i.FEC {
		t.Fatalf("%+v", i)
	}
	body := func(kind string) string {
		return string(must(json.Marshal(n.resources[nmosID(n.cfg.NodeID, kind+"/in/data")].body)))
	}
	for kind, want := range map[string][]string{
		"source":   {`"format":"urn:x-nmos:format:data"`, `"grain_rate":{"denominator":1,"numerator":25}`},
		"flow":     {`"format":"urn:x-nmos:format:data"`, `"media_type":"video/smpte291"`},
		"sender":   {`"label":"In Data"`},
		"receiver": {`"format":"urn:x-nmos:format:data"`, `"media_types":["video/smpte291"]`, `"urn:x-nmos:cap:format:media_type":{"enum":["video/smpte291"]}`},
	} {
		b := body(kind)
		for _, w := range want {
			if !strings.Contains(b, w) {
				t.Errorf("%s has no %s: %s", kind, w, b)
			}
		}
		for _, no := range []string{"frame_width", "interlace", "2110TPW", "components"} {
			if strings.Contains(b, no) {
				t.Errorf("%s has %s: %s", kind, no, b)
			}
		}
	}
	const now = `"activation":{"mode":"activate_immediate"}`
	send := nmosConnect + "/single/senders/" + nmosID(n.cfg.NodeID, "sender/in/data") + "/staged"
	if code, b := ask(t, n, "PATCH", send, `{"master_enable":false,"transport_params":[{"destination_ip":"239.9.9.8"}],`+now+`}`); code != 200 {
		t.Fatal(code, b)
	}
	if o := m.store.get().Channels[1].TR10; !o.DataOff || o.VideoOff || o.DataGroup != "239.9.9.8:5004" {
		t.Errorf("%+v", o)
	}
	recv := nmosConnect + "/single/receivers/" + nmosID(n.cfg.NodeID, "receiver/in/data") + "/staged"
	connect := func(sdp string) int {
		q := must(json.Marshal(obj{"master_enable": true, "transport_file": obj{"data": sdp, "type": "application/sdp"}, "activation": obj{"mode": "activate_immediate"}}))
		code, _ := ask(t, n, "PATCH", recv, string(q))
		return code
	}
	if code := connect(buildSDP(sampleStreams()["raw"])); code == 200 {
		t.Error("a picture was taken for ancillary data")
	}
	if code := connect(strings.ReplaceAll(dataSDP(), "239.3.1.60", "239.3.1.61")); code != 200 {
		t.Error("not connected:", code)
	}
	if g := tr10Groups(m.store.get().Channels[1]); !slices.Contains(g, "239.3.1.61:5004") {
		t.Error(g)
	}
}

// What the helpers are started with.
func TestDataCommand(t *testing.T) {
	_, m := dataNMOS(t)
	m.engine = newEngine(m.store, nil, t.TempDir())
	var problem string
	command := func(o TR10Output, info Program) (send, receive, ffmpeg string) {
		t.Helper()
		c := m.setOutput(t, 1, o)
		m.engine.ready, m.engine.readyAt = map[string]bool{mainPath(c.ID): true}, time.Now()
		r := &running{live: true, info: &info}
		_, args, err := m.tr10Spec("k", m.store.get(), c, r).command(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		problem = r.noData
		parts := strings.SplitN(strings.Join(args, " "), " -- ", 3)
		if len(parts) != 3 {
			t.Fatal(args)
		}
		return parts[0], parts[1], parts[2]
	}
	hd := Program{Video: "rawvideo", Width: 1920, Height: 1080, FPS: 25, PixFmt: "yuv422p10le", audioIndex: -1, ndi: true}
	send, receive, _ := command(TR10Output{Video: "raw", Data: true, FEC: true}, hd)
	for _, want := range []string{"--data smpte291 --data-group 239.255.60.1:5004 --data-given --data-fec", "--rate 25/1"} {
		if !strings.Contains(send, want) || strings.Contains(send, "--reshaped") {
			t.Errorf("no %s in %s", want, send)
		}
	}
	if !strings.Contains(receive, "--data smpte291") || !strings.HasSuffix(receive, "--pass-data") {
		t.Error(receive)
	}
	sd := hd
	sd.Width, sd.Height = 720, 576
	if send, _, _ := command(TR10Output{Video: "raw", Data: true}, sd); !strings.Contains(send, "--reshaped") {
		t.Error(send)
	}
	// A controller switched the picture off, and only the data goes on.
	send, _, ffmpeg := command(TR10Output{Video: "raw", VideoOff: true, Data: true}, hd)
	if strings.Contains(send, "--video ") || !strings.Contains(send, "--rate 25/1") || !strings.HasSuffix(ffmpeg, "-c copy -f null -") {
		t.Error(send, ffmpeg)
	}
	// The channel has no sound, and that does not keep the data.
	if send, _, ffmpeg := command(TR10Output{Audio: true, Data: true}, hd); strings.Contains(send, "--audio ") || !strings.Contains(send, "--data ") || !strings.HasSuffix(ffmpeg, "-f null -") {
		t.Error(send, ffmpeg)
	}
	send, receive, _ = command(TR10Output{Video: "raw", Data: true, DataOff: true}, hd)
	if strings.Contains(send, "--data") || strings.Contains(receive, "--pass-data") || !strings.Contains(receive, "--data ") {
		t.Error(send, receive) // received all the same, for the reports to controllers
	}
	// One that cannot be used does not stop the picture.
	connect := func(r TR10Receive) { m.store.cfg.Channels[1].TR10In.Data = r }
	connect(TR10Receive{SDP: dataSDP(), Group2: "239.3.1.61:5004"}) // only over a second port, which there is not
	send, receive, _ = command(TR10Output{Video: "raw", Data: true}, hd)
	if problem == "" || !strings.Contains(send, "--video raw") || !strings.Contains(send, "--data ") || strings.Contains(send, "--data-given") || strings.Contains(receive, "data") {
		t.Error(problem, send, receive)
	}
	if v, _, _ := m.tr10.health.look(inputPlace("in", "data"), time.Now()); v.why != problem {
		t.Error("controllers hear", v)
	}
	connect(TR10Receive{SDP: dataSDP()})
	if command(TR10Output{Video: "raw", Data: true}, hd); problem != "" {
		t.Error(problem)
	}
	// Nothing is connected: receivers get empty packets.
	connect(TR10Receive{})
	send, receive, _ = command(TR10Output{Video: "raw", Data: true}, hd)
	if !strings.Contains(send, "--data smpte291") || strings.Contains(send, "--data-given") || strings.Contains(receive, "data") || problem != "" {
		t.Error(send, receive, problem)
	}
}
