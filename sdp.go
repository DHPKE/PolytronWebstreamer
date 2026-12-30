package main

// Descriptions (SDP) of media streams as SMPTE ST 2110 and VSF TR-10 want
// them: written for the streams this server sends, read for those it receives.
// The word IPMX in the format line is the mark TR-10-1 section 10.1 demands.

import (
	"cmp"
	"errors"
	"fmt"
	"iter"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// StreamInfo describes one RTP stream: picture, sound or ancillary data.
type StreamInfo struct {
	Kind   string // "video", "audio" or "data"
	Codec  string // jxs, raw, h264, h265, L24, L16, AM824, smpte291
	Name   string
	Origin string // address the description comes from (o=), usually the sender's
	Source string // the only address whose packets count (source-filter), if any
	Group  string // address the stream is sent to
	Port   int
	TTL    int

	Width, Height           int
	RateN, RateD            int
	Interlaced              bool
	Sampling                string // such as YCbCr-4:2:2
	Depth                   int
	Colorimetry, TCS, Range string
	BitrateKbit             int    // of the IP packets
	Profile                 string // JPEG XS, for example High444.12; H.264 and H.265 as NMOS names them (nameCoded)
	Level, Sublevel         string
	ProfileLevelID          string // H.264
	ProfileID, Tier         int    // H.265
	LevelID                 int
	Compat, Constraints     string // hexadecimal
	Sprop                   string // H.264 sprop-parameter-sets
	SpropVPS                string // H.265
	SpropSPS, SpropPPS      string

	Channels int
	Rate     int // samples per second
	PtimeUS  int

	RefClk, MediaClk string // what follows "ts-refclk:" and "mediaclk:"
	TR10             bool   // the sender follows TR-10: it sends reports with an info block
	HDCP             bool   // the stream is protected (a=hkep)
	FEC              bool   // error correction two ports higher (TR-10-6 profile A)
	Encrypted        bool   // a=privacy, see tr10_pep.go
	Privacy          Privacy

	Payload                   int
	SessionID, SessionVersion uint64

	// The same packets once more over another network (SMPTE ST 2022-7), so
	// that nothing is missing when one of them fails. No group: there is none.
	Path2 StreamPath
}

// StreamPath is the way a stream takes through the second network.
type StreamPath struct {
	Group, Source      string
	Port, TTL, Payload int
}

// onPath gives the description of the stream on one path (0 or 1).
func (s StreamInfo) onPath(i int) StreamInfo {
	if p := s.Path2; i == 1 {
		s.Group, s.Source, s.Port, s.TTL, s.Payload = p.Group, p.Source, p.Port, p.TTL, p.Payload
	}
	s.Path2 = StreamPath{}
	return s
}

// without leaves out the paths that are switched off. Without path 1 the
// stream has no Group, only Path2.
func (s StreamInfo) without(off [2]bool) StreamInfo {
	if off[1] {
		s.Path2 = StreamPath{}
	}
	if off[0] {
		s.Group = ""
	}
	return s
}

const (
	videoPayload = 96
	audioPayload = 97
	dataPayload  = 98
	maxSDP       = 64 << 10
)

// buildSDP writes the description. Nothing here comes from a camera or a
// cable, so the measured values are the nominal ones (TR-10-9 section 10).
func buildSDP(s StreamInfo) string {
	var b strings.Builder
	line := func(format string, a ...any) { fmt.Fprintf(&b, format+"\r\n", a...) }
	line("v=0")
	line("o=- %d %d IN IP4 %s", s.SessionID, s.SessionVersion, s.Origin)
	line("s=%s", sdpText(s.Name))
	line("t=0 0")
	if s.Path2.Group == "" {
		mediaSDP(&b, s)
		return b.String()
	}
	line("a=group:DUP primary secondary") // ST 2110-10 section 8.5, RFC 7104
	mediaSDP(&b, s.onPath(0))
	line("a=mid:primary")
	mediaSDP(&b, s.onPath(1))
	line("a=mid:secondary")
	return b.String()
}

func mediaSDP(b *strings.Builder, s StreamInfo) {
	line := func(format string, a ...any) { fmt.Fprintf(b, format+"\r\n", a...) }
	pt := cmp.Or(s.Payload, map[string]int{"video": videoPayload, "audio": audioPayload, "data": dataPayload}[s.Kind])
	media := s.Kind
	if media == "data" {
		media = "video" // RFC 8331 section 4
	}
	line("m=%s %d RTP/AVP %d", media, s.Port, pt)
	line("c=IN IP4 %s/%d", s.Group, s.TTL)
	if s.Kind == "video" && s.Codec != "raw" {
		line("b=AS:%d", s.BitrateKbit)
	}
	line("a=source-filter: incl IN IP4 %s %s", s.Group, cmp.Or(s.Source, s.Origin))
	var f []string
	add := func(name, value string) {
		if value != "" {
			f = append(f, name+"="+value)
		}
	}
	switch s.Kind {
	case "audio":
		line("a=rtpmap:%d %s/%d/%d", pt, s.Codec, s.Rate, s.Channels)
		add("channel-order", "SMPTE2110.("+channelOrder(s)+")")
		add("FECPROFILE", fecProfile(s))
		if s.TR10 {
			f = append(f, "IPMX")
			add("measuredsamplerate", strconv.Itoa(s.Rate))
		}
		line("a=fmtp:%d %s", pt, strings.Join(f, "; "))
		line("a=ptime:%s", ptimeText(s.PtimeUS))
	case "data": // no VPID_Code: the packets do not say on which line their data was
		line("a=rtpmap:%d smpte291/90000", pt)
		f = append(f, "SSN=ST2110-40:2018")
		add("exactframerate", rateText(s.RateN, s.RateD))
		add("FECPROFILE", fecProfile(s))
		if s.TR10 {
			f = append(f, "IPMX")
		}
		line("a=fmtp:%d %s", pt, strings.Join(f, "; "))
	default:
		name := map[string]string{"jxs": "jxsv", "raw": "raw", "h264": "H264", "h265": "H265"}[s.Codec]
		line("a=rtpmap:%d %s/90000", pt, name)
		ssn := "ST2110-22:2022"
		switch s.Codec {
		case "raw":
			ssn = "ST2110-20:2017"
		case "jxs":
			f = append(f, "packetmode=0", "transmode=1")
			add("profile", s.Profile)
			add("level", s.Level)
			add("sublevel", s.Sublevel)
		case "h264":
			f = append(f, "packetization-mode=1")
			add("profile-level-id", s.ProfileLevelID)
			add("sprop-parameter-sets", s.Sprop)
		case "h265":
			if s.ProfileID > 0 {
				add("profile-id", strconv.Itoa(s.ProfileID))
				add("level-id", strconv.Itoa(s.LevelID))
				if s.Tier > 0 {
					add("tier-flag", strconv.Itoa(s.Tier))
				}
				add("interop-constraints", s.Constraints)
				add("profile-compatibility-indicator", s.Compat)
			}
			f = append(f, "tx-mode=SRST")
			add("sprop-vps", s.SpropVPS)
			add("sprop-sps", s.SpropSPS)
			add("sprop-pps", s.SpropPPS)
		}
		add("sampling", s.Sampling)
		add("width", strconv.Itoa(s.Width))
		add("height", strconv.Itoa(s.Height))
		add("exactframerate", rateText(s.RateN, s.RateD))
		add("depth", strconv.Itoa(s.Depth))
		add("colorimetry", s.Colorimetry)
		add("TCS", s.TCS)
		add("RANGE", s.Range)
		if s.Interlaced {
			f = append(f, "interlace")
		}
		if s.Codec == "raw" {
			f = append(f, "PM=2110GPM")
		}
		f = append(f, "SSN="+ssn, "TP=2110TPW")
		add("FECPROFILE", fecProfile(s))
		if s.TR10 {
			f = append(f, "IPMX", fmt.Sprintf("measuredpixclk=%d", pixelClock(s)),
				fmt.Sprintf("vtotal=%d", s.Height), fmt.Sprintf("htotal=%d", s.Width))
		}
		line("a=fmtp:%d %s", pt, strings.Join(f, "; "))
	}
	line("a=ts-refclk:%s", s.RefClk)
	line("a=mediaclk:%s", s.MediaClk)
	if s.Encrypted {
		b.WriteString(s.Privacy.sdp())
	}
}

func fecProfile(s StreamInfo) string {
	if s.FEC {
		return "profile-a"
	}
	return ""
}

// pixelClock is width x height x frame rate, for a stream that no cable feeds.
func pixelClock(s StreamInfo) int64 {
	if s.RateD == 0 {
		return 0
	}
	return int64(s.Width) * int64(s.Height) * int64(s.RateN) / int64(s.RateD)
}

func rateText(n, d int) string {
	for a, b := n, d; ; a, b = b, a%b {
		if b == 0 {
			if a > 1 {
				n, d = n/a, d/a
			}
			break
		}
	}
	if d == 1 {
		return strconv.Itoa(n)
	}
	return fmt.Sprintf("%d/%d", n, d)
}

// ptimeText is the packet time in milliseconds the way AES67 writes it: 0.125
// ms is "0.12" there, because the SDP of older devices has two digits.
func ptimeText(us int) string {
	if us == 125 {
		return "0.12"
	}
	return strconv.FormatFloat(float64(us)/1000, 'f', -1, 64)
}

func channelOrder(s StreamInfo) string {
	switch {
	case s.aes3():
		return strings.TrimSuffix(strings.Repeat("AES3,", s.Channels/2), ",")
	case s.Channels == 1:
		return "M"
	case s.Channels == 2:
		return "ST"
	}
	return fmt.Sprintf("U%02d", s.Channels)
}

// sdpText keeps a name on its line.
func sdpText(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return ' '
		}
		return r
	}, s)
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

var (
	refClkPattern   = regexp.MustCompile(`^[A-Za-z0-9=:.\-]{1,63}$`)
	mediaClkPattern = regexp.MustCompile(`^(direct=[0-9]{1,10}|sender)$`)
	tokenPattern    = regexp.MustCompile(`^[A-Za-z0-9:.,_+/=\-]*$`)
)

// parseSDP reads the streams of a description that may come from anywhere. A
// stream that is sent twice for safety (a=group:DUP) is one with two paths.
// Every value it returns has been checked and can go on a command line.
func parseSDP(text string) ([]StreamInfo, error) {
	if len(text) > maxSDP {
		return nil, errors.New("the description (SDP) is too long")
	}
	type section struct{ lines []string }
	var session section
	var media []*section
	for _, l := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		l = strings.TrimRight(l, " \t\r")
		if len(l) < 2 || l[1] != '=' {
			continue
		}
		if l[0] == 'm' {
			if len(media) == 16 {
				return nil, errors.New("the description (SDP) has too many streams")
			}
			media = append(media, &section{})
		}
		if len(media) > 0 {
			m := media[len(media)-1]
			m.lines = append(m.lines, l)
		} else {
			session.lines = append(session.lines, l)
		}
	}
	if len(media) == 0 {
		return nil, errors.New("this is not a stream description (SDP): it names no stream")
	}
	find := func(lines []string, prefix string) string {
		for _, l := range lines {
			if v, ok := strings.CutPrefix(l, prefix); ok {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	copies := duplicates(session.lines, func(yield func(string) bool) {
		for _, m := range media {
			if !yield(find(m.lines, "a=mid:")) {
				return
			}
		}
	})
	name := sdpText(find(session.lines, "s="))
	if len(name) > 200 {
		name = strings.ToValidUTF8(name[:200], "")
	}
	var id, version uint64
	origin := ""
	if o := strings.Fields(find(session.lines, "o=")); len(o) >= 6 {
		id, _ = strconv.ParseUint(o[1], 10, 64)
		version, _ = strconv.ParseUint(o[2], 10, 64)
		if ip := net.ParseIP(o[5]).To4(); ip != nil {
			origin = ip.String()
		}
	}
	var list []StreamInfo
	var firstErr error
	at := map[int]int{} // the stream a media section became, for its copy
	for i, m := range media {
		get := func(prefix string) string {
			if v := find(m.lines, prefix); v != "" {
				return v
			}
			return find(session.lines, prefix)
		}
		s, err := parseMedia(m.lines[0][2:], get)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		s.Name, s.SessionID, s.SessionVersion = name, id, version
		s.Origin = cmp.Or(origin, s.Source)
		// Even without a valid value the attribute says that the stream is protected.
		for _, l := range slices.Concat(session.lines, m.lines) {
			name, _, _ := strings.Cut(l, ":")
			s.HDCP = s.HDCP || name == "a=hkep"
		}
		s.Encrypted, s.Privacy = parsePrivacy(m.lines, session.lines)
		if first, ok := copies[i]; ok {
			if k, ok := at[first]; ok {
				list[k].join(s)
				continue // also when it does not fit: then only the first is received
			}
		}
		at[i] = len(list)
		list = append(list, s)
	}
	if len(list) == 0 {
		return nil, firstErr
	}
	return list, nil
}

// duplicates finds the sections that carry a copy of an earlier one. The first
// in the text is path 1 (IS-05). Without a name for every section no group
// counts (RFC 5888 section 6). Of more than two copies the first two are used.
func duplicates(session []string, names iter.Seq[string]) map[int]int {
	place, count := map[string]int{}, 0
	for mid := range names {
		if mid == "" {
			return nil
		}
		place[mid] = count
		count++
	}
	copies := map[int]int{}
	for _, l := range session {
		v, ok := strings.CutPrefix(l, "a=group:DUP ")
		if !ok {
			continue
		}
		var group []int
		for _, mid := range strings.Fields(v) {
			if i, ok := place[mid]; ok && !slices.Contains(group, i) {
				group = append(group, i)
			}
		}
		slices.Sort(group)
		for _, i := range group[min(1, len(group)):] {
			copies[i] = group[0]
		}
	}
	return copies
}

// join adds a copy as the second path when it can be one: the same stream,
// from another place or to another one.
func (s *StreamInfo) join(c StreamInfo) {
	s.HDCP = s.HDCP || c.HDCP
	same := c
	same.Group, same.Source, same.Port, same.TTL, same.Payload = s.Group, s.Source, s.Port, s.TTL, s.Payload
	// Each network port may name itself as the clock.
	same.RefClk, same.MediaClk, same.HDCP = s.RefClk, s.MediaClk, s.HDCP
	same.Origin, same.BitrateKbit, same.FEC = s.Origin, s.BitrateKbit, s.FEC
	if s.Path2.Group != "" || same != *s || c.Group == s.Group && (c.Source == s.Source || c.Source == "" || s.Source == "") {
		return
	}
	s.Path2, s.FEC = StreamPath{c.Group, c.Source, c.Port, c.TTL, c.Payload}, s.FEC || c.FEC
}

func whole(v string, low, high int) (int, bool) {
	n, err := strconv.Atoi(v)
	return n, err == nil && n >= low && n <= high
}

// exactRate reads "50" or "60000/1001".
func exactRate(v string) (n, d int, ok bool) {
	num, den, frac := strings.Cut(v, "/")
	if !frac {
		den = "1"
	}
	n, ok = whole(num, 1, 1_000_000)
	d, okD := whole(den, 1, 10_000)
	if !ok || !okD || n > 300*d || n < d {
		return 0, 0, false
	}
	return n, d, true
}

func parseMedia(m string, get func(string) string) (StreamInfo, error) {
	var s StreamInfo
	bad := func(what string) (StreamInfo, error) {
		return s, fmt.Errorf("the description (SDP) has no valid %s", what)
	}
	f := strings.Fields(m)
	if len(f) < 4 || (f[0] != "video" && f[0] != "audio") || f[2] != "RTP/AVP" {
		return s, errors.New("the description (SDP) has no picture, sound or ancillary data over RTP")
	}
	var ok bool
	s.Kind = f[0]
	if s.Port, ok = whole(f[1], 1, 65534); !ok {
		return bad("port")
	}
	if s.Payload, ok = whole(f[3], 0, 127); !ok {
		return bad("payload type")
	}
	c := strings.Fields(get("c="))
	if len(c) < 3 || c[0] != "IN" || c[1] != "IP4" {
		return bad("IPv4 address")
	}
	addr := strings.Split(c[2], "/")
	ip := net.ParseIP(addr[0]).To4()
	if ip == nil || ip.IsUnspecified() {
		return bad("IPv4 address")
	}
	s.Group = ip.String()
	if len(addr) > 1 {
		s.TTL, _ = whole(addr[1], 0, 255)
	}
	// "incl IN IP4 GROUP SOURCE": the only sender whose packets count.
	if v := strings.Fields(get("a=source-filter:")); len(v) >= 5 && v[0] == "incl" && v[1] == "IN" && (v[3] == "*" || v[3] == s.Group) {
		if src := net.ParseIP(v[4]).To4(); src != nil && !src.IsMulticast() {
			s.Source = src.String()
		}
	}
	prefix := strconv.Itoa(s.Payload) + " "
	enc := strings.Split(strings.TrimSpace(get("a=rtpmap:"+prefix)), "/")
	if len(enc) < 2 {
		return bad("stream format")
	}
	rate, ok := whole(enc[1], 1, 1_000_000)
	if !ok {
		return bad("clock rate")
	}
	par := map[string]string{}
	for _, p := range strings.Split(get("a=fmtp:"+prefix), ";") {
		k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
		if k = strings.TrimSpace(k); k != "" && len(par) < 64 {
			par[strings.ToLower(k)] = strings.TrimSpace(v)
		}
	}
	for k, v := range par { // two are not used and have brackets, did_sdid also comes several times
		if k != "channel-order" && k != "did_sdid" && (len(v) > 2048 || !tokenPattern.MatchString(v)) {
			return bad(k)
		}
	}
	_, s.TR10 = par["ipmx"]
	s.FEC = strings.EqualFold(par["fecprofile"], "profile-a") && s.Port <= 65533 // another profile: received without it
	if s.RefClk = get("a=ts-refclk:"); !refClkPattern.MatchString(s.RefClk) {
		s.RefClk = "" // ordinary RTP senders have none
	}
	if s.MediaClk = get("a=mediaclk:"); !mediaClkPattern.MatchString(s.MediaClk) {
		s.MediaClk = ""
	}
	if v, isAS := strings.CutPrefix(get("b="), "AS:"); isAS {
		s.BitrateKbit, _ = whole(v, 0, 100_000_000)
	}

	if s.Kind == "audio" {
		if s.Codec = strings.ToUpper(enc[0]); s.Codec != "L16" && s.Codec != "L24" && !s.aes3() {
			return s, errors.New("only uncompressed sound (L16 or L24) and AES3 (AM824) can be received")
		}
		if s.Rate = rate; rate != 48000 {
			return s, fmt.Errorf("sound with %d Hz cannot be received, only 48000 Hz", rate)
		}
		s.Channels = 1
		if len(enc) > 2 {
			if s.Channels, ok = whole(enc[2], 1, 64); !ok {
				return bad("number of sound channels")
			}
		}
		s.PtimeUS = 1000
		if v := get("a=ptime:"); v != "" {
			ms, err := strconv.ParseFloat(v, 64)
			if err != nil || !(ms > 0 && ms <= 10) {
				return bad("packet time")
			}
			if s.PtimeUS = int(ms*1000 + 0.5); s.PtimeUS >= 120 && s.PtimeUS <= 130 {
				s.PtimeUS = 125 // written as 0.12 or 0.13
			}
		}
		return s, nil
	}

	if rate != 90000 {
		return bad("clock rate")
	}
	if strings.EqualFold(enc[0], "smpte291") {
		s.Kind, s.Codec = "data", "smpte291"
		s.RateN, s.RateD, ok = exactRate(par["exactframerate"])
		if par["exactframerate"] != "" && !ok {
			return bad("frame rate")
		}
		return s, nil
	}
	switch strings.ToLower(enc[0]) {
	case "jxsv":
		s.Codec = "jxs"
		if par["packetmode"] == "1" && par["transmode"] == "0" {
			return s, errors.New("JPEG XS slices out of order cannot be received")
		}
		s.Profile, s.Level, s.Sublevel = par["profile"], par["level"], par["sublevel"]
	case "raw":
		if s.Codec = "raw"; par["pm"] == "2110BPM" {
			return s, errors.New("uncompressed pictures in block packing (2110BPM) cannot be received")
		}
	case "h264":
		s.Codec, s.ProfileLevelID, s.Sprop = "h264", par["profile-level-id"], par["sprop-parameter-sets"]
		if par["packetization-mode"] == "2" {
			return s, errors.New("interleaved H.264 packets cannot be received")
		}
	case "h265":
		s.Codec, s.SpropVPS, s.SpropSPS, s.SpropPPS = "h265", par["sprop-vps"], par["sprop-sps"], par["sprop-pps"]
		s.ProfileID, _ = whole(par["profile-id"], 1, 31)
		s.LevelID, _ = whole(par["level-id"], 1, 255)
		s.Tier, _ = whole(par["tier-flag"], 0, 1)
		s.Constraints, s.Compat = par["interop-constraints"], par["profile-compatibility-indicator"]
		if tx := par["tx-mode"]; tx != "" && tx != "SRST" {
			return s, errors.New("H.265 in several streams (tx-mode) cannot be received")
		}
	default:
		return s, fmt.Errorf("%q pictures cannot be received", sdpText(enc[0]))
	}
	nameCoded(&s)
	// Compressed streams may leave the picture's size to the stream itself.
	needed := s.Codec == "raw" || s.Codec == "jxs"
	for _, q := range []struct {
		name      string
		to        *int
		low, high int
	}{{"width", &s.Width, 16, 8192}, {"height", &s.Height, 16, 8192}} {
		if v := par[q.name]; v != "" || needed {
			if *q.to, ok = whole(v, q.low, q.high); !ok {
				return bad(q.name)
			}
		}
	}
	if v := par["exactframerate"]; v != "" || needed {
		if s.RateN, s.RateD, ok = exactRate(v); !ok {
			return bad("frame rate")
		}
	}
	if s.Depth, ok = whole(par["depth"], 8, 16); !ok && s.Codec == "raw" {
		return bad("bit depth")
	}
	s.Sampling, s.Colorimetry, s.TCS, s.Range = par["sampling"], par["colorimetry"], par["tcs"], par["range"]
	if s.Codec == "raw" && s.Sampling == "" {
		return bad("sampling")
	}
	_, s.Interlaced = par["interlace"]
	return s, nil
}
