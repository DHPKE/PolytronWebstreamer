package main

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

const (
	testKeyID  = "0001020304050607"
	testSecret = "000102030405060708090a0b0c0d0e0f"
)

// The values of TR-10-13 section 19, and of NIST SP 800-38B.
func TestStreamKeys(t *testing.T) {
	p := Privacy{KeyGenerator: "52bbbea2b2cdc7ddbb18c23becd3c753", KeyVersion: "007c84b5", IV: "f86c85e76cc45e50"}
	if k, err := p.key(testSecret); err != nil || k != "650132d60b2700cd2aa3e25f24aa8980" {
		t.Error(k, err)
	}
	unhex := func(s string) []byte { return must(hex.DecodeString(s)) }
	long := "ab2a4ab04bd61219d37a91abf6f94ab124a7938740218f8b81501ea437e0bc2c21a8e9af2be7bee3b1c553f9ccaaf40e3dc19374c6"
	for message, want := range map[string]string{
		long: "dee53f79ac29628644d01783b5b3c0b7",
	} {
		if got := hex.EncodeToString(cmacAES(unhex(testSecret), unhex(message))); got != want {
			t.Error(got)
		}
	}
	nist := unhex("2b7e151628aed2a6abf7158809cf4f3c")
	text := unhex("6bc1bee22e409f96e93d7e117393172aae2d8a571e03ac9c9eb76fac45af8e5130c81c46a35ce411e5fbc1191a0a52eff69f2445df4f9b17ad2b417be66c3710")
	for n, want := range map[int]string{0: "bb1d6929e95937287fa37d129b756746", 16: "070a16b46b4d4144f79bdd9dd04a287c",
		40: "dfa66747de9ae63030ca32611497c827", 64: "51f0bebf7e3b9d92fc49741779363cfe"} {
		if got := hex.EncodeToString(cmacAES(nist, text[:n])); got != want {
			t.Error(n, got)
		}
	}
	for _, bad := range []Privacy{{}, {KeyGenerator: "52", KeyVersion: "007c84b5", IV: p.IV}, {KeyGenerator: p.KeyGenerator, KeyVersion: p.KeyVersion}} {
		if _, err := bad.key(testSecret); err == nil {
			t.Errorf("%+v", bad)
		}
	}
	if _, err := p.key(""); err == nil {
		t.Error("a stream key without a secret")
	}
}

func TestPrivacyDescription(t *testing.T) {
	p := Privacy{Protocol: "RTP", Mode: "AES-128-CTR", IV: "7015359753a652a7", KeyGenerator: "fb1b6b3edb235db27551821f253b1c53",
		KeyVersion: "90bb579f", KeyID: testKeyID, Full: 1, Short: 2}
	for name, s := range sampleStreams() {
		s.Encrypted, s.Privacy = true, p
		got, err := parseSDP(buildSDP(s))
		if err != nil || len(got) != 1 || !reflect.DeepEqual(got[0], s) {
			t.Errorf("%s: %+v %v", name, got, err)
			continue
		}
		if err := got[0].refused(true, []string{testKeyID}); err != nil {
			t.Error(name, err)
		}
	}
	s := sampleStreams()["raw"]
	s.Encrypted, s.Privacy = true, p
	good := buildSDP(s)
	for old, bad := range map[string]string{"protocol=RTP;": "protocol=RTP_KV;", "mode=AES-128-CTR;": "mode=ECDH_AES-128-CTR;", "PEP-Full": "X", "extmap:2/": "extmap:1/",
		"extmap:1/": "extmap:15/", "a=privacy:": "a=privacy: x;", "key_id=" + testKeyID: "key_id=0001020304050608", testKeyID: "", "a=extmap:1": "a=hkep:1\r\na=extmap:1"} {
		got, err := tr10Stream(strings.Replace(good, old, bad, 1), "video")
		if err != nil || !got.Encrypted || got.refused(true, []string{testKeyID}) == nil && old != "a=privacy:" {
			t.Errorf("%s: %+v %v", bad, got.Privacy, err)
		}
	}
	got, _ := tr10Stream(good, "video")
	if got.refused(false, []string{testKeyID}) == nil || got.refused(true, nil) == nil {
		t.Error("taken by an input for other streams, or without the key")
	}
	clear := s
	clear.Encrypted = false
	if clear.refused(true, []string{testKeyID}) == nil {
		t.Error("a stream in clear was taken by an input for encrypted ones")
	}
	// In the session part, other order, capital letters.
	moved := strings.Replace(strings.Replace(good, p.sdp(), "", 1), "t=0 0\r\n", "t=0 0\r\n"+p.sdp(), 1)
	moved = strings.Replace(moved, p.KeyGenerator, strings.ToUpper(p.KeyGenerator), 1)
	if got, err := tr10Stream(moved, "video"); err != nil || got.Privacy != p {
		t.Errorf("%+v %v", got.Privacy, err)
	}
}

func TestKeySettings(t *testing.T) {
	old := []TR10Key{{testKeyID, testSecret}}
	for _, x := range []struct {
		keys []TR10Key
		ok   bool
	}{
		{nil, true}, {[]TR10Key{}, true}, {[]TR10Key{{ID: testKeyID}}, true}, {[]TR10Key{{"00 01 02 03 0A 0B 0C 0D", strings.ToUpper(testSecret)}}, true},
		{[]TR10Key{{ID: "0001020304050609"}}, false}, {[]TR10Key{{"1", testSecret}}, false}, {[]TR10Key{{testKeyID, "12"}}, false},
		{[]TR10Key{{testKeyID, testSecret + testSecret}}, false}, {[]TR10Key{{testKeyID, testSecret}, {testKeyID, testSecret}}, false},
	} {
		c := TR10Config{Keys: x.keys}
		if err := c.newKeys(old); (err == nil) != x.ok {
			t.Errorf("%+v: %v", x.keys, err)
		} else if err != nil && strings.Contains(err.Error(), testSecret) {
			t.Error("the message contains the key")
		} else if x.keys == nil && len(c.Keys) != 1 {
			t.Error("settings without keys removed them")
		}
	}
	cfg := Config{TR10: TR10Config{Keys: old}, Channels: []Channel{{Name: "A", TR10: TR10Output{Video: "jxs", KeyID: testKeyID}}}}
	if err := checkKeys(&cfg); err != nil {
		t.Error(err)
	}
	cfg.TR10.Keys = nil
	if checkKeys(&cfg) == nil {
		t.Error("a key in use was removed")
	}
	cfg.Channels[0].TR10.KeyID, cfg.Channels[0].TR10In.Encrypted = "", true
	if err := checkKeys(&cfg); err != nil {
		t.Error("settings of an input that is not used:", err)
	}
	cfg.Channels[0].URL = tr10Scheme
	if checkKeys(&cfg) == nil {
		t.Error("an input for encrypted streams without a key")
	}
	if b, _ := json.Marshal((TR10Config{Keys: old}).view()); strings.Contains(string(b), testSecret) || !strings.Contains(string(b), testKeyID) {
		t.Errorf("%s", b)
	}
}

// testPEP is testNMOS with a key: the channel "cam" sends encrypted, "in" receives.
func testPEP(t *testing.T) (*NMOS, *Manager) {
	n, m := testNMOS(t)
	pepDir, pepKept = t.TempDir(), newPEPMemory("")
	defer func(old bool) { t.Cleanup(func() { tr10PEP = old }) }(tr10PEP)
	tr10PEP = true
	m.store.update(func(c *Config) error {
		c.TR10.Keys = []TR10Key{{testKeyID, testSecret}, {"ffffffffffffffff", strings.Repeat("ab", 16)}}
		c.Channels[0].TR10.KeyID, c.Channels[1].TR10In.Encrypted = testKeyID, true
		return nil
	})
	n.refresh()
	return n, m
}

func TestEncryptedSender(t *testing.T) {
	_, m := testPEP(t)
	cfg := m.store.get()
	c := cfg.Channels[0]
	v, a := m.tr10.describe(cfg, c)
	if !v.Encrypted || !a.Encrypted || v.Privacy.IV == a.Privacy.IV || v.Privacy.KeyID != testKeyID {
		t.Fatalf("%+v %+v", v, a)
	}
	args, err := m.tr10.sendKeys(cfg, c, "video", "audio")
	if err != nil || len(args) != 4 || args[0] != "--video-key" {
		t.Fatal(args, err)
	}
	b, _ := os.ReadFile(args[1])
	st, _ := os.Stat(args[1])
	if key, _ := v.Privacy.key(testSecret); string(b) != fmt.Sprintf("%s %s 1 2 00 0000000000000000\n", key, v.Privacy.IV) || st.Mode().Perm() != 0o600 {
		t.Errorf("%s %v", b, st.Mode())
	}
	// The helper notes how far it has counted; starting it again must not undo that.
	os.WriteFile(args[1], []byte("counted"), 0o600)
	mark := m.tr10.sendMark(cfg, c)
	again, _ := m.tr10.sendKeys(cfg, c, "video", "audio")
	if b, _ := os.ReadFile(args[1]); string(b) != "counted" || again[1] != args[1] || m.tr10.sendMark(cfg, c) != mark {
		t.Error("a new start changed the key file")
	}
	// Switched off and on, and another value of the key: a new version each time, and new files.
	seen := map[string]bool{v.Privacy.KeyVersion: true}
	for i, change := range []func(){
		func() { c.TR10.VideoOff = true; m.tr10.describe(cfg, c); c.TR10.VideoOff = false },
		func() { os.RemoveAll(pepDir); os.Mkdir(pepDir, 0o700) }, // nobody knows how far it has counted
		func() { cfg.TR10.Keys = []TR10Key{{testKeyID, strings.Repeat("01", 16)}} },
		func() {
			cfg.TR10.Keys = append(cfg.TR10.Keys, TR10Key{"1111111111111111", testSecret})
			c.TR10.KeyID = "1111111111111111"
		},
	} {
		change()
		w, _ := m.tr10.describe(cfg, c)
		now, err := m.tr10.sendKeys(cfg, c, "video")
		if seen[w.Privacy.KeyVersion] || err != nil || now[1] == args[1] || m.tr10.sendMark(cfg, c) == mark {
			t.Error(i, w.Privacy, now, err)
		}
		seen[w.Privacy.KeyVersion], mark = true, m.tr10.sendMark(cfg, c)
	}
	if left, _ := filepath.Glob(filepath.Join(pepDir, "out-*")); len(left) != 1 { // the sound has not started again
		t.Error("old key files stay:", left)
	}
	// Whatever is missing, nothing goes out in clear.
	cfg.TR10.Keys = nil
	if _, err := m.tr10.sendKeys(cfg, c, "video"); err == nil {
		t.Error("sending without the key")
	}
	tr10PEP = false
	if _, err := m.tr10.sendKeys(cfg, c, "video"); err == nil {
		t.Error("sending with a helper that cannot encrypt")
	}
	c.TR10.KeyID = ""
	if args, err := m.tr10.sendKeys(cfg, c, "video"); err != nil || args != nil {
		t.Error(args, err)
	}
}

// After a restart a sender goes on with its key, and never with a counter that was used.
func TestEncryptionSurvivesRestart(t *testing.T) {
	_, m := testPEP(t)
	cfg, dir := m.store.get(), t.TempDir()
	c := cfg.Channels[0]
	t.Setenv("RUNTIME_DIRECTORY", "")
	defer func(old string) { machineID = old }(machineID)
	machineID = filepath.Join(t.TempDir(), "machine-id")
	os.WriteFile(machineID, []byte("0123456789abcdef0123456789abcdef\n"), 0o600)
	file := filepath.Join(dir, "tr10-streams.json")
	start := func() (Privacy, string) { // a new server
		t.Helper()
		if err := setupKeyDir(dir); err != nil {
			t.Fatal(err)
		}
		s := &tr10Senders{}
		args, err := s.sendKeys(cfg, c, "video")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(args[1])
		s.mu.Lock()
		defer s.mu.Unlock()
		p, _ := s.privacy(cfg, c, "video")
		return p, strings.Fields(string(b))[5]
	}
	first, at := start()
	if at != "0000000000000000" {
		t.Error("a new key does not start at 0:", at)
	}
	for _, want := range []string{"0010000000000000", "0020000000000000"} {
		if p, at := start(); p != first || at != want {
			t.Error(p, first, at)
		}
	}
	if b, _ := os.ReadFile(file); strings.Contains(string(b), testSecret) || !strings.Contains(string(b), first.IV) {
		t.Errorf("%s", b)
	}
	cfg.TR10.Keys = []TR10Key{{testKeyID, strings.Repeat("01", 16)}} // another key: from 0 again
	if p, at := start(); p.KeyVersion == first.KeyVersion || at != "0000000000000000" {
		t.Error(p, at)
	}
	if _, at := start(); at != "0010000000000000" {
		t.Error(at)
	}
	// Whenever the last run is not known for certain, everything is new.
	good, _ := os.ReadFile(file)
	for name, text := range map[string]string{"damaged": string(good[:len(good)/2]), "nothing": "", "other machine": strings.Replace(string(good), pepKept.Machine, "0123456789abcdef", 1),
		"too many starts": strings.Replace(string(good), `"Run":4`, `"Run":2000`, 1), "null": strings.Replace(string(good), `"cam/video":{`, `"x":null,"cam/video":{`, 1)} {
		before := pepKept.Generator
		if text == string(good) {
			t.Fatal(name, "changes nothing in", text)
		}
		os.WriteFile(file, []byte(text), 0o600)
		if p, at := start(); p.KeyGenerator == before || at != "0000000000000000" {
			t.Error(name, p, at)
		}
	}
	// A machine without an ID cannot tell a copy from its own.
	os.Rename(machineID, machineID+"-")
	os.WriteFile(file, good, 0o600)
	for range 2 {
		before := pepKept.Generator
		if p, _ := start(); p.KeyGenerator == before {
			t.Error("the keys of a machine that is not known are kept")
		}
	}
	os.Rename(machineID+"-", machineID)
	// The run cannot be written down.
	os.WriteFile(file, good, 0o600)
	before := string(good)
	os.Mkdir(file+".tmp", 0o700)
	os.WriteFile(file+".tmp/x", nil, 0o600)
	if p, at := start(); strings.Contains(before, p.KeyGenerator) || at != "0000000000000000" {
		t.Error(p, at)
	}
}

// A new version that cannot be saved comes again after a restart. It must not mean the same key stream.
func TestEncryptionNotSaved(t *testing.T) {
	_, m := testPEP(t)
	cfg, dir := m.store.get(), t.TempDir()
	c := cfg.Channels[0]
	t.Setenv("RUNTIME_DIRECTORY", "")
	defer func(old string) { machineID = old }(machineID)
	machineID = filepath.Join(t.TempDir(), "machine-id")
	os.WriteFile(machineID, []byte("0123456789abcdef0123456789abcdef\n"), 0o600)
	seen := map[Privacy]bool{}
	next := func(s *tr10Senders) Privacy { // off and on
		s.mu.Lock()
		defer s.mu.Unlock()
		c.TR10.VideoOff = true
		s.privacy(cfg, c, "video")
		c.TR10.VideoOff = false
		p, _ := s.privacy(cfg, c, "video")
		return p
	}
	setupKeyDir(dir)
	next(&tr10Senders{})
	tmp := filepath.Join(dir, "tr10-streams.json.tmp")
	for range 3 {
		os.Mkdir(tmp, 0o700)
		os.WriteFile(filepath.Join(tmp, "x"), nil, 0o600)
		p := next(&tr10Senders{})
		if seen[p] {
			t.Error("the same key, start value and counter twice:", p)
		}
		seen[p] = true
		os.RemoveAll(tmp)
		if err := setupKeyDir(dir); err != nil {
			t.Fatal(err)
		}
	}
}

// Somebody who read the settings before a change must not undo it.
func TestEncryptionOldSettings(t *testing.T) {
	_, m := testPEP(t)
	m.tr10.now = m.store.get
	old := m.store.get()
	old.Channels[0].TR10.VideoOff = true
	was, _ := m.tr10.describe(m.store.get(), m.store.get().Channels[0])
	version := was.Privacy.KeyVersion
	m.tr10.sendMark(old, old.Channels[0])
	if now, _ := m.tr10.describe(m.store.get(), m.store.get().Channels[0]); now.Privacy.KeyVersion != version {
		t.Error("an old state of the settings gave the stream a new key")
	}
	old = m.store.get()
	m.store.update(func(c *Config) error { c.Channels[0].TR10.KeyID = ""; return nil })
	if args, err := m.tr10.sendKeys(old, old.Channels[0], "video"); err == nil {
		t.Error(args)
	}
	// Channels that are gone are forgotten, those that are there not.
	pepKept.Streams["gone/video"] = &pepSender{}
	m.store.update(func(c *Config) error { c.Channels[0].TR10.KeyID = "ffffffffffffffff"; return nil })
	m.tr10.sendMark(m.store.get(), m.store.get().Channels[0])
	if pepKept.Streams["gone/video"] != nil || pepKept.Streams["cam/video"] == nil || pepKept.Streams["cam/audio"] == nil {
		t.Error(pepKept.Streams)
	}
}

func TestEncryptedNMOS(t *testing.T) {
	n, m := testPEP(t)
	id := func(what string) string { return nmosID(n.cfg.NodeID, what) }
	send, recv := nmosConnect+"/single/senders/"+id("sender/cam/video"), nmosConnect+"/single/receivers/"+id("receiver/in/video")
	params := func(path string) map[string]any {
		_, b := ask(t, n, "GET", path, "")
		var x struct {
			P []map[string]any `json:"transport_params"`
		}
		json.Unmarshal([]byte(b), &x)
		return x.P[0]
	}
	if n.resources[id("sender/cam/video")].body["privacy"] != true {
		t.Error("the sender does not say that it is encrypted")
	}
	on := `{"master_enable":true,"activation":{"mode":"activate_immediate"}}`
	off := `{"master_enable":false,"activation":{"mode":"activate_immediate"}}`
	before := params(send + "/active")["ext_privacy_key_version"]
	for _, q := range []string{on, off, on} {
		if code, b := ask(t, n, "PATCH", send+"/staged", q); code != 200 {
			t.Fatal(code, b)
		}
		_, sdp := ask(t, n, "GET", send+"/transportfile", "")
		active, staged := params(send+"/active"), params(send+"/staged")
		_, limits := ask(t, n, "GET", send+"/constraints", "")
		version := fmt.Sprint(active["ext_privacy_key_version"])
		if staged["ext_privacy_key_version"] != version || !strings.Contains(sdp, "key_version="+version+";") || !strings.Contains(limits, version) {
			t.Errorf("SDP, active, staged and constraints differ: %v %v\n%s", active, staged, sdp)
		}
	}
	after := params(send + "/active")["ext_privacy_key_version"]
	if before == after {
		t.Error("switched off and on with the same key version")
	}
	ask(t, n, "PATCH", send+"/staged", on)
	if again := params(send + "/active")["ext_privacy_key_version"]; again != after {
		t.Error("activated again: the key changed, but the helper may still run")
	}
	for _, bad := range []string{"ext_privacy_protocol", "ext_privacy_mode", "ext_privacy_iv", "ext_privacy_key_id", "ext_privacy_ecdh_curve"} {
		if code, _ := ask(t, n, "PATCH", send+"/staged", `{"transport_params":[{"`+bad+`":"NULL1"}]}`); code != 400 {
			t.Error(bad, code)
		}
	}
	if code, _ := ask(t, n, "PATCH", send+"/staged", `{"transport_params":[{"ext_privacy_protocol":"NULL"}]}`); code != 400 {
		t.Error("a controller switched the encryption off")
	}

	_, sdp := ask(t, n, "GET", send+"/transportfile", "")
	connect := func(sdp string, more obj) (int, string) {
		q := obj{"master_enable": true, "transport_file": obj{"data": sdp, "type": "application/sdp"}, "activation": obj{"mode": "activate_immediate"}}
		if more != nil {
			q["transport_params"] = []obj{more}
		}
		return ask(t, n, "PATCH", recv+"/staged", string(must(json.Marshal(q))))
	}
	if code, b := connect(sdp, nil); code != 200 {
		t.Fatal(code, b)
	}
	if got := params(recv + "/active"); got["ext_privacy_key_version"] != after || got["ext_privacy_key_id"] != testKeyID {
		t.Error("the receiver does not take the values of the description", got)
	}
	in := m.store.get().Channels[1].TR10In
	if s, err := in.Video.stream("video"); err != nil || s.refused(true, []string{testKeyID}) != nil || s.Privacy.KeyVersion != after {
		t.Errorf("%+v %v", s.Privacy, err)
	}
	// The parameters come before the description.
	if code, b := connect(sdp, obj{"ext_privacy_iv": "AAAABBBBCCCCDDDD", "ext_privacy_key_id": "ffffffffffffffff"}); code != 200 {
		t.Fatal(code, b)
	}
	if s, _ := m.store.get().Channels[1].TR10In.Video.stream("video"); s.Privacy.IV != "aaaabbbbccccdddd" || s.Privacy.KeyID != "ffffffffffffffff" || s.Privacy.KeyVersion != after {
		t.Errorf("%+v", s.Privacy)
	}
	plain := buildSDP(sampleStreams()["h264"])
	for name, bad := range map[string]string{"in clear": plain, "unknown key": strings.Replace(sdp, testKeyID, "1234123412341234", 1), "other mode": strings.Replace(sdp, "AES-128-CTR", "AES-256-CTR", 1)} {
		if code, b := connect(bad, nil); code != 400 {
			t.Error(name, code, b)
		}
	}
	if code, _ := connect(sdp, obj{"ext_privacy_key_id": "1234123412341234"}); code != 400 {
		t.Error("a key that is not there:", code)
	}

	incomplete := regexp.MustCompile(` iv=\w+;`).ReplaceAllString(sdp, "")
	if code, _ := connect(incomplete, nil); code != 400 {
		t.Error("a description without a start value:", code)
	}
	// Its key was removed while it was off: switching on says so, and does not take another key.
	if code, b := connect(sdp, nil); code != 200 {
		t.Fatal(code, b)
	}
	ask(t, n, "PATCH", recv+"/staged", off)
	m.store.update(func(c *Config) error { c.TR10.Keys = c.TR10.Keys[1:]; return nil })
	n.refresh()
	if code, b := ask(t, n, "PATCH", recv+"/staged", on); code != 400 || !strings.Contains(b, testKeyID) {
		t.Error(code, b)
	}
	m.store.update(func(c *Config) error { c.TR10.Keys = []TR10Key{{testKeyID, testSecret}}; return nil })
	n.refresh()

	// The receiver of a channel without encryption, and the abilities of both.
	caps := func() string {
		return string(must(json.Marshal(n.resources[id("receiver/in/video")].body["caps"])))
	}
	if !strings.Contains(caps(), `"urn:x-nmos:cap:transport:privacy":{"enum":[true]}`) {
		t.Error(caps())
	}
	m.store.update(func(c *Config) error { c.Channels[1].TR10In.Encrypted = false; return nil })
	n.refresh()
	if !strings.Contains(caps(), `"urn:x-nmos:cap:transport:privacy":{"enum":[false]}`) {
		t.Error(caps())
	}
	for _, path := range []string{"/active", "/staged"} {
		if _, there := params(recv + path)["ext_privacy_iv"]; there {
			t.Error("parameters about encryption stay in", path)
		}
	}
	if code, _ := connect(sdp, nil); code != 400 {
		t.Error("an encrypted stream where only others may come:", code)
	}
	if code, b := connect(plain, nil); code != 200 {
		t.Error(code, b)
	}
}

// A server that starts with encrypted channels.
func TestEncryptedFromTheStart(t *testing.T) {
	n, _ := testPEP(t)
	n.mu.Lock()
	n.ends, n.resources = map[string]*endpoint{}, map[string]*resource{}
	n.mu.Unlock()
	n.refresh()
	for _, x := range []string{"sender/cam/video", "receiver/in/audio"} {
		e := n.ends[nmosID(n.cfg.NodeID, x)]
		if e == nil || e.active.Params[0]["ext_privacy_key_id"] != testKeyID || e.staged.Params[0]["ext_privacy_key_id"] != testKeyID {
			t.Errorf("%s: %+v", x, e)
		}
	}
}

// The secret keys stay in the settings.
func TestKeysStayHidden(t *testing.T) {
	n, m := testPEP(t)
	texts := map[string]string{"settings": string(must(json.Marshal(m.store.get().TR10.view())))}
	for _, id := range n.order {
		b, _ := json.Marshal(n.resources[id].body)
		texts["NMOS "+id] = string(b)
	}
	for _, e := range []string{"active", "staged", "constraints"} {
		_, texts[e] = ask(t, n, "GET", nmosConnect+"/single/senders/"+nmosID(n.cfg.NodeID, "sender/cam/video")+"/"+e, "")
	}
	cfg := m.store.get()
	v, _ := m.tr10.describe(cfg, cfg.Channels[0])
	key, _ := v.Privacy.key(testSecret)
	args, _ := m.tr10.sendKeys(cfg, cfg.Channels[0], "video", "audio")
	texts["arguments"] = strings.Join(args, " ")
	for name, text := range texts {
		if strings.Contains(strings.ToLower(text), testSecret) || strings.Contains(text, key) {
			t.Error(name, "contains a key")
		}
	}
}
