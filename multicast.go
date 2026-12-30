package main

// Multicast output for the local network. A channel can be sent as MPEG-TS
// over RTP, for VLC and hardware decoders, and its sound as AES67. Both are
// announced with SAP (RFC 2974), so receivers list the channels by name.
// Only a master sends multicast; edges serve viewers on the web.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"net"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Multicast is the multicast output of one channel. Groups are "address:port".
type Multicast struct {
	Video      bool   `json:"video"` // MPEG-TS over RTP
	Plain      bool   `json:"plain"` // MPEG-TS straight over UDP instead, like the Polytron sends
	Group      string `json:"group"`
	Audio      bool   `json:"audio"` // AES67
	AudioGroup string `json:"audioGroup"`
}

func (m Multicast) any() bool { return m.Video || m.Audio }

const (
	firstVideoGroup = "239.255.20.1"
	firstAudioGroup = "239.255.30.1"
	multicastPort   = 5004
	sapPort         = 9875
	aes67Payload    = 97
)

// splitGroup checks a multicast group such as "239.255.20.1:5004".
func splitGroup(s string, odd bool) (net.IP, int, error) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(s))
	if err != nil {
		return nil, 0, fmt.Errorf("%q is not an address with a port, such as 239.255.20.1:5004", s)
	}
	ip := net.ParseIP(host).To4()
	p, perr := strconv.Atoi(port)
	switch {
	case ip == nil || !ip.IsMulticast():
		return nil, 0, fmt.Errorf("%s is not an IPv4 multicast address (224.0.0.0 to 239.255.255.255)", host)
	case ip[0] == 224 && ip[1] == 0 && ip[2] == 0:
		return nil, 0, fmt.Errorf("%s is reserved for the network itself", host)
	case ip.Equal(net.IPv4(239, 255, 255, 255)) || ip.Equal(net.IPv4(224, 2, 127, 254)):
		return nil, 0, fmt.Errorf("%s is used for announcements", host)
	case perr != nil || p < 1024 || p > 65534 || p%2 != 0 && !odd:
		return nil, 0, errors.New("use an even port between 1024 and 65534, such as 5004 (RTP needs the next port for RTCP)")
	}
	return ip, p, nil
}

// sapAddress is where a session is announced: the last address of its scope.
func sapAddress(group net.IP) net.IP {
	switch {
	case group[0] == 239 && group[1] == 255:
		return net.IPv4(239, 255, 255, 255)
	case group[0] == 239 && group[1]&0xfc == 192:
		return net.IPv4(239, 195, 255, 255)
	}
	return net.IPv4(224, 2, 127, 254)
}

// inputAddr is the multicast address and port a channel receives from, such as "224.2.2.1:1234".
func inputAddr(c Channel) (ip net.IP, key string) {
	u := strings.TrimPrefix(strings.TrimPrefix(c.URL, "udp://"), "rtp://")
	host, port, err := net.SplitHostPort(u)
	if err != nil {
		return nil, ""
	}
	if ip = net.ParseIP(host).To4(); ip == nil || !ip.IsMulticast() {
		return nil, ""
	}
	return ip, net.JoinHostPort(ip.String(), port)
}

// checkMulticast validates and completes the multicast settings of all
// channels. Like the Polytron, several outputs may share a group on different
// ports; each output takes its port and the next (RTCP). An output may not use
// an address and port the server receives from, nor one another output uses.
// A switched-on output without a group gets a group of its own: receivers then
// only get the channels they join.
// checkChannels runs the checks that involve more than one field or channel.
// second: there is a second network port for TR-10.
func checkChannels(list []Channel, second bool) error {
	for _, c := range list {
		if err := ndiLoop(c); err != nil {
			return err
		}
		if err := omtLoop(c); err != nil {
			return err
		}
	}
	for i := range list {
		if err := checkTR10(&list[i]); err != nil {
			return fmt.Errorf("%s: %v", list[i].Name, err)
		}
	}
	if err := checkMulticast(list, second); err != nil {
		return err
	}
	return tr10Loop(list)
}

func checkMulticast(channels []Channel, second bool) error {
	inputs := map[string]string{} // "address:port": the channel that receives from it
	inputIPs := map[string]bool{} // groups the server receives from
	used := map[string]string{}   // "address:port": the channel that sends to it
	usedIPs := map[string]bool{}
	for _, c := range channels {
		if ip, key := inputAddr(c); key != "" {
			inputs[key], inputIPs[ip.String()] = c.Name, true
		}
		// One channel may receive what another sends over TR-10, so these
		// groups are only kept from being given out (see also tr10Loop).
		for _, g := range tr10Groups(c) {
			if ip, _, err := splitGroup(g, true); err == nil {
				inputIPs[ip.String()] = true
			}
		}
	}
	claim := func(c Channel, g string) error {
		// NMOS controllers may choose odd ports for TR-10 streams.
		o := c.TR10
		ip, port, err := splitGroup(g, slices.Contains([]string{o.VideoGroup, o.AudioGroup, o.VideoGroup2, o.AudioGroup2}, g))
		if err != nil {
			return fmt.Errorf("%s: %v", c.Name, err)
		}
		ports := []int{port, port + 1}
		if o.FEC && slices.Contains([]string{o.VideoGroup, o.AudioGroup, o.VideoGroup2, o.AudioGroup2}, g) {
			if ports = append(ports, port+2); port > 65533 {
				return fmt.Errorf("%s: with error correction the port can be at most 65533", c.Name)
			}
		}
		for _, p := range ports {
			key := net.JoinHostPort(ip.String(), strconv.Itoa(p))
			if in, ok := inputs[key]; ok {
				return fmt.Errorf("%s sends to %s, which %s receives from: the server would receive its own output. Choose another port or address", c.Name, key, in)
			}
			if other, ok := used[key]; ok && other == c.Name {
				return fmt.Errorf("%s sends to %s twice. Give each output, and each path of a redundant stream, its own address or port", c.Name, key)
			} else if ok {
				return fmt.Errorf("%s is used by both %s and %s. Give each its own port (two apart, four with error correction) or address", key, other, c.Name)
			}
		}
		for _, p := range ports {
			used[net.JoinHostPort(ip.String(), strconv.Itoa(p))] = c.Name
		}
		usedIPs[ip.String()] = true
		return nil
	}
	for _, c := range channels {
		for _, g := range []string{c.Multicast.Group, c.Multicast.AudioGroup, c.TR10.VideoGroup, c.TR10.AudioGroup, c.TR10.VideoGroup2, c.TR10.AudioGroup2} {
			if g != "" {
				if err := claim(c, g); err != nil {
					return err
				}
			}
		}
	}
	next := func(first string) string {
		ip := net.ParseIP(first).To4()
		for inputIPs[ip.String()] || usedIPs[ip.String()] {
			n := binary.BigEndian.Uint32(ip) + 1
			ip = make(net.IP, 4)
			binary.BigEndian.PutUint32(ip, n)
		}
		return net.JoinHostPort(ip.String(), strconv.Itoa(multicastPort))
	}
	for i := range channels {
		m := &channels[i].Multicast
		if m.Video && m.Group == "" {
			m.Group = next(firstVideoGroup)
			claim(channels[i], m.Group)
		}
		if m.Audio && m.AudioGroup == "" {
			m.AudioGroup = next(firstAudioGroup)
			claim(channels[i], m.AudioGroup)
		}
		o := &channels[i].TR10
		if o.Video != "" && o.VideoGroup == "" {
			o.VideoGroup = next(firstTR10VideoGroup)
			claim(channels[i], o.VideoGroup)
		}
		if o.Audio && o.AudioGroup == "" {
			o.AudioGroup = next(firstTR10AudioGroup)
			claim(channels[i], o.AudioGroup)
		}
		if second && o.Video != "" && o.VideoGroup2 == "" {
			o.VideoGroup2 = next(secondTR10VideoGroup)
			claim(channels[i], o.VideoGroup2)
		}
		if second && o.Audio && o.AudioGroup2 == "" {
			o.AudioGroup2 = next(secondTR10AudioGroup)
			claim(channels[i], o.AudioGroup2)
		}
	}
	return nil
}

// multicastSocket sends on the chosen network port with the given TTL.
func multicastSocket(ifaceIP string, ttl int) (*net.UDPConn, error) {
	lc := net.ListenConfig{Control: func(_, _ string, rc syscall.RawConn) error {
		var err error
		rc.Control(func(fd uintptr) {
			if ip := net.ParseIP(ifaceIP).To4(); ip != nil {
				err = syscall.SetsockoptInet4Addr(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF, [4]byte(ip))
			}
			if err == nil {
				err = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_TTL, ttl)
			}
		})
		return err
	}}
	c, err := lc.ListenPacket(context.Background(), "udp4", "0.0.0.0:0")
	if err != nil {
		return nil, err
	}
	return c.(*net.UDPConn), nil
}

// originIP is the address multicast to group leaves from, for SAP and SDP.
func originIP(ifaceIP string, group net.IP) string {
	if ip := net.ParseIP(ifaceIP).To4(); ip != nil {
		return ip.String()
	}
	c, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: group, Port: sapPort})
	if err != nil {
		return "0.0.0.0"
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String()
}

func multicastTTL(cfg Config) int {
	if cfg.MulticastTTL < 1 || cfg.MulticastTTL > 255 {
		return 8
	}
	return cfg.MulticastTTL
}

// ---- SAP ----

type session struct {
	key    string // channel id and kind
	group  net.IP
	origin string
	sdp    string
}

func sessionID(key string) uint32 { return crc32.ChecksumIEEE([]byte(key)) }

// sdpVideo describes a channel as MPEG-TS over RTP, or straight over UDP.
func sdpVideo(c Channel, server, origin string, ttl int) (session, error) {
	ip, port, err := splitGroup(c.Multicast.Group, false)
	if err != nil {
		return session{}, err
	}
	key := c.ID + "/video"
	media := "RTP/AVP 33\r\na=rtpmap:33 MP2T/90000"
	if c.Multicast.Plain {
		media = "udp 33" // VLC and IPTV receivers read this as plain UDP with MPEG-TS
	}
	body := fmt.Sprintf("s=%s\r\ni=%s\r\nc=IN IP4 %s/%d\r\nt=0 0\r\na=tool:Polytron Webstreamer\r\na=type:broadcast\r\n"+
		"a=x-plgroup:%s\r\na=recvonly\r\nm=video %d %s\r\n",
		c.Name, server, ip, ttl, server, port, media)
	return newSession(key, ip, origin, body), nil
}

// sdpAudio describes the AES67 sound of a channel.
func sdpAudio(c Channel, server, origin string, ttl int, ptp string) (session, error) {
	ip, port, err := splitGroup(c.Multicast.AudioGroup, false)
	if err != nil {
		return session{}, err
	}
	key := c.ID + "/audio"
	body := fmt.Sprintf("s=%s (audio)\r\ni=%s\r\nc=IN IP4 %s/%d\r\nt=0 0\r\na=tool:Polytron Webstreamer\r\na=type:broadcast\r\n"+
		"a=x-plgroup:%s\r\na=recvonly\r\nm=audio %d RTP/AVP %d\r\na=rtpmap:%d L24/48000/2\r\na=ptime:1\r\na=maxptime:1\r\n"+
		"a=ts-refclk:%s\r\na=mediaclk:direct=0\r\n",
		c.Name, server, ip, ttl, server, port, aes67Payload, aes67Payload, ptpRefClock(ptp))
	return newSession(key, ip, origin, body), nil
}

// ptpRefClock is the clock the AES67 timestamps follow. Without a grandmaster
// ID the server says its clock is traceable to a common time (for example GPS
// through PTP or NTP).
func ptpRefClock(gm string) string {
	if gm == "" {
		return "ptp=traceable"
	}
	return "ptp=IEEE1588-2008:" + gm
}

// ptpPattern matches a grandmaster clock ID with its domain, such as 00-1D-C1-FF-FE-12-34-56:0.
var ptpPattern = regexp.MustCompile(`^[0-9A-F]{2}(-[0-9A-F]{2}){7}:[0-9]{1,3}$`)

func newSession(key string, group net.IP, origin, body string) session {
	head := fmt.Sprintf("v=0\r\no=- %d %d IN IP4 %s\r\n", sessionID(key), crc32.ChecksumIEEE([]byte(body)), origin)
	return session{key: key, group: group, origin: origin, sdp: head + body}
}

// sapPacket builds an announcement (or a deletion) of one session.
func sapPacket(s session, del bool) []byte {
	flags := byte(0x20) // version 1, IPv4, announcement
	if del {
		flags |= 0x04
	}
	hash := uint16(crc32.ChecksumIEEE([]byte(s.sdp)))
	b := []byte{flags, 0, byte(hash >> 8), byte(hash)}
	b = append(b, net.ParseIP(s.origin).To4()...)
	b = append(b, "application/sdp\x00"...)
	return append(b, s.sdp...)
}

// Announcer sends SAP announcements for the multicast outputs that are running.
type Announcer struct {
	store   *Store
	manager *Manager

	mu       sync.Mutex
	conn     *net.UDPConn
	connKey  string
	broken   bool // sending failed, for example because the network port was replaced
	sessions map[string]session
	sent     map[string]time.Time
}

func newAnnouncer(store *Store, manager *Manager) *Announcer {
	return &Announcer{store: store, manager: manager, sessions: map[string]session{}, sent: map[string]time.Time{}}
}

// wanted lists the sessions that should be announced now.
func (a *Announcer) wanted(cfg Config) map[string]session {
	res := map[string]session{}
	if cfg.Role != "master" {
		return res
	}
	running := a.manager.multicastRunning()
	ttl, server := multicastTTL(cfg), hostName()
	for _, c := range cfg.Channels {
		if !c.Enabled {
			continue
		}
		if c.Multicast.Video && running[c.ID+"/video"] {
			ip, _, _ := splitGroup(c.Multicast.Group, false)
			if s, err := sdpVideo(c, server, originIP(cfg.MulticastIP, ip), ttl); err == nil {
				res[s.key] = s
			}
		}
		if cfg.AES67 && c.Multicast.Audio && running[c.ID+"/audio"] {
			ip, _, _ := splitGroup(c.Multicast.AudioGroup, false)
			if s, err := sdpAudio(c, server, originIP(cfg.MulticastIP, ip), ttl, cfg.PTPClock); err == nil {
				res[s.key] = s
			}
		}
	}
	return res
}

func (a *Announcer) send(s session, del bool) {
	if a.conn == nil {
		return
	}
	if _, err := a.conn.WriteToUDP(sapPacket(s, del), &net.UDPAddr{IP: sapAddress(s.group), Port: sapPort}); err != nil {
		calmLog.print("announcing multicast", err.Error())
		a.broken = true
	}
}

// tick announces new and changed sessions at once, repeats the others every
// few seconds and deletes those that stopped. RFC 2974 asks for a slower
// pace on large networks; receivers such as VLC then take minutes to list a
// channel, so this repeats faster, like AES67 devices do.
func (a *Announcer) tick() {
	cfg := a.store.get()
	want := a.wanted(cfg)
	a.mu.Lock()
	defer a.mu.Unlock()
	key := fmt.Sprint(cfg.MulticastIP, "|", multicastTTL(cfg))
	if a.broken && a.conn != nil {
		a.conn.Close()
		a.conn = nil // a new socket finds the port that has the address now
	}
	a.broken = false
	if a.conn == nil || a.connKey != key {
		if a.conn != nil {
			for _, s := range a.sessions {
				a.send(s, true)
			}
			a.conn.Close()
			a.sessions = map[string]session{}
		}
		conn, err := multicastSocket(cfg.MulticastIP, multicastTTL(cfg))
		if err != nil {
			calmLog.print("announcing multicast", err.Error())
			a.conn = nil
			return
		}
		a.conn, a.connKey = conn, key
	}
	for k, s := range a.sessions {
		if n, ok := want[k]; !ok || n.sdp != s.sdp {
			a.send(s, true)
			delete(a.sessions, k)
			delete(a.sent, k)
		}
	}
	interval := sapInterval(want)
	for k, s := range want {
		if _, known := a.sessions[k]; !known || time.Since(a.sent[k]) >= interval {
			a.send(s, false)
			a.sessions[k], a.sent[k] = s, time.Now()
		}
	}
}

// sapInterval keeps announcements under about 4 kbit/s, and at least 5 seconds apart.
func sapInterval(sessions map[string]session) time.Duration {
	bits := 0
	for _, s := range sessions {
		bits += (len(s.sdp) + 24 + 28) * 8
	}
	return max(5*time.Second, time.Duration(bits)*time.Second/4000)
}

func (a *Announcer) run(ctx context.Context) {
	for {
		a.tick()
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// close tells receivers that all sessions ended.
func (a *Announcer) close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, s := range a.sessions {
		a.send(s, true)
	}
	a.sessions = map[string]session{}
	if a.conn != nil {
		a.conn.Close()
		a.conn = nil
	}
}

// sessionsView lists what is being announced, for the interface.
func (a *Announcer) sessionsView() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	list := []string{}
	for k := range a.sessions {
		list = append(list, k)
	}
	sort.Strings(list)
	return list
}
