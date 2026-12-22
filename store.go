package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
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
}

func (o Outputs) any() bool { return o.HLS || o.WebRTC || o.RTMP || o.SRT || o.RTSP || o.NDI }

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
	Convert string  `json:"convert"` // auto, always, never
	Height  int     `json:"height"`  // maximum height, 0 = same as input
	Outputs Outputs `json:"outputs"`
	Pushes  []Push  `json:"pushes"`
	// Multicast is sent only by a master, on the local network.
	Multicast Multicast `json:"multicast"`
}

func (c Channel) clone() Channel {
	c.Pushes = append([]Push{}, c.Pushes...)
	return c
}

type Config struct {
	Role         string    `json:"role"` // master or edge, empty until the first start is finished
	PasswordSalt string    `json:"passwordSalt"`
	PasswordHash string    `json:"passwordHash"`
	EngineSecret string    `json:"engineSecret"`
	InputIP      string    `json:"inputIP"`      // address of the network port that receives multicast
	Encoder      string    `json:"encoder"`      // auto, cpu, nvidia, intel, vaapi
	PublicHost   string    `json:"publicHost"`   // name or address internet viewers use, for WebRTC
	MulticastIP  string    `json:"multicastIP"`  // address of the network port for multicast output, empty: automatic
	MulticastTTL int       `json:"multicastTTL"` // how many routers multicast may cross
	AES67        bool      `json:"aes67"`        // AES67 sound is offered; off by default, it needs a PTP network
	PTPClock     string    `json:"ptpClock"`     // PTP grandmaster for AES67, empty: traceable
	NDIDiscovery string    `json:"ndiDiscovery"` // NDI Discovery Servers, "host[:port],…"; empty: mDNS only
	Channels     []Channel `json:"channels"`     // on an edge: a copy of the master's channels
	Site         Site      `json:"site"`         // the public website (master only)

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
	b, err := os.ReadFile(s.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		s.cfg = Config{EngineSecret: randomHex(24), Encoder: "auto"}
		return s, s.save()
	case err != nil:
		return nil, err
	}
	if err := json.Unmarshal(b, &s.cfg); err != nil {
		return nil, fmt.Errorf("%s is damaged: %w", s.path, err)
	}
	if s.cfg.Role == "" && (s.cfg.PasswordHash != "" || len(s.cfg.Channels) > 0) {
		// Set up before edges existed.
		s.cfg.Role = "master"
	}
	return s, nil
}

// save writes a complete new file first, so a power cut cannot leave half a file.
func (s *Store) save() error {
	b, err := json.MarshalIndent(s.cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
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
	if err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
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
// "ndi://MACHINE (Source)" for an NDI source, and "push" for a channel that
// encoders send to (see settlePush).
func normalizeInput(s string) (string, error) {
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
