package main

// Redundant streams (SMPTE ST 2022-7): with a second network port every
// TR-10 stream takes two ways, the same packets over each, and a receiver
// takes from one what is missing on the other. A cable or a switch can then
// fail without a picture lost. Without a second port nothing of this is used.
//
// Both ways belong to one program (tools/tr10-bridge), which goes on when a
// port fails and opens it again later. So the state of a port must never get
// into what decides about a new start (keys of programs, NMOSConfig): that
// would interrupt the way that still works.
//
// The clock (PTP) and NMOS stay on the first port. When the first network
// fails the streams go on over the second, but controllers cannot reach this
// server until it is back.

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const (
	secondTR10VideoGroup = "239.255.41.1"
	secondTR10AudioGroup = "239.255.51.1"
)

// tr10Second is the address of the second port, empty: there is none.
func tr10Second(cfg Config) string {
	if cfg.MulticastIP == "" {
		return ""
	}
	return cfg.TR10.SecondIP
}

// checkPorts checks the choice of the two network ports.
func checkPorts(cfg Config, was Config) error {
	second := cfg.TR10.SecondIP
	switch {
	case second == "":
		return nil
	case net.ParseIP(second).To4() == nil:
		return errors.New("unknown second network port")
	case !cfg.TR10.Enabled:
		return nil // the field is not to be seen, and nothing uses it
	case cfg.MulticastIP == "":
		return errors.New("redundant streams need a chosen network port for multicast, not Automatic")
	case cfg.MulticastIP == second:
		return errors.New("the two network ports of redundant streams must be different ones")
	case was.TR10.Enabled && second == was.TR10.SecondIP && cfg.MulticastIP == was.MulticastIP:
		return nil // a cable that is unplugged now must not block other changes
	}
	all, _ := net.Interfaces()
	names, nets := [2]string{}, [2]*net.IPNet{}
	for _, i := range all {
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			for k, ip := range []string{cfg.MulticastIP, second} {
				if n, ok := a.(*net.IPNet); ok && n.IP.String() == ip {
					names[k], nets[k] = i.Name, n
				}
			}
		}
	}
	if names[0] == "" || names[1] == "" {
		return nil // one is not connected
	}
	if names[0] == names[1] {
		return fmt.Errorf("both addresses belong to the network port %s, redundant streams need two", names[0])
	}
	if nets[0].Contains(nets[1].IP) || nets[1].Contains(nets[0].IP) {
		return errors.New("the two network ports of redundant streams must be in different networks")
	}
	return nil
}

// secondPortChanged puts the channels in order when the second port comes or goes.
func secondPortChanged(c *Config, was Config) error {
	now, before := tr10Second(*c) != "", tr10Second(was) != ""
	if now == before {
		return nil
	}
	for i := range c.Channels {
		ch := &c.Channels[i]
		if !now { // hidden from now on, so it must not hold groups or switch anything off
			o := &ch.TR10
			o.VideoGroup2, o.AudioGroup2, o.VideoPathOff, o.AudioPathOff = "", "", [2]bool{}, [2]bool{}
			continue
		}
		// What a controller connected while there was one port.
		for kind, t := range map[string]*TR10Receive{"video": &ch.TR10In.Video, "audio": &ch.TR10In.Audio} {
			s, err := tr10Stream(t.SDP, kind)
			if err == nil && s.Path2.Group != "" && t.Group2 == "" && t.Source == s.Source && t.Group == net.JoinHostPort(s.Group, strconv.Itoa(s.Port)) {
				t.Group2, t.Source2 = net.JoinHostPort(s.Path2.Group, strconv.Itoa(s.Path2.Port)), s.Path2.Source
			}
		}
	}
	return checkChannels(c.Channels, now)
}

// tr10MAC names this machine's clock. With two ports it stays the same when
// the first is gone, because a new description makes receivers connect again.
func tr10MAC(cfg Config) string {
	ip := tr10IP(cfg)
	name, mac, _ := portOf(ip)
	if name == "" && tr10Second(cfg) != "" {
		_, known := portKnown(ip)
		return cmp.Or(known, mac)
	}
	return mac
}

// portKnown is a port as it was when it was there the last time.
func portKnown(ip string) (name, mac string) {
	portOf(ip)
	ports.Lock()
	defer ports.Unlock()
	return ports.of[ip].known, ports.of[ip].knownMAC
}

// tr10Speed is the speed of the slower port that is known.
func tr10Speed(cfg Config) int {
	_, _, speed := portOf(tr10IP(cfg))
	if second := tr10Second(cfg); second != "" {
		if _, _, s := portOf(second); s > 0 && (speed == 0 || s < speed) {
			speed = s
		}
	}
	return speed
}

// tr10Fastest is the speed of the faster port that a stream uses: a second
// port that is too slow must not keep the first from sending.
func tr10Fastest(cfg Config, off [2]bool) (speed int) {
	second := tr10Second(cfg)
	if second == "" {
		return tr10Speed(cfg)
	}
	for i, ip := range []string{tr10IP(cfg), second} {
		if _, _, s := portOf(ip); !off[i] {
			speed = max(speed, s)
		}
	}
	return speed
}

// portLinked tells whether something is connected to a port. A sender does
// not notice a pulled cable by itself.
func portLinked(ip string) bool {
	name, _, _ := portOf(ip)
	if name == "" {
		return false
	}
	b, err := os.ReadFile("/sys/class/net/" + name + "/carrier") // fails for a port that is switched off
	return err == nil && strings.TrimSpace(string(b)) == "1"
}

func tr10Linked(cfg Config) [2]bool {
	return [2]bool{portLinked(tr10IP(cfg)), portLinked(tr10Second(cfg))}
}

// tr10Ports are the helper's options for the network ports.
func tr10Ports(cfg Config) []string {
	args := []string{"--if", tr10IP(cfg)}
	if second := tr10Second(cfg); second != "" {
		args = append(args, "--if2", second)
	}
	return args
}

// tr10SendTo are the helper's options for where a stream goes.
func tr10SendTo(cfg Config, kind, group, group2 string, off [2]bool) (args []string) {
	if tr10Second(cfg) == "" {
		group2, off = "", [2]bool{}
	}
	if group != "" && !off[0] {
		args = append(args, "--"+kind+"-group", group)
	}
	if group2 != "" && !off[1] {
		args = append(args, "--"+kind+"-group2", group2)
	}
	return args
}

// secondWay completes the description of a sent stream.
func (s *StreamInfo) secondWay(cfg Config, group string) {
	ip, port, err := splitGroup(group, true)
	if second := tr10Second(cfg); second != "" && err == nil {
		s.Path2 = StreamPath{Group: ip.String(), Source: second, Port: port, TTL: s.TTL, Payload: s.Payload}
	}
}

// use describes what to receive now: only over the ports this server has, and
// without a path that is switched off.
func (t TR10Receive) use(cfg Config, kind string) (StreamInfo, error) {
	s, err := t.stream(kind)
	if err != nil {
		return s, err
	}
	off := t.PathOff
	if tr10Second(cfg) == "" {
		off = [2]bool{false, true}
	}
	if s = s.without(off); s.Group == "" && s.Path2.Group == "" {
		return s, fmt.Errorf("the %s stream comes over no path that is switched on", kind)
	}
	return s, nil
}

// ---- how the paths are doing ----

type tr10PathEvent struct {
	Kind      string
	Works     [2]bool  // sent
	Quiet     [2]int64 `json:"quiet_ms"` // received; -1: nothing came yet
	Apart     int      `json:"apart_us"`
	Foreign   int64
	Protected bool
}

// pathWatch keeps the last report of the streams of a program.
type pathWatch struct {
	mu   sync.Mutex
	last map[string]tr10PathEvent
	bad  int // reports in a row without protection
	told bool
}

// PathStatus is for the interface.
type PathStatus struct {
	OK        [2]bool `json:"ok"`
	Protected bool    `json:"protected"`
	Note      string  `json:"note,omitempty"`
}

func (w *pathWatch) clear() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.last, w.bad, w.told = nil, 0, false
}

// note takes a report, every 5 seconds for each stream. A state that lasts is
// logged. linked: a cable is in the ports, for a sender.
func (w *pathWatch) note(label string, e tr10Event, linked [2]bool) {
	if e.Event == "received_paths" {
		for i, ms := range e.Quiet {
			e.Works[i] = ms >= 0 && ms < 1000
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.last == nil {
		w.last = map[string]tr10PathEvent{}
	}
	w.last[e.Kind] = e.tr10PathEvent
	if s := w.sum(linked); s.Protected {
		if w.told {
			calmLog.print(label, "both networks work again")
		}
		w.bad, w.told = 0, false
	} else if w.bad++; w.bad >= 4 && !w.told {
		w.told = true
		calmLog.print(label, "the redundant streams are not protected: "+cmp.Or(s.Note, "copies are missing"))
	}
}

func (w *pathWatch) view(linked [2]bool) *PathStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.last) == 0 {
		return nil
	}
	return w.sum(linked)
}

func (w *pathWatch) sum(linked [2]bool) *PathStatus {
	s := &PathStatus{OK: linked, Protected: linked[0] && linked[1]}
	for _, kind := range []string{"video", "audio"} {
		e, ok := w.last[kind]
		if !ok {
			continue
		}
		s.Protected = s.Protected && e.Protected
		for i := range s.OK {
			s.OK[i] = s.OK[i] && e.Works[i]
		}
		if e.Protected {
			continue
		}
		if e.Foreign > 0 {
			s.Note = "the two networks carry different streams"
		} else if e.Apart > 10_000 {
			s.Note = "one network is " + strconv.Itoa(e.Apart/1000) + " ms behind the other, 10 ms can be evened out"
		}
	}
	for i, ok := range s.OK {
		if !ok {
			s.Note = "the " + [2]string{"first", "second"}[i] + " network does not work"
		}
	}
	if !s.OK[0] && !s.OK[1] {
		s.Note = "neither network works"
	}
	if !s.Protected && s.Note == "" {
		s.Note = "packets are missing or come too late on one of the networks"
	}
	return s
}

// oneWay says it when a controller switched a path of a stream off. The other
// stream alone would look protected.
func (s *PathStatus) oneWay(off ...[2]bool) *PathStatus {
	if s != nil && s.Protected && slices.ContainsFunc(off, func(o [2]bool) bool { return o[0] != o[1] }) {
		s.Protected, s.Note = false, "a controller switched one of the networks off"
	}
	return s
}
