package main

// Encryption of TR-10 streams with the Privacy Encryption Protocol (VSF
// TR-10-13; with NMOS: AMWA BCP-005-03): protocol RTP, mode AES-128-CTR, keys
// of 128 bits that both devices get beforehand (pre-shared keys, PSK).
//
// The key of a stream follows from the pre-shared key and values that the
// description (SDP) names openly. The server works it out and hands it to the
// helper in a file only the server can read: command lines are public.
//
// A stream meant to be encrypted is never sent in clear, whatever is missing.

import (
	"bytes"
	"cmp"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	pepProtocol = "RTP"
	pepMode     = "AES-128-CTR"
	pepFull     = "urn:ietf:params:rtp-hdrext:PEP-Full-IV-Counter"
	pepShort    = "urn:ietf:params:rtp-hdrext:PEP-Short-IV-Counter"
)

// TR10Key is a pre-shared key. The secret never leaves the server again.
type TR10Key struct {
	ID     string `json:"id"`               // 16 hexadecimal digits
	Secret string `json:"secret,omitempty"` // 32 hexadecimal digits
}

// Privacy is what a description says about the encryption, all in lower case hexadecimal digits.
type Privacy struct {
	Protocol     string `json:"protocol"`
	Mode         string `json:"mode"`
	IV           string `json:"iv"`
	KeyGenerator string `json:"keyGenerator"`
	KeyVersion   string `json:"keyVersion"`
	KeyID        string `json:"keyID"`
	Full, Short  int    `json:"-"` // numbers of the header extensions with the counters
}

// Set once by detectTR10: the helper can encrypt.
var tr10PEP bool

// pepMemory is what the server keeps about the streams it encrypts, so that
// receivers go on by themselves after a restart or a power cut (TR-10-13
// section 13 allows it). No counter may come twice with the same key.
// Therefore each start of the server has a range of the counter of its own:
// Run is written to the disk before anything is encrypted.
type pepMemory struct {
	Machine   string // a copy on another machine must not count in the same range; empty: not known
	Generator string
	Run       uint64
	Streams   map[string]*pepSender // by channel and kind
	path      string
}

// A range has 2^52 blocks of 16 bytes: seven years at 2.5 Gbit/s. After
// pepRuns starts all keys are made anew.
const (
	pepRange = 52
	pepRuns  = 2000
)

var machineID = "/etc/machine-id"

var pepKept = newPEPMemory("")

func newPEPMemory(path string) *pepMemory {
	id, _ := os.ReadFile(machineID)
	sum := sha256.Sum256(append([]byte("tr10|"), id...))
	m := ""
	if len(bytes.TrimSpace(id)) >= 16 {
		m = hex.EncodeToString(sum[:8])
	}
	return &pepMemory{Machine: m, Generator: randomHex(16), Streams: map[string]*pepSender{}, path: path}
}

// loadPEPMemory begins a new run.
func loadPEPMemory(path string) *pepMemory {
	fresh := newPEPMemory(path)
	b, err := os.ReadFile(path)
	if err != nil {
		return fresh // written with the first stream
	}
	old := &pepMemory{path: path}
	if json.Unmarshal(b, old) != nil || old.Machine != fresh.Machine || old.Machine == "" || !hexOf(old.Generator, 16) || old.Run >= pepRuns {
		return fresh
	}
	for _, s := range old.Streams {
		if s == nil || !hexOf(s.IV, 8) || s.Born > old.Run {
			return fresh
		}
	}
	if old.Streams == nil {
		old.Streams = map[string]*pepSender{}
	}
	old.Run++
	if err := old.save(); err != nil {
		log.Printf("TR-10: encrypted streams get new keys, the receivers must be connected again: %v", err)
		return fresh
	}
	return old
}

func hexOf(s string, bytes int) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == bytes
}

func (k *pepMemory) save() error {
	if k.path == "" {
		return nil
	}
	b, err := json.Marshal(k)
	if err != nil {
		return err
	}
	return writeFile(k.path, b)
}

// ---- the key of a stream ----

// cmacAES is AES-CMAC (NIST SP 800-38B).
func cmacAES(key, message []byte) []byte {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err) // the length of the key was checked
	}
	double := func(b []byte) []byte {
		out, carry := make([]byte, 16), byte(0)
		for i := 15; i >= 0; i-- {
			out[i], carry = b[i]<<1|carry, b[i]>>7
		}
		out[15] ^= 0x87 * carry
		return out
	}
	zero := make([]byte, 16)
	block.Encrypt(zero, zero)
	sub := double(zero)
	padded := slices.Clone(message)
	if len(message) == 0 || len(message)%16 != 0 {
		sub = double(sub)
		padded = append(padded, 0x80)
		padded = append(padded, make([]byte, (16-len(padded)%16)%16)...)
	}
	last := padded[len(padded)-16:]
	for i := range last {
		last[i] ^= sub[i]
	}
	cipher.NewCBCEncrypter(block, make([]byte, 16)).CryptBlocks(padded, padded)
	return padded[len(padded)-16:]
}

// key works out the key of a stream (TR-10-13 section 12).
func (p Privacy) key(secret string) (string, error) {
	psk, err := hex.DecodeString(secret)
	rest, err2 := hex.DecodeString("ab" + p.KeyGenerator + p.KeyVersion)
	if err != nil || err2 != nil || len(psk) != 16 || len(rest) != 21 || len(p.IV) != 16 {
		return "", errPrivacy
	}
	return hex.EncodeToString(cmacAES(psk, rest)), nil
}

// ---- settings ----

var (
	pepIDPattern     = regexp.MustCompile(`^[0-9a-f]{16}$`)
	pepSecretPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

func hexText(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), "")) }

// newKeys checks the keys a person entered. A known one comes without its secret, and nil means that nothing changed.
func (t *TR10Config) newKeys(old []TR10Key) error {
	if t.Keys == nil {
		t.Keys = old
		return nil
	}
	if len(t.Keys) > 100 {
		return errors.New("there can be 100 keys")
	}
	seen := map[string]bool{}
	for i := range t.Keys {
		k := &t.Keys[i]
		if k.ID = hexText(k.ID); !pepIDPattern.MatchString(k.ID) {
			return errors.New("the ID of a key has 16 hexadecimal digits (0 to 9, A to F)")
		}
		if seen[k.ID] {
			return fmt.Errorf("the key ID %s is there twice", k.ID)
		}
		seen[k.ID] = true
		if k.Secret = hexText(k.Secret); k.Secret == "" {
			for _, o := range old {
				if o.ID == k.ID {
					k.Secret = o.Secret
				}
			}
			if k.Secret == "" {
				return fmt.Errorf("the key %s has no value", k.ID)
			}
		} else if len(k.Secret) == 64 || len(k.Secret) == 128 {
			return errors.New("keys of 256 and 512 bits are not supported, only 128 bits (32 hexadecimal digits)")
		} else if !pepSecretPattern.MatchString(k.Secret) {
			return errors.New("a key has 32 hexadecimal digits (128 bits)")
		}
	}
	return nil
}

func (t TR10Config) secret(id string) string {
	for _, k := range t.Keys {
		if k.ID == id {
			return k.Secret
		}
	}
	return ""
}

func (t TR10Config) keyIDs() []string {
	var list []string
	for _, k := range t.Keys {
		list = append(list, k.ID)
	}
	return list
}

// view is for browsers: with the IDs of the keys, but not the keys.
func (t TR10Config) view() TR10Config {
	keys := []TR10Key{}
	for _, k := range t.Keys {
		keys = append(keys, TR10Key{ID: k.ID})
	}
	t.Keys = keys
	return t
}

// checkKeys refuses settings in which a channel needs a key that is not there.
func checkKeys(cfg *Config) error {
	for _, c := range cfg.Channels {
		if id := c.TR10.KeyID; id != "" && cfg.TR10.secret(id) == "" {
			return fmt.Errorf("%s: its TR-10 output needs the key %s", c.Name, id)
		}
		if !c.TR10In.Encrypted || c.URL != tr10Scheme { // another input keeps what was set for TR-10
			continue
		}
		if len(cfg.TR10.Keys) == 0 {
			return fmt.Errorf("%s: receiving encrypted streams needs a key, add one in the settings under TR-10", c.Name)
		}
		for _, kind := range c.TR10.kinds() {
			x := c.TR10In.of(kind)
			if s, err := x.stream(kind); err == nil && s.Encrypted && !x.Off && cfg.TR10.secret(s.Privacy.KeyID) == "" {
				return fmt.Errorf("%s: it receives a stream with the key %s", c.Name, s.Privacy.KeyID)
			}
		}
	}
	return nil
}

// refused says why a stream cannot be received although it is described well.
// A saved description may have become such a one, so this is asked where a new
// one comes in and before receiving, not when the settings are checked.
// encrypted: the input takes only encrypted streams, otherwise only others.
func (s StreamInfo) refused(encrypted bool, keys []string) error {
	p := s.Privacy
	switch {
	case s.HDCP:
		return errors.New("this stream is protected with HDCP, which this server cannot receive")
	case s.Encrypted && !encrypted:
		return errors.New(`this stream is encrypted; switch on "Receive encrypted streams" for this channel first`)
	case !s.Encrypted && encrypted:
		return errors.New("this stream is not encrypted, and this channel takes only encrypted ones")
	case !s.Encrypted:
		return nil
	case p.Protocol != pepProtocol || p.Mode != pepMode:
		return fmt.Errorf("this stream is encrypted in a way this server does not know (%s, %s); it knows %s with %s",
			cmp.Or(p.Protocol, "no protocol"), cmp.Or(p.Mode, "no mode"), pepProtocol, pepMode)
	case p.IV == "" || p.KeyVersion == "" || strings.Trim(p.KeyGenerator, "0") == "": // zeros stand for none in NMOS
		return errPrivacy
	case p.Full == 0 || p.Short == 0:
		return errors.New("the description of this encrypted stream does not say where its counters are (extmap)")
	case !slices.Contains(keys, p.KeyID):
		return fmt.Errorf("this stream needs the key %s, which is not in the settings", p.KeyID)
	}
	return nil
}

// ---- descriptions ----

func (p Privacy) sdp() string {
	return fmt.Sprintf("a=extmap:%d/sendonly %s\r\na=extmap:%d/sendonly %s\r\na=privacy:protocol=%s; mode=%s; iv=%s; key_generator=%s; key_version=%s; key_id=%s\r\n",
		p.Full, pepFull, p.Short, pepShort, p.Protocol, p.Mode, p.IV, p.KeyGenerator, p.KeyVersion, p.KeyID)
}

var pepNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)

// parsePrivacy reads the lines of a stream, then those of the session. The
// attribute alone makes a stream an encrypted one; what is not valid stays empty.
func parsePrivacy(lines ...[]string) (encrypted bool, p Privacy) {
	hexOf := func(v string, digits int) string {
		if b, err := hex.DecodeString(v); err != nil || len(b)*2 != digits {
			return ""
		}
		return strings.ToLower(v)
	}
	for _, l := range slices.Concat(lines...) {
		name, value, _ := strings.Cut(l, ":")
		switch {
		case name == "a=extmap":
			f := strings.Fields(value)
			if len(f) < 2 {
				continue
			}
			number, _, _ := strings.Cut(f[0], "/")
			n, err := strconv.Atoi(number)
			if err != nil || n < 1 || n > 14 {
				continue
			}
			if f[1] == pepFull && p.Full == 0 {
				p.Full = n
			} else if f[1] == pepShort && p.Short == 0 {
				p.Short = n
			}
		case name == "a=privacy" && !encrypted:
			encrypted = true
			for _, x := range strings.Split(value, ";") {
				k, v, _ := strings.Cut(strings.TrimSpace(x), "=")
				switch k {
				case "protocol", "mode":
					if !pepNamePattern.MatchString(v) {
						v = ""
					}
					*map[string]*string{"protocol": &p.Protocol, "mode": &p.Mode}[k] = v
				case "iv":
					p.IV = hexOf(v, 16)
				case "key_generator":
					p.KeyGenerator = hexOf(v, 32)
				case "key_version":
					p.KeyVersion = hexOf(v, 8)
				case "key_id":
					p.KeyID = hexOf(v, 16)
				}
			}
		}
	}
	if p.Full == p.Short {
		p.Full, p.Short = 0, 0
	}
	if !encrypted {
		p = Privacy{}
	}
	return encrypted, p
}

// ---- keys for the helper ----

var pepDir string

// setupKeyDir makes the folder for the helper's key files, in memory if there
// is a place for it. The files of the last run are of no use any more.
func setupKeyDir(dataDir string) error {
	pepDir = filepath.Join(cmp.Or(os.Getenv("RUNTIME_DIRECTORY"), dataDir), "keys")
	if err := os.RemoveAll(pepDir); err != nil {
		return err
	}
	pepKept = loadPEPMemory(filepath.Join(dataDir, "tr10-streams.json"))
	return os.MkdirAll(pepDir, 0o700)
}

// writeKey makes a key file, see pep.c. An existing one stays as it is: a
// sender has noted in it how far it has counted.
func writeKey(name, key string, p Privacy, version int, counter uint64) (string, error) {
	path := filepath.Join(pepDir, name)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		now := time.Now()
		os.Chtimes(path, now, now)
		return path, nil
	}
	if err != nil {
		return "", errors.New("the key of the stream could not be handed to the helper")
	}
	_, err = fmt.Fprintf(f, "%s %s %x %x %02x %016x\n", key, p.IV, p.Full, p.Short, version&0xff, counter)
	if err = cmp.Or(err, f.Close()); err != nil {
		os.Remove(path)
		return "", errors.New("the key of the stream could not be handed to the helper")
	}
	return path, nil
}

// receiveKey gives the option with the key of a stream to receive, nothing for one that is not encrypted.
func receiveKey(cfg Config, s StreamInfo) ([]string, error) {
	if !s.Encrypted {
		return nil, nil
	}
	if !tr10PEP {
		return nil, errPEP
	}
	key, err := s.Privacy.key(cfg.TR10.secret(s.Privacy.KeyID))
	if err != nil {
		return nil, err
	}
	old, _ := filepath.Glob(filepath.Join(pepDir, "in-*")) // the helper reads them only when it starts
	for _, f := range old {
		if st, err := os.Stat(f); err == nil && time.Since(st.ModTime()) > time.Hour {
			os.Remove(f)
		}
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%s %+v", key, s.Privacy))
	path, err := writeKey("in-"+hex.EncodeToString(sum[:8]), key, s.Privacy, 0, 0)
	return []string{"--" + s.Kind + "-key", path}, err
}

var errPrivacy = errors.New("the encryption of this stream is not described completely")

var errPEP = errors.New("the tr10-bridge helper was built without encryption, see the README")

// keyMark changes when the value of a key does that a channel uses. It tells nothing about it.
func (cfg Config) keyMark(ids ...string) string {
	h := sha256.New()
	h.Write([]byte(pepKept.Generator))
	for _, id := range ids {
		fmt.Fprintf(h, "|%s", cfg.TR10.secret(id))
	}
	return hex.EncodeToString(h.Sum(nil)[:6])
}

// inputKeys marks the keys of what a channel receives over TR-10.
func inputKeys(cfg Config, c Channel, kinds []string) string {
	if !c.TR10In.Encrypted {
		return ""
	}
	var ids []string
	for _, kind := range kinds {
		s, _ := c.TR10In.of(kind).stream(kind)
		ids = append(ids, s.Privacy.KeyID)
	}
	return cfg.keyMark(ids...)
}

// pepSender is the encryption of one stream this server sends.
type pepSender struct {
	Of      string // the key it uses
	On      bool
	IV      string
	Version uint32
	Born    uint64 // the run of the server in which this version began: its counter starts at 0
	Changes int    // of what the description says, for the reports
	file    string // of the helper, new in each run
	written bool
}

// current gives the settings as they are now. The caller may have read them
// long ago, and an old state must not count as a change. t.mu is held.
func (t *tr10Senders) current(cfg Config, c Channel) (Config, Channel) {
	if t.now == nil {
		return cfg, c
	}
	cfg = t.now()
	if i := slices.IndexFunc(cfg.Channels, func(o Channel) bool { return o.ID == c.ID }); i >= 0 {
		o := cfg.Channels[i].TR10
		c.TR10.KeyID = o.KeyID
		for _, kind := range tr10Kinds {
			*c.TR10.of(kind).off = *o.of(kind).off
		}
	}
	return cfg, c
}

// privacy says how a stream is encrypted. A new version of the key is taken
// when a controller switches the stream on again and when it gets another
// key; until then the counter goes on, also in a new process. t.mu is held.
func (t *tr10Senders) privacy(cfg Config, c Channel, kind string) (Privacy, *pepSender) {
	if cfg, c = t.current(cfg, c); c.TR10.KeyID == "" { // just switched off
		return Privacy{}, nil
	}
	id := c.ID + "/" + kind
	p := pepKept.Streams[id]
	if p == nil {
		// Counting up from a random start: no version comes twice.
		p = &pepSender{Version: binary.BigEndian.Uint32(randomBytes(4)), Changes: -1}
		pepKept.Streams[id] = p
	}
	was := *p
	on := !*c.TR10.of(kind).off
	lost := false // nobody knows any more how far the helper has counted
	if p.written {
		_, err := os.Lstat(filepath.Join(pepDir, p.file))
		lost = err != nil
	}
	if of := cfg.keyMark(c.TR10.KeyID) + c.TR10.KeyID; p.Of != of || on && !p.On || lost {
		if p.file != "" {
			os.Remove(filepath.Join(pepDir, p.file)) // a helper that still runs keeps it open
		}
		p.Of, p.file, p.written = of, "", false
		p.Version++
		p.Born = pepKept.Run
		p.Changes++
		p.IV = randomHex(8) // also when this cannot be saved, nothing is used twice
	}
	if p.On = on; p.file == "" {
		p.file = "out-" + randomHex(8)
	}
	if was.Of != p.Of || was.On != p.On || was.Version != p.Version {
		for id := range pepKept.Streams {
			if !slices.ContainsFunc(cfg.Channels, func(o Channel) bool { return strings.HasPrefix(id, o.ID+"/") }) && !strings.HasPrefix(id, c.ID+"/") {
				delete(pepKept.Streams, id)
			}
		}
		if err := pepKept.save(); err != nil {
			log.Printf("TR-10: the state of the encryption could not be saved, after a restart receivers may have to be connected again: %v", err)
		}
	}
	return Privacy{Protocol: pepProtocol, Mode: pepMode, IV: p.IV, KeyGenerator: pepKept.Generator, KeyVersion: fmt.Sprintf("%08x", p.Version),
		KeyID: c.TR10.KeyID, Full: 1, Short: 2}, p
}

// encrypt completes the descriptions of a channel's streams. t.mu is held.
func (t *tr10Senders) encrypt(cfg Config, c Channel, list map[string]*StreamInfo) {
	if c.TR10.KeyID == "" {
		return
	}
	for _, kind := range tr10Kinds {
		if i := list[kind]; i != nil {
			i.Encrypted = true
			i.Privacy, _ = t.privacy(cfg, c, kind)
		}
	}
}

// sendKeys gives the helper's options for the streams of a channel that are on.
func (t *tr10Senders) sendKeys(cfg Config, c Channel) ([]string, error) {
	if c.TR10.KeyID == "" {
		return nil, nil
	}
	if !tr10PEP {
		return nil, errPEP
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	asked := c.TR10
	if cfg, c = t.current(cfg, c); c.TR10.KeyID != asked.KeyID {
		return nil, errors.New("the key of this output has just been changed")
	}
	var args []string
	for _, kind := range tr10Kinds {
		if !asked.of(kind).on() {
			continue
		}
		p, s := t.privacy(cfg, c, kind)
		secret := cfg.TR10.secret(c.TR10.KeyID)
		if secret == "" {
			return nil, fmt.Errorf("the key %s is not in the settings", c.TR10.KeyID)
		}
		key, err := p.key(secret)
		if err != nil {
			return nil, err
		}
		path, err := writeKey(s.file, key, p, s.Changes, (pepKept.Run-s.Born)<<pepRange)
		if err != nil {
			return nil, err
		}
		s.written = true
		args = append(args, "--"+kind+"-key", path)
	}
	return args, nil
}

// sendMark is part of what makes the sender start anew.
func (t *tr10Senders) sendMark(cfg Config, c Channel) string {
	if c.TR10.KeyID == "" {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	mark := ""
	for _, kind := range c.TR10.kinds() {
		p, _ := t.privacy(cfg, c, kind)
		mark += p.KeyVersion
	}
	return mark
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

// ---- NMOS (BCP-005-03) ----

const pepParam = "ext_privacy_"

// pepParams are the transport parameters of a stream. The curves are named
// too (TR-10-13 section 13), as something this server does not have.
func pepParams(p Privacy) obj {
	return obj{pepParam + "protocol": pepProtocol, pepParam + "mode": pepMode, pepParam + "iv": cmp.Or(p.IV, strings.Repeat("0", 16)),
		pepParam + "key_generator": cmp.Or(p.KeyGenerator, strings.Repeat("0", 32)), pepParam + "key_version": cmp.Or(p.KeyVersion, strings.Repeat("0", 8)),
		pepParam + "key_id": p.KeyID, pepParam + "ecdh_sender_public_key": "00", pepParam + "ecdh_receiver_public_key": "00", pepParam + "ecdh_curve": "NULL"}
}

// pepLimits are their constraints. keys: a receiver can use these, nil: a sender, whose values are fixed.
func pepLimits(p Privacy, keys []string) obj {
	l := obj{}
	for name, v := range pepParams(p) {
		l[name] = obj{"enum": []any{v}}
	}
	if keys != nil {
		l[pepParam+"iv"], l[pepParam+"key_generator"], l[pepParam+"key_version"], l[pepParam+"key_id"] = obj{}, obj{}, obj{}, obj{"enum": keys}
	}
	return l
}

// checkPrivacy tells whether a controller may set a parameter to a value.
func checkPrivacy(name string, v any, p Privacy, keys []string) bool {
	text, ok := v.(string)
	if !ok {
		return false
	}
	if digits := map[string]int{"iv": 16, "key_generator": 32, "key_version": 8}[strings.TrimPrefix(name, pepParam)]; digits > 0 && keys != nil {
		b, err := hex.DecodeString(text)
		return err == nil && len(b)*2 == digits
	}
	switch list := pepLimits(p, keys)[name].(type) {
	case obj:
		switch e := list["enum"].(type) {
		case []any:
			return slices.Contains(e, v)
		case []string:
			return slices.Contains(e, strings.ToLower(text))
		}
	}
	return false
}

// paramsPrivacy is the way back, for what a receiver is to use.
func paramsPrivacy(o obj) Privacy {
	get := func(name string) string {
		s, _ := o[pepParam+name].(string)
		return strings.ToLower(s)
	}
	p := Privacy{IV: get("iv"), KeyGenerator: get("key_generator"), KeyVersion: get("key_version"), KeyID: get("key_id")}
	p.Protocol, _ = o[pepParam+"protocol"].(string)
	p.Mode, _ = o[pepParam+"mode"].(string)
	return p
}

// takePrivacy makes the parameters about encryption in one set the same as in another. It reports whether they differed.
func takePrivacy(to, from obj) bool {
	differ := false
	for name := range to {
		if _, there := from[name]; strings.HasPrefix(name, pepParam) && !there {
			delete(to, name)
			differ = true
		}
	}
	for name, v := range from {
		if strings.HasPrefix(name, pepParam) && to[name] != v {
			to[name] = v
			differ = true
		}
	}
	return differ
}

// takeAllPrivacy does it for every path: all have the same (TR-10-13 section 13).
func takeAllPrivacy(to, from []obj) bool {
	differ := false
	for i := range to {
		differ = takePrivacy(to[i], from[i]) || differ
	}
	return differ
}

// logKeys says at the start whether keys and helper fit together.
func logKeys(cfg Config) {
	if len(cfg.TR10.Keys) > 0 && tr10Ready && !tr10PEP {
		log.Printf("TR-10: %v", errPEP)
	}
}
