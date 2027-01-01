package main

import (
	"bytes"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// Outputs are the formats that viewers and devices can open.
type Outputs struct {
	HLS    bool `json:"hls"`
	WebRTC bool `json:"webrtc"`
	RTMP   bool `json:"rtmp"`
	SRT    bool `json:"srt"`
	RTSP   bool `json:"rtsp"`
	NDI    bool `json:"ndi"` // master only, needs the ndi-bridge helper
	OMT    bool `json:"omt"` // master only, needs the omt-bridge helper
}

func (o Outputs) any() bool {
	return o.HLS || o.WebRTC || o.RTMP || o.SRT || o.RTSP || o.NDI || o.OMT
}

// Push sends a channel to another server, such as YouTube.
type Push struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	URL     string `json:"url"`
	Enabled bool   `json:"enabled"`
}

type Channel struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	URL     string  `json:"url"`
	Program int     `json:"program"` // 0 = first program that has video
	Enabled bool    `json:"enabled"`
	Login   bool    `json:"login"`   // played only with the key of a viewer, see viewers.go
	Convert string  `json:"convert"` // auto, always, never
	Height  int     `json:"height"`  // maximum height, 0 = same as input
	Outputs Outputs `json:"outputs"`
	Pushes  []Push  `json:"pushes"`
	// The player offers smaller pictures too, see qualities.go. Only on a master.
	Qualities bool `json:"qualities"`
	// Multicast is sent only by a master, on the local network.
	Multicast Multicast `json:"multicast"`
	// TR-10 streams, only on a master, see tr10.go.
	TR10   TR10Output `json:"tr10"`
	TR10In TR10Input  `json:"tr10In"`
	// Which channel of the sound goes where, see tr10_sound.go.
	SoundMap SoundMap `json:"soundMap,omitzero"`
	// How much is held back against an uneven connection, see buffer.go.
	Buffers Buffers `json:"buffers,omitzero"`
}

func (c Channel) clone() Channel {
	c.Pushes = append([]Push{}, c.Pushes...)
	return c
}

type Config struct {
	Role         string `json:"role"` // master or edge, empty until the first start is finished
	PasswordSalt string `json:"passwordSalt"`
	PasswordHash string `json:"passwordHash"`
	EngineSecret string `json:"engineSecret"`
	WatchKey     string `json:"watchKey"`    // see ownKey
	InputIP      string `json:"inputIP"`     // address of the network port that receives multicast
	Encoder      string `json:"encoder"`     // auto, cpu, nvidia, intel, vaapi
	PublicHost   string `json:"publicHost"`  // name or address internet viewers use, for WebRTC
	MulticastIP  string `json:"multicastIP"` // address of the network port for multicast output, empty: automatic
	// Names of the two ports, so they are found again when their address changes (see followPorts).
	InputPort     string `json:"inputPort,omitempty"`
	MulticastPort string `json:"multicastPort,omitempty"`

	MulticastTTL int        `json:"multicastTTL"` // how many routers multicast may cross
	AES67        bool       `json:"aes67"`        // AES67 sound is offered; off by default, it needs a PTP network
	PTPClock     string     `json:"ptpClock"`     // PTP grandmaster for AES67, empty: traceable
	NDIDiscovery string     `json:"ndiDiscovery"` // NDI Discovery Servers, "host[:port],…"; empty: mDNS only
	OMTDiscovery string     `json:"omtDiscovery"` // OMT's discovery server, "host:port"; empty: mDNS
	TR10         TR10Config `json:"tr10"`
	Channels     []Channel  `json:"channels"` // on an edge: a copy of the master's channels
	Site         Site       `json:"site"`     // the public website (master only)
	Viewers      []Viewer   `json:"viewers,omitempty"`

	Edges  []Edge      `json:"edges,omitempty"`  // master: edges it accepted
	EdgeID string      `json:"edgeID,omitempty"` // edge: its name for the master
	Master *MasterLink `json:"master,omitempty"` // edge: the master it belongs to
}

type Store struct {
	mu   sync.Mutex
	path string
	cfg  Config
}

func openStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	s := &Store{path: filepath.Join(dir, "config.json")}
	cfg, err := readConfig(s.path)
	switch {
	case err == nil:
		s.cfg = cfg
		// Servers set up before there was a second copy get one now.
		if b, err := os.ReadFile(s.path); err == nil {
			if spare, _ := os.ReadFile(s.path + ".bak"); !bytes.Equal(b, spare) {
				if err := writeFile(s.path+".bak", b); err != nil {
					log.Printf("second copy of the settings: %v", err)
				}
			}
		}
	case errors.Is(err, fs.ErrNotExist) && !exists(s.path+".bak"):
		s.cfg = Config{EngineSecret: randomHex(24), WatchKey: randomHex(16), Encoder: "auto"}
		return s, s.save()
	default:
		// A disk error must not keep the server off the air: use the copy.
		spare, bakErr := readConfig(s.path + ".bak")
		if bakErr != nil {
			return nil, err
		}
		log.Printf("%v; using the copy %s.bak", err, s.path)
		os.Rename(s.path, s.path+".damaged")
		s.cfg = spare
		if err := s.save(); err != nil {
			log.Printf("the settings cannot be written: %v", err)
		}
	}
	if s.cfg.Role == "" && (s.cfg.PasswordHash != "" || len(s.cfg.Channels) > 0) {
		// Set up before edges existed.
		s.cfg.Role = "master"
	}
	return s, nil
}

func readConfig(path string) (Config, error) {
	var cfg Config
	b, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return cfg, fmt.Errorf("%s is damaged: %w", path, err)
	}
	if cfg.WatchKey == "" {
		cfg.WatchKey = randomHex(16) // from before the logins; saved with the next change
	}
	if cfg.EngineSecret == "" {
		return cfg, fmt.Errorf("%s is damaged: it is incomplete", path)
	}
	return cfg, nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// save writes the settings and a second copy of them, for the case that the
// disk damages the first.
func (s *Store) save() error {
	b, err := json.MarshalIndent(s.cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFile(s.path, b); err != nil {
		return err
	}
	if err := writeFile(s.path+".bak", b); err != nil {
		log.Printf("second copy of the settings: %v", err)
	}
	return nil
}

// writeFile writes a complete new file first, so a power cut leaves either
// the old or the new file, never half of one.
func writeFile(path string, b []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	// The new name must reach the disk too.
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		d.Sync()
		d.Close()
	}
	return nil
}

func (s *Store) get() Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.copyLocked()
}

func (s *Store) copyLocked() Config {
	c := s.cfg
	c.Channels = make([]Channel, len(s.cfg.Channels))
	for i, ch := range s.cfg.Channels {
		c.Channels[i] = ch.clone()
	}
	c.Edges = append([]Edge(nil), s.cfg.Edges...)
	c.Viewers = append([]Viewer(nil), s.cfg.Viewers...)
	c.Site.Channels = append([]SiteChannel(nil), s.cfg.Site.Channels...)
	if s.cfg.Master != nil {
		m := *s.cfg.Master
		c.Master = &m
	}
	return c
}

// update applies fn to a copy and keeps the result only if fn and saving both work.
func (s *Store) update(fn func(*Config) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.cfg
	next := s.copyLocked()
	if err := fn(&next); err != nil {
		return err
	}
	s.cfg = next
	if err := s.save(); err != nil {
		s.cfg = old
		return err
	}
	return nil
}

// learned keeps what the server found out by itself, such as a new address or
// what the master sent. It counts even when the disk cannot be written.
func (s *Store) learned(fn func(*Config) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.copyLocked()
	if err := fn(&next); err != nil {
		return err
	}
	s.cfg = next
	if err := s.save(); err != nil {
		calmLog.print("settings", "cannot be written: "+err.Error())
	}
	return nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b) // never fails since Go 1.24
	return hex.EncodeToString(b)
}

func hashPassword(password, salt string) (string, error) {
	k, err := pbkdf2.Key(sha256.New, password, []byte(salt), 600_000, 32)
	return hex.EncodeToString(k), err
}

func (c Config) checkPassword(password string) bool {
	h, err := hashPassword(password, c.PasswordSalt)
	return err == nil && c.PasswordHash != "" && subtle.ConstantTimeCompare([]byte(h), []byte(c.PasswordHash)) == 1
}

var notSlug = regexp.MustCompile(`[^a-z0-9]+`)

// newID turns a channel name into a short address part that is not in use yet.
func newID(name string, channels []Channel) string {
	r := strings.NewReplacer("ä", "ae", "ö", "oe", "ü", "ue", "ß", "ss")
	base := strings.Trim(notSlug.ReplaceAllString(r.Replace(strings.ToLower(name)), "-"), "-")
	if len(base) > 40 {
		base = strings.Trim(base[:40], "-")
	}
	if base == "" {
		base = "channel"
	}
	used := map[string]bool{}
	for _, c := range channels {
		used[c.ID] = true
	}
	id := base
	for n := 2; used[id]; n++ {
		id = base + "-" + strconv.Itoa(n)
	}
	return id
}

func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 32 || r == 127 })
}

// normalizeInput accepts "239.1.1.1:1234" as well as full addresses,
// "ndi://MACHINE (Source)" for an NDI source, "omt://…" for an OMT source,
// "srtin://…" for an SRT stream that arrives (see srtin.go), and "push" for a
// channel that encoders send to (see settlePush).
func normalizeInput(s string) (string, error) {
	if rest, ok := cutPrefixFold(s, srtScheme); ok && !hasControl(s) {
		return normalizeSRTIn(rest) // a stream ID may end with a space
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("enter the address of the stream")
	}
	if hasControl(s) {
		return "", errors.New("the address contains characters that are not allowed")
	}
	// NDI names contain spaces and brackets, so they are not parsed as an address.
	if name, ok := cutPrefixFold(s, ndiScheme); ok {
		name = strings.TrimSpace(name)
		if name == "" || len(name) > 256 {
			return "", errors.New("enter the name of the NDI source, for example STUDIO (Camera 1)")
		}
		return ndiScheme + name, nil
	}
	if name, ok := cutPrefixFold(s, omtScheme); ok {
		return normalizeOMT(name)
	}
	if strings.EqualFold(s, "tr10") || strings.EqualFold(s, tr10Scheme) {
		return tr10Scheme, nil // what it receives is in Channel.TR10In
	}
	if strings.EqualFold(s, "push") {
		return pushScheme, nil
	}
	if key, ok := cutPrefixFold(s, pushScheme); ok {
		if key != "" && key != "new" && !pushKeyPattern.MatchString(key) {
			return "", errors.New("this stream key is not valid")
		}
		return pushScheme + key, nil
	}
	if !strings.Contains(s, "://") {
		s = "udp://" + s
	}
	u, err := url.Parse(strings.Replace(s, "://@", "://", 1))
	if err != nil {
		return "", errors.New("this address is not valid")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	switch u.Scheme {
	case "udp", "rtp":
		ip := net.ParseIP(u.Hostname())
		if ip == nil || ip.To4() == nil {
			return "", errors.New("use an IPv4 address, for example 239.1.1.1:1234")
		}
		if p, err := strconv.Atoi(u.Port()); err != nil || p < 1 || p > 65535 {
			return "", errors.New("add the port, for example 239.1.1.1:1234")
		}
		return u.Scheme + "://" + u.Host, nil
	case "srt", "rtmp", "rtmps", "rtsp", "http", "https":
		if u.Hostname() == "" {
			return "", errors.New("this address has no server name")
		}
		return u.String(), nil
	}
	return "", fmt.Errorf("%q addresses are not supported", u.Scheme)
}

// Pushed inputs: encoders send to the engine path in/<key>.
const pushScheme = "push://"

var pushKeyPattern = regexp.MustCompile(`^[0-9a-f]{24}$`)

func pushPath(key string) string { return "in/" + key }

// settlePush gives a pushed input its stream key: the old one when the input
// was pushed before, a new one when there was none or "push://new" asks for one.
func settlePush(addr, old string) string {
	key, ok := strings.CutPrefix(addr, pushScheme)
	if !ok {
		return addr
	}
	if key != "new" && strings.HasPrefix(old, pushScheme) && len(old) > len(pushScheme) {
		return old
	}
	return pushScheme + randomHex(12)
}

func cutPrefixFold(s, prefix string) (string, bool) {
	if len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
		return s[len(prefix):], true
	}
	return s, false
}

// normalizePush checks a destination a channel is sent to.
func normalizePush(s string) (string, error) {
	s = strings.TrimSpace(s)
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" || hasControl(s) {
		return "", errors.New("the destination address is not valid")
	}
	switch u.Scheme {
	case "rtmp", "rtmps", "srt", "rtsp", "rtsps":
		return s, nil
	case "udp", "rtp":
		if p, err := strconv.Atoi(u.Port()); err != nil || p < 1 || p > 65535 {
			return "", errors.New("add the port, for example udp://192.168.1.50:1234")
		}
		return s, nil
	}
	return "", errors.New("destinations must start with rtmp://, rtmps://, srt://, rtsp://, udp:// or rtp://")
}

// pushFormat is how FFmpeg sends to a destination: the container and options.
func pushFormat(dest string) []string {
	scheme, _, _ := strings.Cut(dest, "://")
	switch scheme {
	case "srt":
		return []string{"-f", "mpegts", dest}
	case "udp":
		// MPEG-TS straight over UDP, 7 packets of 188 bytes each, like the Polytron sends.
		return []string{"-f", "mpegts", addQuery(dest, "pkt_size=1316")}
	case "rtp":
		return []string{"-f", "rtp_mpegts", addQuery(dest, "pkt_size=1328")}
	case "rtsp", "rtsps":
		return []string{"-f", "rtsp", "-rtsp_transport", "tcp", dest}
	}
	return []string{"-f", "flv", dest}
}

func addQuery(u, q string) string {
	if strings.Contains(u, "?") {
		return u + "&" + q
	}
	return u + "?" + q
}
