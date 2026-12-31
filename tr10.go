package main

// Pictures and sound over IP for professional receivers and senders, as the
// Video Services Forum describes them in TR-10 (built on SMPTE ST 2110):
// JPEG XS, uncompressed, H.264 or H.265 pictures, PCM sound and ancillary data
// such as subtitles, each a multicast stream of its own. The helper tools/tr10-bridge does the packets, the clock and JPEG
// XS; this file decides what is sent and received. NMOS (nmos.go) lets
// controllers of the network find and connect the streams.
//
// Only certified products may carry the name IPMX, so everything a person
// sees says "TR-10".

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

var tr10BridgePath = flag.String("tr10", "tr10-bridge", "TR-10 helper program (tools/tr10-bridge), for JPEG XS, uncompressed, H.264 and H.265 streams")

// TR10Config are the settings for all channels. The network port and the TTL
// are those of the other multicast outputs.
type TR10Config struct {
	Enabled   bool   `json:"enabled"`
	Port      int    `json:"port"`      // of the NMOS interface, 0: 8060
	Registry  string `json:"registry"`  // host:port of an NMOS registry, empty: look for one
	Browse    string `json:"browse"`    // how: "" both, dns or mdns
	PTPDomain string `json:"ptpDomain"` // of the network's clock, empty: 127
	NodeID    string `json:"nodeID"`    // UUID, made once

	// A second network port makes every stream redundant, see tr10_paths.go.
	SecondIP   string `json:"secondIP,omitempty"`
	SecondPort string `json:"secondPort,omitempty"` // its name, see Caretaker.followPorts

	Keys []TR10Key `json:"keys,omitempty"` // for encrypted streams

	// How the NMOS interface is protected: "" not at all, tls: HTTPS,
	// auth: HTTPS and a sign-in. See nmos_tls.go and nmos_auth.go.
	Security string `json:"security,omitempty"`
	Host     string `json:"host,omitempty"`   // the name of this server its certificate is for
	Issuer   string `json:"issuer,omitempty"` // address of the sign-in server, empty: look for one in the DNS
}

// TR10Output is what a channel sends.
type TR10Output struct {
	Video      string  `json:"video"`  // "", jxs, raw, h264 or h265
	Format     string  `json:"format"` // "" follows the channel, or such as 1920x1080@50
	BPP        float64 `json:"bpp"`    // JPEG XS: bits per pixel, 0: 4
	Mbit       float64 `json:"mbit"`   // H.264 and H.265: the most, 0: fits the picture
	VideoGroup string  `json:"videoGroup"`
	Audio      bool    `json:"audio"`
	AudioGroup string  `json:"audioGroup"`
	KeyID      string  `json:"keyID,omitempty"` // of the key all streams are encrypted with, empty: not encrypted
	FEC        bool    `json:"fec,omitempty"`   // all with error correction (TR-10-6), see fec.c
	AES3       bool    `json:"aes3,omitempty"`  // the sound as AES3 (TR-10-12), which can carry undecoded Dolby, see tr10_aes3.go
	// Ancillary data such as subtitles (TR-10-4), passed on from the channel's TR-10 input, see passesData.
	Data      bool   `json:"data,omitempty"`
	DataGroup string `json:"dataGroup,omitempty"`
	// A controller switched the stream off over NMOS.
	VideoOff bool `json:"videoOff,omitempty"`
	AudioOff bool `json:"audioOff,omitempty"`
	DataOff  bool `json:"dataOff,omitempty"`

	// The way over the second network port, and which of the two a controller
	// switched off. Both off is the same as VideoOff and so on.
	VideoGroup2  string  `json:"videoGroup2,omitempty"`
	AudioGroup2  string  `json:"audioGroup2,omitempty"`
	DataGroup2   string  `json:"dataGroup2,omitempty"`
	VideoPathOff [2]bool `json:"videoPathOff,omitzero"`
	AudioPathOff [2]bool `json:"audioPathOff,omitzero"`
	DataPathOff  [2]bool `json:"dataPathOff,omitzero"`
}

func (o TR10Output) any() bool { return o.Video != "" || o.Audio }

// TR10Input is what a channel with the input "tr10://" receives.
type TR10Input struct {
	Video TR10Receive `json:"video"`
	Audio TR10Receive `json:"audio"`
	Data  TR10Receive `json:"data,omitzero"` // only received when it is passed on
	// Only encrypted streams are received. What they show leaves this server
	// in clear through the other outputs, so a person has to switch it on.
	Encrypted bool `json:"encrypted,omitempty"`
}

// TR10Receive is one received stream: its SDP, typed in or brought by an NMOS
// controller, and what a controller set besides it.
type TR10Receive struct {
	SDP    string `json:"sdp"`
	Group  string `json:"group,omitempty"`  // instead of the address in the SDP, as "address:port"
	Source string `json:"source,omitempty"` // then the sender's address, empty: any
	Sender string `json:"sender,omitempty"` // NMOS ID, for the controller
	Off    bool   `json:"off,omitempty"`
	// Of an encrypted stream, instead of what the SDP says.
	Privacy Privacy `json:"privacy,omitzero"`
	// The same for the second path. Once either group is set, the paths are
	// what these fields say, not what the SDP says.
	Group2  string  `json:"group2,omitempty"`
	Source2 string  `json:"source2,omitempty"`
	PathOff [2]bool `json:"pathOff,omitzero"`
}

// on tells whether there is something to receive.
func (t TR10Receive) on() bool { return t.SDP != "" && !t.Off }

// stream describes what to receive.
func (t TR10Receive) stream(kind string) (StreamInfo, error) {
	s, err := tr10Stream(t.SDP, kind)
	if s.Encrypted && t.Privacy != (Privacy{}) {
		full, short := s.Privacy.Full, s.Privacy.Short
		s.Privacy = t.Privacy
		s.Privacy.Full, s.Privacy.Short = full, short
	}
	if err != nil || t.Group == "" && t.Group2 == "" {
		return s, err
	}
	second := StreamPath{Payload: cmp.Or(s.Path2.Payload, s.Payload), TTL: cmp.Or(s.Path2.TTL, s.TTL)}
	s.Path2 = StreamPath{}
	if t.Group2 != "" {
		host, port, err := splitGroup(t.Group2, true)
		if err != nil {
			return s, err
		}
		s.Path2 = second
		s.Path2.Group, s.Path2.Port, s.Path2.Source = host.String(), port, t.Source2
	}
	if t.Group == "" {
		s.Group, s.Source = "", ""
		return s, nil
	}
	host, port, err := splitGroup(t.Group, true)
	s.Group, s.Port, s.Source = host.String(), port, t.Source
	return s, err
}

// refuseNew checks the descriptions that differ from the saved ones.
func (t TR10Input) refuseNew(old TR10Input, keys []string) error {
	for _, kind := range tr10Kinds {
		now := t.of(kind)
		if now.SDP == old.of(kind).SDP {
			continue
		}
		if s, err := now.stream(kind); err == nil {
			if err := s.refused(t.Encrypted, keys); err != nil {
				return fmt.Errorf("%s SDP: %v", kind, err)
			}
		}
	}
	return nil
}

const (
	tr10Scheme = "tr10://"
	tr10Input  = "@TR10_INPUT@"
)

// Set once by detectTR10 before anything runs, then only read.
var (
	tr10Ready   bool
	tr10JXS     bool // the helper has JPEG XS
	tr10Problem string
)

func detectTR10(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	path, err := exec.LookPath(*tr10BridgePath)
	if err != nil {
		tr10Problem = "TR-10 needs the tr10-bridge helper, see the README"
		return // nothing is wrong with a server that never uses it
	}
	out, err := exec.CommandContext(ctx, path, "check").Output()
	var q struct {
		Version int
		JXS     bool
		PEP     bool
	}
	if err != nil || json.Unmarshal(jsonLine(out), &q) != nil || q.Version != 11 {
		tr10Problem = "the tr10-bridge helper does not work or is of another version; build it again, see the README"
		log.Printf("TR-10: %s", tr10Problem)
		return
	}
	*tr10BridgePath, tr10Ready, tr10JXS, tr10PEP = path, true, q.JXS, q.PEP
	log.Printf("TR-10: ready, JPEG XS: %v, encryption: %v", q.JXS, q.PEP)
}

// jsonLine is the first line that holds JSON; the JPEG XS library may print others.
func jsonLine(out []byte) []byte {
	for _, l := range bytes.Split(out, []byte("\n")) {
		if bytes.HasPrefix(l, []byte("{")) {
			return l
		}
	}
	return nil
}

// tr10Format is a picture size and rate.
type tr10Format struct{ W, H, N, D int }

func (f tr10Format) String() string {
	if f.D == 1 {
		return fmt.Sprintf("%dx%d@%d", f.W, f.H, f.N)
	}
	return fmt.Sprintf("%dx%d@%d/%d", f.W, f.H, f.N, f.D)
}

func parseTR10Format(s string) (tr10Format, error) {
	bad := errors.New("unknown picture format, use one such as 1920x1080@50")
	size, rate, ok := strings.Cut(s, "@")
	w, h, ok2 := strings.Cut(size, "x")
	n, d, frac := strings.Cut(rate, "/")
	if !frac {
		d = "1"
	}
	var f tr10Format
	for _, x := range []struct {
		s  string
		to *int
	}{{w, &f.W}, {h, &f.H}, {n, &f.N}, {d, &f.D}} {
		v, err := strconv.Atoi(x.s)
		if err != nil || v < 1 {
			return f, bad
		}
		*x.to = v
	}
	if !ok || !ok2 || f.W < 320 || f.W > 4096 || f.H < 240 || f.H > 2160 || f.W%2 != 0 || f.H%2 != 0 ||
		(f.D != 1 && f.D != 1001) || f.N < 23*f.D || f.N > 120*f.D {
		return f, bad
	}
	return f, nil
}

var tr10Rates = [][2]int{{24000, 1001}, {24, 1}, {25, 1}, {30000, 1001}, {30, 1}, {50, 1}, {60000, 1001}, {60, 1}}

// tr10FormatOf is the format a channel is sent with: the one that was chosen,
// or the usual size and rate nearest to its input. Receivers often know only
// the usual ones.
func tr10FormatOf(o TR10Output, p Program) tr10Format {
	if f, err := parseTR10Format(o.Format); err == nil {
		return f
	}
	f := tr10Format{1920, 1080, 25, 1}
	switch {
	case p.Height > 1440:
		f.W, f.H = 3840, 2160
	case p.Height <= 720:
		f.W, f.H = 1280, 720
	}
	best := math.Inf(1)
	for _, r := range tr10Rates {
		if d := math.Abs(float64(r[0])/float64(r[1]) - p.FPS); d < best {
			best, f.N, f.D = d, r[0], r[1]
		}
	}
	return f
}

func (o TR10Output) bpp() float64 {
	if o.BPP == 0 {
		return 4
	}
	return o.BPP
}

// tr10Kbit is about what a picture stream needs on the network.
func tr10Kbit(o TR10Output, f tr10Format) int {
	if isCoded(o.Video) {
		return tr10WireKbit(tr10CodedKbit(o, f))
	}
	bits := 20.0 // 4:2:2 with 10 bit
	if o.Video == "jxs" {
		bits = o.bpp()
	}
	return int(float64(f.W*f.H) * bits * float64(f.N) / float64(f.D) * 1.04 / 1000)
}

// tr10PortKbit is what it needs with error correction: from 32 packets a
// millisecond on one more for every 16, below that each twice (see fec.c).
func tr10PortKbit(o TR10Output, f tr10Format) int { return withFEC(tr10Kbit(o, f), o) }

func withFEC(kbit int, o TR10Output) int {
	switch {
	case !o.FEC:
		return kbit
	case !isCoded(o.Video) && kbit >= 32_000*1460*8/1000:
		return kbit * 17 / 16
	}
	return kbit * 2
}

// jxsPacket is how much of a picture a full packet holds, and its size on the
// network. The helper cuts the same way (run_send).
func jxsPacket(encrypted, fec bool) (room, size int) {
	room, size = 1432, 44 // with IP, UDP, RTP and payload header
	if encrypted {        // PEP_HEADER in bridge.h is the most, usually it is less
		room, size = room-20, size+8
	}
	if fec {
		room -= 16
	}
	room = room / 8 * 8
	return room, room + size
}

// checkTR10 checks what one channel sends and receives over TR-10.
func checkTR10(c *Channel) error {
	o := &c.TR10
	if c.URL != tr10Scheme {
		o.Data = false // nothing else has any
	}
	if o.Video != "" && o.Video != "jxs" && o.Video != "raw" && !isCoded(o.Video) {
		return errors.New("unknown TR-10 picture format")
	}
	if o.BPP != 0 && (o.BPP < 1.5 || o.BPP > 8) {
		return errors.New("JPEG XS needs between 1.5 and 8 bits per pixel")
	}
	if o.Mbit != 0 && (o.Mbit < 1 || o.Mbit > 300) {
		return errors.New("H.264 and H.265 can have between 1 and 300 Mbit/s")
	}
	if o.Format != "" {
		f, err := parseTR10Format(o.Format)
		if err != nil {
			return err
		}
		o.Format = f.String()
	}
	for _, kind := range tr10Kinds {
		x := c.TR10In.of(kind)
		if x.SDP == "" {
			for _, g := range []string{x.Group, x.Group2} {
				if _, _, err := splitGroup(g, true); g != "" && err != nil {
					return err
				}
			}
			continue
		}
		if _, err := x.stream(kind); err != nil {
			return fmt.Errorf("%s SDP: %v", kind, err)
		}
	}
	return nil
}

// tr10Stream reads the first stream of a kind from an SDP and refuses what
// the helper cannot receive.
func tr10Stream(sdp, kind string) (StreamInfo, error) {
	list, err := parseSDP(sdp)
	if err != nil {
		return StreamInfo{}, err
	}
	for _, s := range list {
		if s.Kind != kind {
			continue
		}
		if p := s.Path2; p.Port < 1024 || p.Port > 65534 || p.Payload < 96 {
			s.Path2 = StreamPath{} // the first is enough
		}
		// What the helper can take.
		sample := map[string]int{"L16": 2, "L24": 3, "AM824": 4}[s.Codec]
		switch {
		case s.Port < 1024 || s.Port > 65534 || s.Payload < 96 || s.Payload > 127:
			return s, fmt.Errorf("port %d with payload type %d cannot be received", s.Port, s.Payload)
		case kind == "audio" && s.Channels*sample*48*s.PtimeUS/1000 > 1440:
			return s, fmt.Errorf("%d sound channels do not fit into one packet", s.Channels)
		case kind == "video" && s.RateN != 0 && (s.RateD >= 1024 || s.RateN/s.RateD > 240):
			return s, fmt.Errorf("a rate of %d/%d pictures per second cannot be received", s.RateN, s.RateD)
		case kind == "video" && !isCoded(s.Codec) && (s.Width < 64 || s.Height < 64 || s.Width%2 != 0 || s.Height%2 != 0):
			return s, fmt.Errorf("pictures of %dx%d cannot be received", s.Width, s.Height)
		}
		switch {
		case kind == "audio":
			if sample == 0 || s.Rate != 48000 {
				return s, fmt.Errorf("sound must be L24, L16 or AM824 with 48 kHz, not %s with %d Hz", s.Codec, s.Rate)
			}
			if s.aes3() && s.Channels%2 != 0 {
				return s, errors.New("AES3 sound (AM824) always has pairs of channels")
			}
			if s.PtimeUS != 1000 && s.PtimeUS != 125 {
				return s, errors.New("sound packets must hold 1 ms or 0.125 ms")
			}
		case kind == "data":
		case isCoded(s.Codec): // FFmpeg reads every kind
			_, err := tr10Params(s)
			return s, err
		case s.Sampling == "YCbCr-4:2:2" && s.Depth != 10, s.Sampling == "RGB" && s.Depth != 8, s.Sampling != "YCbCr-4:2:2" && s.Sampling != "RGB":
			return s, fmt.Errorf("pictures must be YCbCr-4:2:2 with 10 bit or RGB with 8 bit, not %s with %d", s.Sampling, s.Depth)
		}
		return s, nil
	}
	return StreamInfo{}, fmt.Errorf("it describes no %s stream", map[string]string{"video": "video", "audio": "audio", "data": "ancillary data"}[kind])
}

// tr10Groups lists the groups a channel receives over TR-10, as "address:port".
func tr10Groups(c Channel) []string {
	if c.URL != tr10Scheme {
		return nil
	}
	var list []string
	for _, kind := range c.TR10.kinds() {
		if s, err := c.TR10In.of(kind).stream(kind); err == nil {
			if s.Group != "" {
				list = append(list, net.JoinHostPort(s.Group, strconv.Itoa(s.Port)))
			}
			if s.Path2.Group != "" {
				list = append(list, net.JoinHostPort(s.Path2.Group, strconv.Itoa(s.Path2.Port)))
			}
		}
	}
	return list
}

// ---- the network port ----

// portOf finds the network port with an address, and its speed in Mbit/s (0: unknown).
func portOf(ip string) (name, mac string, speed int) {
	ports.Lock()
	defer ports.Unlock()
	p := ports.of[ip]
	if time.Since(p.at) > 3*time.Second { // asking the system is slow
		p.name, p.mac, p.speed = findPort(ip)
		p.at = time.Now()
		if p.name != "" {
			p.known, p.knownMAC = p.name, p.mac
		}
		if ports.of == nil || len(ports.of) > 20 {
			ports.of = map[string]portInfo{}
		}
		ports.of[ip] = p
	}
	return p.name, p.mac, p.speed
}

type portInfo struct {
	name, mac       string
	speed           int
	known, knownMAC string // as it was when it was there the last time
	at              time.Time
}

var ports struct {
	sync.Mutex
	of map[string]portInfo
}

func findPort(ip string) (name, mac string, speed int) {
	all, _ := net.Interfaces()
	for _, i := range all {
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.String() != ip {
				continue
			}
			mac = strings.ToUpper(strings.ReplaceAll(i.HardwareAddr.String(), ":", "-"))
			if b, err := os.ReadFile("/sys/class/net/" + i.Name + "/speed"); err == nil {
				speed, _ = strconv.Atoi(strings.TrimSpace(string(b)))
			}
			return i.Name, cmp.Or(mac, "00-00-00-00-00-00"), max(speed, 0)
		}
	}
	return "", "00-00-00-00-00-00", 0
}

func tr10IP(cfg Config) string { return originIP(cfg.MulticastIP, net.IPv4(239, 255, 40, 1)) }

// ---- sending ----

// tr10Senders remembers what the channels send. The descriptions stay when a
// channel stops, so controllers do not lose their senders.
type tr10Senders struct {
	mu   sync.Mutex
	list map[string]*tr10Sender
	now  func() Config // the settings as they are; nil in tests

	health tr10Health // has a lock of its own
}

type tr10Sender struct {
	input *Program // the channel's last input: size and rate follow it
	live  bool
	sent  map[string]*StreamInfo // by kind
	// An NMOS controller wants another format until it takes that back or the
	// server starts again (IS-11): the kind of picture and the format.
	kind, format string
	instead      string // of these settings; a person who changes them has the last word

	of    string // the format these reported values belong to
	facts tr10Facts
}

// tr10Facts is what only the encoder decides about a picture stream.
type tr10Facts struct {
	ppih, plev          uint16 // JPEG XS: profile and level
	profileLevelID      string // H.264
	profileID, tier     int    // H.265
	levelID             int
	compat, constraints string
	kbit                int    // on the network
	colorimetry, tcs    string // empty: BT.709 and SDR; from the input, not the encoder
}

func (t *tr10Senders) get(id string) *tr10Sender {
	if t.list == nil {
		t.list = map[string]*tr10Sender{}
	}
	s := t.list[id]
	if s == nil {
		s = &tr10Sender{}
		t.list[id] = s
	}
	return s
}

// output is what a channel sends: its settings, or what a controller asked for.
func (t *tr10Senders) output(c Channel) TR10Output {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.get(c.ID).output(c)
}

func tr10Choice(o TR10Output) string { return fmt.Sprint(o.Video, o.Format, o.BPP, " ", o.Mbit) }

func (s *tr10Sender) output(c Channel) TR10Output {
	o := c.TR10
	if o.Video != "" && s.kind != "" && s.instead == tr10Choice(o) {
		o.Video, o.Format = s.kind, s.format
	}
	return o
}

// describe brings the descriptions of a channel up to date. An SDP gets a new
// version only when it changed.
func (t *tr10Senders) describe(cfg Config, c Channel) map[string]*StreamInfo {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.get(c.ID)
	if s.input == nil {
		return s.sent // nothing arrived since the server started
	}
	c.TR10 = s.output(c)
	f := tr10FormatOf(c.TR10, *s.input)
	facts := s.facts
	if s.of != tr10Of(c.TR10, f) {
		facts = tr10Expect(c.TR10, f)
	}
	facts.colorimetry, facts.tcs = tr10Colorimetry(*s.input)
	list := tr10Describe(cfg, c, f, facts)
	t.encrypt(cfg, c, list)
	for kind, now := range list {
		if old := s.sent[kind]; old != nil {
			if now.SessionVersion = old.SessionVersion; buildSDP(*now) == buildSDP(*old) {
				continue // the measured rate may differ, it is not always in the text
			}
		}
		now.SessionVersion = uint64(time.Now().UnixNano())
	}
	s.sent = list
	return list
}

func (t *tr10Senders) kbit(id string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.get(id).facts.kbit
}

func tr10Of(o TR10Output, f tr10Format) string {
	return fmt.Sprint(o.Video, f, o.bpp(), " ", o.Mbit, o.KeyID != "", o.FEC)
}

// tr10Expect works out what the helper will report for a picture.
func tr10Expect(o TR10Output, f tr10Format) tr10Facts {
	if isCoded(o.Video) {
		kbit := tr10CodedKbit(o, f)
		x := tr10Facts{kbit: tr10WireKbit(kbit)}
		if level := tr10Level(o.Video, f, kbit); o.Video == "h264" {
			x.profileLevelID = fmt.Sprintf("6400%02X", level)
		} else {
			x.profileID, x.levelID, x.compat, x.constraints = 1, level, "60000000", "900000000000"
		}
		return x
	}
	if o.Video != "jxs" {
		return tr10Facts{}
	}
	perSecond := float64(f.W*f.H) * float64(f.N) / float64(f.D)
	level := uint16(0x28)
	for _, l := range []struct { // ISO/IEC 21122-2, table of levels
		code    uint16
		w, h    int
		size, s float64
	}{{0x04, 1280, 5120, 2621440, 83558400}, {0x10, 2048, 8192, 4194304, 133693440}, {0x20, 4096, 16384, 8912896, 267386880}, {0x24, 4096, 16384, 8912896, 534773760}} {
		if f.W <= l.w && f.H <= l.h && float64(f.W*f.H) <= l.size && perSecond <= l.s {
			level = l.code
			break
		}
	}
	sub := uint16(0x10)
	for _, l := range []struct {
		code uint16
		bpp  float64
	}{{0x03, 2}, {0x04, 3}, {0x06, 4}, {0x08, 6}, {0x0c, 9}} {
		if o.bpp() <= l.bpp {
			sub = l.code
			break
		}
	}
	bytes := int64(math.Ceil(float64(f.W*f.H)*o.bpp()/8)) + 60 // with the boxes
	room, size := jxsPacket(o.KeyID != "", o.FEC)
	bytes += (bytes + int64(room) - 1) / int64(room) * int64(size-room)
	if o.KeyID != "" {
		bytes += 12 // the full counter in the first packet
	}
	return tr10Facts{ppih: 0x4a40, plev: level<<8 | sub, kbit: int(bytes*8*int64(f.N)/(int64(f.D)*1000)) + 1}
}

// tr10Source notes what a channel receives now.
func (m *Manager) tr10Source(id string, p Program) {
	m.tr10.mu.Lock()
	t := m.tr10.get(id)
	t.input, t.live = &p, true
	m.tr10.mu.Unlock()
	m.tr10Tell()
}

func (m *Manager) tr10Lost(id string) {
	m.tr10.mu.Lock()
	m.tr10.get(id).live = false
	m.tr10.mu.Unlock()
	m.tr10Tell()
}

func (t *tr10Senders) live(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.get(id).live
}

// tr10Tell tells NMOS that something may have changed.
func (m *Manager) tr10Tell() {
	if m.tr10Notify != nil {
		m.tr10Notify()
	}
}

var jxsProfiles = map[uint16]string{0x4a40: "High444.12", 0x3a40: "Main444.12", 0x3540: "Main422.10", 0x1500: "Light422.10"}
var jxsLevels = map[uint16]string{0x04: "1k-1", 0x10: "2k-1", 0x20: "4k-1", 0x24: "4k-2", 0x28: "4k-3", 0x30: "8k-1", 0x34: "8k-2", 0x38: "8k-3", 0x40: "10k-1"}
var jxsSublevels = map[uint16]string{0x80: "Full", 0x10: "Sublev12bpp", 0x0c: "Sublev9bpp", 0x08: "Sublev6bpp", 0x06: "Sublev4bpp", 0x04: "Sublev3bpp", 0x03: "Sublev2bpp"}

// tr10Describe makes the descriptions of a channel's streams, by kind.
func tr10Describe(cfg Config, c Channel, f tr10Format, x tr10Facts) map[string]*StreamInfo {
	ip := tr10IP(cfg)
	mac := tr10MAC(cfg)
	base := StreamInfo{Name: c.Name, Origin: ip, Source: ip, TTL: multicastTTL(cfg), RefClk: tr10RefClock(mac), MediaClk: "direct=0", TR10: true, FEC: c.TR10.FEC}
	list := map[string]*StreamInfo{}
	stream := func(kind, codec string, payload int) *StreamInfo {
		s, groups := base, c.TR10.of(kind).groups
		g, port, _ := splitGroup(*groups[0], true)
		s.Kind, s.Codec, s.Group, s.Port, s.Payload = kind, codec, g.String(), port, payload
		s.SessionID = uint64(sessionID(c.ID + "/tr10/" + kind))
		s.secondWay(cfg, *groups[1])
		list[kind] = &s
		return &s
	}
	if o := c.TR10; o.Video != "" {
		s := stream("video", o.Video, videoPayload)
		s.Width, s.Height, s.RateN, s.RateD = f.W, f.H, f.N, f.D
		s.Sampling, s.Depth, s.Colorimetry, s.TCS, s.Range = "YCbCr-4:2:2", 10, cmp.Or(x.colorimetry, "BT709"), cmp.Or(x.tcs, "SDR"), "NARROW"
		s.BitrateKbit = x.kbit
		if o.Video == "jxs" {
			s.Profile, s.Level, s.Sublevel = jxsProfiles[x.ppih], jxsLevels[x.plev>>8], jxsSublevels[x.plev&0xff]
		} else if isCoded(o.Video) {
			s.Sampling, s.Depth = "YCbCr-4:2:0", 8
			s.ProfileLevelID, s.ProfileID, s.Tier, s.LevelID, s.Compat, s.Constraints = x.profileLevelID, x.profileID, x.tier, x.levelID, x.compat, x.constraints
			nameCoded(s)
		}
	}
	if c.TR10.Audio {
		s := stream("audio", c.TR10.audioCodec(), audioPayload)
		s.Channels, s.Rate, s.PtimeUS = 2, 48000, 1000
	}
	if c.TR10.passesData() {
		s := stream("data", "smpte291", dataPayload)
		s.RateN, s.RateD = f.N, f.D // packets for every picture, also without any
	}
	return list
}

func (m *Manager) applyTR10(cfg Config, c Channel, r *running) {
	c.TR10 = m.tr10.output(c)
	key := ""
	if o := c.TR10; cfg.TR10.Enabled && tr10Ready && slices.ContainsFunc(tr10Kinds, func(kind string) bool { _, on := tr10Goes(cfg, kind, o); return on }) {
		// Only the settings of the second port count, not whether it works: a
		// new start would interrupt the path that still does. What changes
		// while the program runs is in tr10_places.go.
		key = fmt.Sprintf("tr10|%s|%s|%s|%+v|%s|%s|%d|%s|%s|%d|%+v|%s|%s", ptp.now().Device, ptp.now().refClock(), cfg.Encoder, o.fixed(), tr10IP(cfg), cfg.TR10.SecondIP, multicastTTL(cfg), c.Name,
			c.URL, c.Program, c.TR10In, cfg.InputIP, cfg.NDIDiscovery) + inputKeys(cfg, c, c.TR10.kinds())
	}
	if r.tr10 != nil && r.tr10.key != key {
		r.tr10.stop()
		r.tr10 = nil
	}
	if key == "" {
		return
	}
	if r.tr10 == nil {
		r.tr10 = startProc(m.ctx, m.tr10Spec(key, cfg, c, r))
		return
	}
	r.places.set(cfg, c)
	if err := m.tr10Place(r); err != nil {
		r.tr10.restart(err.Error())
	}
}

// tr10Direct tells whether the sender can read the channel's input itself
// instead of the finished stream, which has been through H.264 with 8 bit and
// few colours. It can where a second reader costs the source nothing: not
// with an address the server calls, and not with unicast, where only one
// program gets the packets.
func tr10Direct(c Channel) bool {
	scheme, rest, _ := strings.Cut(c.URL, "://")
	switch scheme {
	case "tr10", "push", "omt", "srtin":
		return true
	case "ndi":
		return ndiNested
	case "udp", "rtp":
		host, _, _ := net.SplitHostPort(rest)
		return net.ParseIP(host).IsMulticast()
	}
	return false
}

// tr10Colorimetry names the colours a channel is sent with: BT.2020 and HDR
// stay what they are, everything else becomes BT.709. The finished stream
// (live/<id>) keeps them too.
func tr10Colorimetry(p Program) (colorimetry, tcs string) {
	switch {
	case p.Colour != "bt2020nc":
		return "BT709", "SDR"
	case p.Transfer == "":
		return "BT2020", "SDR"
	}
	return "BT2100", p.Transfer
}

// tr10Picture gives the FFmpeg options before the input, the filter that
// makes the picture for a sender, and its pixel format: always complete,
// progressive and at a steady rate from time 0, which is how the helper finds
// the sound's place. The filter always ends with that format.
func tr10Picture(hw string, info *Program, converted bool, f tr10Format) (before []string, filter, pix string) {
	before, _ = ndiPictureArgs(hw, info, converted)
	steady := fmt.Sprintf("fps=%d/%d:start_time=0", f.N, f.D)
	// The graphics chip scales only what fills the whole picture.
	if before[0] == "-hwaccel" && info.Width*f.H == info.Height*f.W {
		scale := fmt.Sprintf("scale_vaapi=w=%d:h=%d:%s", f.W, f.H, vaapiCopy)
		if hw == "nvidia" {
			scale = fmt.Sprintf("scale_cuda=w=%d:h=%d:format=nv12", f.W, f.H)
		}
		return before, scale + ",hwdownload,format=nv12," + steady + ",format=yuv420p", "yuv420p"
	}
	pix, colour := "yuv420p", ""
	rgb := info.rgb()
	matrix := "bt709"
	if info.Colour == "bt2020nc" {
		matrix = "bt2020"
	}
	if !converted {
		// Keep what a better source has: 10 bit, or all colour lines.
		switch in := info.PixFmt; {
		case strings.Contains(in, "p10") || strings.Contains(in, "p12") || in == "p216le":
			pix = "yuv422p10le"
		case in == "uyvy422" || rgb || strings.Contains(in, "422p") || strings.Contains(in, "444p"):
			pix = "yuv422p"
		}
	}
	if raw := map[string]string{"bt470bg": "bt601", "bt709": "bt709", "bt2020nc": "bt2020"}[info.Colour]; info.ndi && raw != "" && !rgb {
		colour = ":in_color_matrix=" + raw // raw pictures do not carry it either
	} else if info.Colour == "" && !rgb {
		// FFmpeg takes everything that does not say its colours for SD, and
		// HD pictures would come out darker and with other colours.
		colour = map[bool]string{true: "bt709", false: "bt601"}[info.Height > 576]
		colour = ":in_color_matrix=" + colour
	}
	if info.Interlaced && !converted {
		if info.ndi {
			filter = "setfield=tff," // raw pictures carry no field order
		}
		filter += "bwdif=mode=send_frame:deint=interlaced,"
	}
	threads := "2"
	if !converted && (info.Video == "hevc" || info.Height > 1440) {
		threads = "4"
	}
	return []string{"-threads", threads}, filter + fmt.Sprintf("%s,scale=w='min(%d,trunc(%d*dar/2)*2)':h='min(%d,trunc(%d/dar/2)*2)'%s:out_color_matrix=%s:out_range=tv,"+
		"pad=%d:%d:-1:-1,setsar=1,format=%s", steady, f.W, f.H, f.H, f.W, colour, matrix, f.W, f.H, pix), pix
}

// tr10Look are the colours tr10Picture makes.
func tr10Look(p Program) colours {
	if p.Colour != "bt2020nc" {
		p.Colour = "bt709"
	}
	return p.colours()
}

func (m *Manager) tr10Spec(key string, cfg Config, c Channel, r *running) procSpec {
	var format tr10Format
	var began time.Time // of a run that reads the input itself
	early := 0          // such runs that ended soon, in a row
	var chip time.Time  // of a run whose encoder is the graphics chip
	r.places.set(cfg, c)
	return procSpec{
		key:   key,
		label: c.ID + " TR-10",
		floor: 512 * mb,
		command: func(ctx context.Context) (string, []string, error) {
			if err := m.waitLive(ctx, c.ID, r); err != nil {
				return "", nil, err
			}
			info, converted := r.input()
			if info == nil {
				return "", nil, errors.New("the channel has no picture yet")
			}
			cfg, c := r.places.get()
			o := c.TR10
			format = tr10FormatOf(o, *info)
			args := append([]string{"send"}, tr10Ports(cfg)...)
			args = append(args, "--ttl", strconv.Itoa(multicastTTL(cfg)), "--refclk", tr10RefClock(tr10MAC(cfg)))
			if clock := ptp.now(); clock.Device != "" {
				args = append(args, "--phc", clock.Device)
			}
			// Also streams a controller has switched off, so that nothing has to
			// start anew when they come back; but they must not hold up the others.
			picture, sound, data := o.of("video").wanted, o.of("audio").wanted, o.of("data").wanted
			if picture {
				if err := tr10Fits(cfg, o, format); err != nil && !o.VideoOff {
					return "", nil, err
				} else if err != nil {
					picture = false
				}
			}
			if sound && !r.hasAudio() && !picture {
				if !o.of("data").on() {
					return "", nil, errors.New("the channel has no sound")
				}
				sound = false // without a picture the helper cannot fill in silence
			}
			ff := []string{"-v", "error", "-nostdin"}
			began, chip = time.Time{}, time.Time{}
			direct := early < 3 && tr10Direct(c)
			source, mapV, mapA := []string{"-rtsp_transport", "tcp", "-timeout", "8000000", "-i", m.engine.internalURL(mainPath(c.ID))}, "0:v:0", "0:a:0"
			if direct {
				began, converted = time.Now(), false
				source, mapV, mapA = inputArgs(m.inputURL(c), cfg.InputIP), mapVideo(*info), mapAudio(*info)
				ff = append(ff, "-analyzeduration", "3000000", "-probesize", "10000000", "-fflags", "+genpts+discardcorrupt")
			} else {
				ff = append(ff, "-fflags", "nobuffer", "-analyzeduration", "1000000")
			}
			if picture || data {
				args = append(args, "--rate", fmt.Sprintf("%d/%d", format.N, format.D))
			}
			if picture {
				args = append(args, "--video", o.Video, "--size", fmt.Sprintf("%dx%d", format.W, format.H), "--bpp", fmt.Sprint(o.bpp()))
				colorimetry, tcs := tr10Colorimetry(*info)
				args = append(args, "--colorimetry", colorimetry, "--tcs", tcs)
				hw := m.pickEncoder(m.store.get().Encoder)
				encoder := hw
				if !hwChains[hw+"|h264"] || r.gpu.paused() {
					hw = ""
				}
				before, filter, pix := tr10Picture(hw, info, converted, format)
				if isCoded(o.Video) {
					filter, pix = strings.TrimSuffix(filter, pix)+"yuv420p", "yuv420p"
					can, paused := tr10Coders[encoder+"|"+o.Video], r.gpu.paused() || r.tr10GPU.paused()
					r.tr10GPU.setCPU(can && paused)
					if !can || paused {
						encoder = "cpu"
					} else {
						chip = time.Now()
					}
					kbit := tr10CodedKbit(o, format)
					enc := append([]string{*ffmpegPath}, tr10Encoder(encoder, o.Video, format, kbit, tr10Look(*info))...)
					args = append(append(args, "--sampling", "YCbCr-4:2:0", "--kbit", strconv.Itoa(kbit), "--encoder", strconv.Itoa(len(enc))), enc...)
				}
				args = append(args, "--in", pix)
				if o.FEC {
					args = append(args, "--video-fec")
				}
				ff = append(append(append(ff, before...), source...), "-map", mapV, "-vf", filter, "-f", "rawvideo", "pipe:3")
			} else {
				ff = append(ff, source...)
			}
			if sound {
				args = append(args, "--audio", o.audioCodec(), "--channels", "2")
				if o.AES3 {
					if direct && c.sendsBursts(*info) != "" {
						args = append(args, "--bursts", c.sendsBursts(*info))
					}
					if direct && info.dolby > 0 {
						ff = append(append(ff, "-map", mapDolby(*info)), tr10Bursts...)
					}
				} else {
					args = append(args, "--sound-map", sounds.path(c.ID, "out"))
				}
				if o.FEC {
					args = append(args, "--audio-fec")
				}
				// Without sound in the channel the helper sends silence.
				if r.hasAudio() {
					ff = append(ff, "-map", mapA, "-af", "aresample=async=1000:first_pts=0", "-ac", "2", "-ar", "48000",
						"-c:a", "pcm_s32le", "-f", "s32le", "pipe:4")
				}
			}
			dataIn, noData := tr10DataArgs(cfg, c) // when that fails, picture and sound go on without it
			if dataIn != nil && !direct {
				dataIn, noData = nil, errors.New("the input cannot be read a second time")
			}
			if data {
				args = append(args, "--data", "smpte291")
				if dataIn != nil {
					args = append(args, "--data-given")
					if info.Width*format.H != info.Height*format.W {
						args = append(args, "--reshaped")
					}
				}
				if o.FEC {
					args = append(args, "--data-fec")
				}
			}
			if !picture && !(sound && r.hasAudio()) { // FFmpeg has nothing to do, but keeps the input going
				ff = append(ff, "-map", mapV, "-c", "copy", "-f", "null", "-")
			}
			var kinds []string
			for i, carried := range []bool{picture, sound, data} {
				if carried {
					kinds = append(kinds, tr10Kinds[i])
				}
			}
			m.watchOutput(cfg, c)
			r.places.carry(kinds, format)
			if err := m.tr10Place(r); err != nil {
				return "", nil, err
			}
			args = append(args, "--places", placesFile(c.ID), "--")
			m.watchData(cfg, c, r, noData)
			path := *ffmpegPath
			if direct && c.URL == tr10Scheme {
				_, in, err := tr10ReceiveArgs(cfg, c, sound)
				if err != nil {
					return "", nil, err
				}
				if sound && o.AES3 && c.sendsBursts(*info) != "" {
					in = append(in, "--pass")
				}
				if in = append(in, dataIn...); data && dataIn != nil {
					in = append(in, "--pass-data")
				}
				path = *tr10BridgePath
				ff = append(append(append([]string{"receive"}, in...), "--", *ffmpegPath), ff...)
			} else if direct {
				var err error
				if path, ff, err = ffmpegCommand(ctx, c.URL, sound && r.hasAudio(), ff); err != nil {
					return "", nil, err
				}
			}
			return *tr10BridgePath, append(append(args, path), ff...), nil
		},
		onStdout: func(rd io.Reader) string {
			return watchTR10(rd, r.isLive, func(e tr10Event) {
				if e.Event == "sent_health" {
					m.tr10.health.report(outputPlace(c.ID, e.Kind), e, time.Now())
				}
				if e.Event == "received_health" && e.Kind == "data" { // from the helper inside, the input reports about the others
					m.tr10.health.report(inputPlace(c.ID, e.Kind), e, time.Now())
				}
				if e.Event == "sent_paths" {
					r.sent.note(c.ID+" TR-10 output", e, tr10Linked(cfg))
				}
				if e.Event == "started" {
					ppih, _ := strconv.ParseUint(e.Ppih, 16, 16)
					plev, _ := strconv.ParseUint(e.Plev, 16, 16)
					m.tr10.mu.Lock()
					t := m.tr10.get(c.ID)
					t.of = tr10Of(c.TR10, format)
					t.facts = tr10Facts{ppih: uint16(ppih), plev: uint16(plev), kbit: e.Kbit}
					if c.TR10.Video == "h264" {
						t.facts.profileLevelID = e.ProfileLevelID
					} else if c.TR10.Video == "h265" {
						t.facts.profileID, t.facts.tier, t.facts.levelID, t.facts.compat, t.facts.constraints = e.ProfileID, e.Tier, e.LevelID, e.Compatibility, e.Constraints
					}
					m.tr10.mu.Unlock()
					m.tr10Tell()
				}
			})
		},
		onExit: func(detail string) {
			r.sent.clear()
			r.places.carry(nil, tr10Format{})
			os.Remove(placesFile(c.ID))
			r.mu.Lock()
			r.noData = ""
			r.mu.Unlock()
			m.tr10.health.ended(outputPlaces(c.ID), detail, time.Now())
			r.tr10GPU.setCPU(false)
			if !chip.IsZero() {
				r.tr10GPU.result(time.Since(chip), detail, c.ID+" TR-10")
			}
			if began.IsZero() || time.Since(began) > healthyRun || !r.isLive() {
				early = 0
			} else if early++; early == 3 {
				log.Printf("%s TR-10: the input cannot be read a second time, the finished stream is sent", c.ID)
			}
		},
		redact: m.engine.redact,
	}
}

type tr10Event struct {
	Event      string
	Ppih, Plev string
	Kbit       int `json:"bitrate_kbit"`
	// H.264 and H.265
	ProfileLevelID string `json:"profile_level_id"`
	ProfileID      int    `json:"profile_id"`
	LevelID        int    `json:"level_id"`
	Tier           int
	Compatibility  string
	Constraints    string

	Late     int64
	Errors   int64
	Lost     int64
	Broken   int64
	Repaired int64 // by the error correction
	Frames   int64

	// sound: the kind in the received AES3 stream changed
	Undecoded int  // its type in SMPTE ST 338, 0: plain sound
	Decoded   bool // the helper decodes it

	// sent_health, received_health: every second for each stream
	Packets, Good int64    // Good: pictures that could be decoded
	PathPackets   [2]int64 `json:"path_packets"`
	PathLost      [2]int64 `json:"path_lost"`
	PathErrors    [2]int64 `json:"path_errors"`

	tr10PathEvent // sent_paths, received_paths
}

// watchTR10 reads the helper's reports. It returns when the helper ended
// (""), hangs, or the channel stopped: the next start then fits the new input.
func watchTR10(rd io.Reader, live func() bool, on func(tr10Event)) string {
	lines, stop := readLines(rd)
	defer stop()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	heard, lost := time.Now(), 0
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				return ""
			}
			var e tr10Event
			if json.Unmarshal([]byte(l), &e) == nil && e.Event != "" {
				heard = time.Now()
				on(e)
			}
		case <-tick.C:
			if time.Since(heard) > 30*time.Second {
				return "the TR-10 helper does not answer"
			}
			if live() {
				lost = 0
			} else if lost++; lost >= 3 {
				return "the channel stopped"
			}
		}
	}
}

// ---- receiving ----

// tr10StreamArgs are the helper's options for one received stream.
func tr10StreamArgs(s StreamInfo) []string {
	args := []string{"--" + s.Kind, s.Codec}
	path := func(group string, port, payload int, source, end string) {
		if group == "" {
			return
		}
		args = append(args, "--"+s.Kind+"-group"+end, net.JoinHostPort(group, strconv.Itoa(port)), "--"+s.Kind+"-pt"+end, strconv.Itoa(payload))
		if source != "" {
			args = append(args, "--"+s.Kind+"-source"+end, source)
		}
	}
	path(s.Group, s.Port, s.Payload, s.Source, "")
	path(s.Path2.Group, s.Path2.Port, s.Path2.Payload, s.Path2.Source, "2")
	if s.FEC {
		args = append(args, "--"+s.Kind+"-fec")
	}
	switch s.Kind {
	case "audio":
		return append(args, "--channels", strconv.Itoa(s.Channels), "--ptime", strconv.Itoa(s.PtimeUS))
	case "data":
		return args
	}
	if isCoded(s.Codec) {
		// The stream itself tells its format; the rate is for gaps in the sound only.
		if params, _ := tr10Params(s); params != "" {
			args = append(args, "--params", params)
		}
		if s.RateN == 0 {
			s.RateN, s.RateD = 25, 1
		}
		return append(args, "--size", "1920x1080", "--rate", fmt.Sprintf("%d/%d", s.RateN, s.RateD), "--sampling", "YCbCr-4:2:0")
	}
	args = append(args, "--size", fmt.Sprintf("%dx%d", s.Width, s.Height), "--rate", fmt.Sprintf("%d/%d", s.RateN, s.RateD), "--sampling", s.Sampling)
	if s.Interlaced {
		args = append(args, "--interlaced")
	}
	return args
}

// FFmpeg's names for the colours an SDP names.
var tr10Colours = map[string]string{"BT601": "bt470bg", "BT709": "bt709", "BT2020": "bt2020nc", "BT2100": "bt2020nc"}

func tr10Transfer(s StreamInfo) string {
	if s.TCS == "PQ" || s.TCS == "HLG" {
		return s.TCS
	}
	return ""
}

// tr10ReceiveArgs are the helper's options for what a channel receives.
func tr10ReceiveArgs(cfg Config, c Channel, sound bool) (v StreamInfo, args []string, err error) {
	switch {
	case !cfg.TR10.Enabled:
		return v, nil, errors.New("TR-10 is switched off in the settings")
	case !tr10Ready:
		return v, nil, errors.New(tr10Problem)
	case !c.TR10In.Video.on():
		return v, nil, errors.New("waiting for a connection: paste the sender's SDP or connect it with an NMOS controller")
	}
	if v, err = c.TR10In.Video.use(cfg, "video"); err == nil {
		err = v.refused(c.TR10In.Encrypted, cfg.TR10.keyIDs())
	}
	if err == nil {
		args, err = tr10VideoArgs(cfg, v)
	}
	if err != nil {
		return v, nil, err
	}
	if v.Codec == "jxs" && !tr10JXS {
		return v, nil, errors.New("the tr10-bridge helper was built without JPEG XS, see the README")
	}
	if sound && c.TR10In.Audio.on() {
		a, more, err := tr10MoreArgs(cfg, c, "audio")
		if err != nil {
			return v, nil, err
		}
		args = append(append(args, more...), "--sound-map", sounds.path(c.ID, "in"))
		if a.aes3() {
			args = append(append(args, "--decoder", strconv.Itoa(len(tr10Decoder)+1), *ffmpegPath), tr10Decoder...)
		}
	}
	return v, args, nil
}

// tr10MoreArgs are the options for a stream that comes besides the picture.
func tr10MoreArgs(cfg Config, c Channel, kind string) (s StreamInfo, args []string, err error) {
	if s, err = c.TR10In.of(kind).use(cfg, kind); err == nil {
		err = s.refused(c.TR10In.Encrypted, cfg.TR10.keyIDs())
	}
	var key []string
	if err == nil {
		key, err = receiveKey(cfg, s)
	}
	if err != nil {
		return s, nil, err
	}
	return s, append(tr10StreamArgs(s), key...), nil
}

// tr10DataArgs are those for ancillary data, nil when none is connected.
func tr10DataArgs(cfg Config, c Channel) ([]string, error) {
	if !c.TR10.passesData() || !c.TR10In.Data.on() {
		return nil, nil
	}
	_, args, err := tr10MoreArgs(cfg, c, "data")
	return args, err
}

// watchData prepares for the reports about ancillary data, or says why there is none.
func (m *Manager) watchData(cfg Config, c Channel, r *running, problem error) {
	text := ""
	if problem == nil {
		m.watchInput(cfg, c, c.TR10.kinds()[len(tr10Main):])
	} else {
		text = problem.Error()
		m.tr10.health.ended([]string{inputPlace(c.ID, "data")}, text, time.Now())
		calmLog.print(c.ID+" TR-10", "ancillary data is not passed on: "+text)
	}
	r.mu.Lock()
	r.noData = text
	r.mu.Unlock()
}

// tr10Receive looks whether the streams of a channel arrive, and returns
// their description and the helper's options.
func tr10Receive(ctx context.Context, cfg Config, c Channel, on func(tr10Event)) (p Program, args []string, err error) {
	v, args, err := tr10ReceiveArgs(cfg, c, true)
	if err != nil {
		return p, nil, err
	}
	if isCoded(v.Codec) {
		ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		only, err := tr10VideoArgs(cfg, v)
		if err != nil {
			return p, nil, err
		}
		if p, err = tr10CodedProgram(ctx, only, on); err != nil {
			return p, nil, err
		}
		p.Name, p.audioIndex, p.split = v.Name, -1, true
		if v.RateN > 0 {
			p.FPS = float64(v.RateN) / float64(v.RateD)
		}
		if p.Colour == "" { // the stream itself may not say it
			p.Colour, p.Transfer = tr10Colours[v.Colorimetry], tr10Transfer(v)
		}
		tr10Sound(c, &p)
		return p, args, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var errOut bytes.Buffer
	out := helperOutput{on: on}
	cmd := exec.CommandContext(ctx, *tr10BridgePath, append([]string{"probe"}, args...)...)
	cmd.Stdout, cmd.Stderr, cmd.WaitDelay = &out, &errOut, 3*time.Second
	runErr := cmd.Run()
	var q struct{ Video, Audio bool }
	if runErr != nil || json.Unmarshal(jsonLine(out.rest()), &q) != nil || !q.Video {
		msg := "no signal"
		for sc := bufio.NewScanner(&errOut); sc.Scan(); {
			if l, ok := strings.CutPrefix(sc.Text(), "tr10-bridge: "); ok && l != "no signal" {
				msg = l
			}
		}
		return p, nil, errors.New(msg)
	}
	p = Program{Name: v.Name, Video: "rawvideo", Width: v.Width, Height: v.Height, FPS: float64(v.RateN) / float64(v.RateD),
		Interlaced: v.Interlaced, PixFmt: "yuv422p10le", Colour: tr10Colours[v.Colorimetry], Transfer: tr10Transfer(v), audioIndex: -1, ndi: true}
	if v.Sampling == "RGB" {
		p.PixFmt = "gbrp"
	}
	tr10Sound(c, &p)
	return p, args, nil
}

func tr10VideoArgs(cfg Config, v StreamInfo) ([]string, error) {
	key, err := receiveKey(cfg, v)
	return append(append(tr10Ports(cfg), tr10StreamArgs(v)...), key...), err
}

// tr10Sound: a channel has sound also when it is silent now, because the helper fills in silence.
func tr10Sound(c Channel, p *Program) {
	if c.TR10In.Audio.on() {
		p.Audio, p.audioIndex = "pcm_s32le", 1
	}
}

// ---- JPEG XS one way (decided by the owner, December 2026) ----

// jxsUse names a channel that sends JPEG XS and one that receives it.
func jxsUse(list []Channel) (sender, receiver string) {
	for _, c := range list {
		if !c.Enabled {
			continue
		}
		if c.TR10.Video == "jxs" && !c.TR10.VideoOff {
			sender = cmp.Or(sender, c.Name)
		}
		if c.URL == tr10Scheme && c.TR10In.Video.jxs() {
			receiver = cmp.Or(receiver, c.Name)
		}
	}
	return sender, receiver
}

func (r TR10Receive) jxs() bool {
	s, err := r.stream("video")
	return err == nil && !r.Off && s.Codec == "jxs"
}

func errJXSSent(name string) error {
	return fmt.Errorf("%s sends JPEG XS, and this server can only send or receive it: receive another format, or stop sending JPEG XS first", name)
}

// jxsOneWay refuses a change that would make this server send and receive
// JPEG XS. Settings from before this rule do not block other changes.
func jxsOneWay(was, now []Channel) error {
	oldSender, oldReceiver := jxsUse(was)
	sender, receiver := jxsUse(now)
	switch {
	case sender == "" || receiver == "" || oldSender != "" && oldReceiver != "":
		return nil
	case oldReceiver != "":
		return fmt.Errorf("%s receives JPEG XS, and this server can only send or receive it: send another format, or stop receiving JPEG XS first", receiver)
	}
	return errJXSSent(sender)
}

// jxsSender names a channel that sends JPEG XS now, also when a controller asked for it.
func (m *Manager) jxsSender(cfg Config) string {
	for _, c := range cfg.Channels {
		c.TR10 = m.tr10.output(c)
		if name, _ := jxsUse([]Channel{c}); name != "" {
			return name
		}
	}
	return ""
}

// checkChange checks the channels after a change.
func checkChange(c *Config, was []Channel) error {
	if err := jxsOneWay(was, c.Channels); err != nil {
		return err
	}
	return checkChannels(c.Channels, tr10Second(*c) != "")
}

// tr10Loop refuses a channel that would receive what this server sends.
func tr10Loop(list []Channel) error {
	sent := map[string]string{}
	for _, c := range list {
		for _, kind := range tr10Kinds {
			if s := c.TR10.of(kind); s.wanted {
				sent[*s.groups[0]], sent[*s.groups[1]] = c.Name, c.Name
			}
		}
	}
	for _, c := range list {
		for _, g := range tr10Groups(c) {
			if from, ok := sent[g]; ok && from == c.Name {
				return fmt.Errorf("%s cannot receive its own TR-10 output", c.Name)
			}
		}
	}
	return nil
}

func (t *TR10Config) check() error {
	t.Registry = strings.TrimSpace(t.Registry)
	if t.Port != 0 && (t.Port < 1024 || t.Port > 65535) {
		return errors.New("the NMOS port must be between 1024 and 65535")
	}
	if n, err := strconv.Atoi(t.PTPDomain); t.PTPDomain != "" && (err != nil || n < 0 || n > 127) {
		return errors.New("the PTP domain must be between 0 and 127")
	}
	if t.Browse != "" && t.Browse != "dns" && t.Browse != "mdns" {
		return errors.New("unknown way to look for the NMOS registry")
	}
	if t.Registry != "" {
		host, port, err := net.SplitHostPort(t.Registry)
		n, perr := strconv.Atoi(port)
		if err != nil || perr != nil || n < 1 || n > 65535 || !hostPattern.MatchString(host) {
			return errors.New("enter the NMOS registry as name or address with its port, such as 192.168.1.20:8010")
		}
	}
	return t.checkSecurity()
}

// tr10Descriptions gives the SDP texts of what a channel sends, to copy them
// into a receiver without NMOS.
func (s *Server) tr10Descriptions(w http.ResponseWriter, r *http.Request) {
	list := s.manager.tr10Sent(r.PathValue("id"))
	texts := map[string]string{}
	for _, kind := range tr10Kinds {
		texts[kind] = ""
		if i := list[kind]; i != nil {
			texts[kind] = buildSDP(*i)
		}
	}
	reply(w, texts)
}

func (m *Manager) tr10Sent(id string) map[string]*StreamInfo {
	cfg := m.store.get()
	for _, c := range cfg.Channels {
		if c.ID == id && c.TR10.any() {
			return m.tr10.describe(cfg, c)
		}
	}
	return nil
}
