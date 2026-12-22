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
	"log"
	"net"
	"regexp"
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
func splitGroup(s string) (net.IP, int, error) {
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
	case perr != nil || p < 1024 || p > 65534 || p%2 != 0:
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

func inputGroup(c Channel) net.IP {
	u := strings.TrimPrefix(strings.TrimPrefix(c.URL, "udp://"), "rtp://")
	host, _, err := net.SplitHostPort(u)
	if err != nil {
		return nil
	}
	return net.ParseIP(host).To4()
}

// checkMulticast validates and completes the multicast settings of all
// channels: it gives switched-on outputs a free group and refuses groups that
// are used twice or that the server receives from the Polytron.
func checkMulticast(channels []Channel) error {
	inputs := map[string]string{} // group: the channel that receives from it
	for _, c := range channels {
		if ip := inputGroup(c); ip != nil {
			inputs[ip.String()] = c.Name
		}
	}
	used := map[string]string{}
	claim := func(c Channel, g string) error {
		ip, _, err := splitGroup(g)
		if err != nil {
			return fmt.Errorf("%s: %v", c.Name, err)
		}
		if in, ok := inputs[ip.String()]; ok {
			return fmt.Errorf("%s sends to %s, which %s receives from: the server would receive its own output. Give one of them another group", c.Name, ip, in)
		}
		if other, ok := used[ip.String()]; ok {
			return fmt.Errorf("%s is used by both %s and %s; give each its own group", ip, other, c.Name)
		}
		used[ip.String()] = c.Name
		return nil
	}
	for _, c := range channels {
		for _, g := range []string{c.Multicast.Group, c.Multicast.AudioGroup} {
			if g != "" {
				if err := claim(c, g); err != nil {
					return err
				}
			}
		}
	}
	next := func(first string) string {
		ip := net.ParseIP(first).To4()
		for {
			if inputs[ip.String()] == "" && used[ip.String()] == "" {
				return net.JoinHostPort(ip.String(), strconv.Itoa(multicastPort))
			}
			n := binary.BigEndian.Uint32(ip) + 1
			ip = make(net.IP, 4)
			binary.BigEndian.PutUint32(ip, n)
		}
	}
	for i := range channels {
		m := &channels[i].Multicast
		if m.Video && m.Group == "" {
			m.Group = next(firstVideoGroup)
			used[strings.Split(m.Group, ":")[0]] = channels[i].Name
		}
		if m.Audio && m.AudioGroup == "" {
			m.AudioGroup = next(firstAudioGroup)
			used[strings.Split(m.AudioGroup, ":")[0]] = channels[i].Name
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

// sdpVideo describes a channel as MPEG-TS over RTP.
func sdpVideo(c Channel, server, origin string, ttl int) (session, error) {
	ip, port, err := splitGroup(c.Multicast.Group)
	if err != nil {
		return session{}, err
	}
	key := c.ID + "/video"
	body := fmt.Sprintf("s=%s\r\ni=%s\r\nc=IN IP4 %s/%d\r\nt=0 0\r\na=tool:Polytron Webstreamer\r\na=type:broadcast\r\n"+
		"a=x-plgroup:%s\r\na=recvonly\r\nm=video %d RTP/AVP 33\r\na=rtpmap:33 MP2T/90000\r\n",
		c.Name, server, ip, ttl, server, port)
	return newSession(key, ip, origin, body), nil
}

// sdpAudio describes the AES67 sound of a channel.
func sdpAudio(c Channel, server, origin string, ttl int, ptp string) (session, error) {
	ip, port, err := splitGroup(c.Multicast.AudioGroup)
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
			ip, _, _ := splitGroup(c.Multicast.Group)
			if s, err := sdpVideo(c, server, originIP(cfg.MulticastIP, ip), ttl); err == nil {
				res[s.key] = s
			}
		}
		if cfg.AES67 && c.Multicast.Audio && running[c.ID+"/audio"] {
			ip, _, _ := splitGroup(c.Multicast.AudioGroup)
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
	a.conn.WriteToUDP(sapPacket(s, del), &net.UDPAddr{IP: sapAddress(s.group), Port: sapPort})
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
			log.Printf("announcing multicast: %v", err)
			a.conn = nil
			return
		}
		a.conn, a.connKey = conn, key
	}
	for k, s := range a.sessions {
		if n, ok := want[k]; !ok || n.sdp != s.sdp {
			a.send(s, true)
			delete(a.sessions, k)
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
