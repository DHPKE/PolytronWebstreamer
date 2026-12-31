package main

// DNS service discovery (RFC 6763) for NMOS and OMT: over multicast on the local
// network (mDNS, RFC 6762) and over the DNS servers of the machine. It works
// beside avahi, which may answer for the same machine: the socket is shared
// and the host name is an own one.

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	dnsA    = 1
	dnsPTR  = 12
	dnsTXT  = 16
	dnsSRV  = 33
	dnsANY  = 255
	dnsMax  = 9000
	maxInfo = 500 // records in one message
)

type dnsQuestion struct {
	Name string
	Type uint16
	QU   bool // a unicast answer is welcome
}

type dnsRecord struct {
	Name   string
	Type   uint16
	TTL    uint32
	Flush  bool // the only record of its kind
	Target string
	Port   int
	Pri    int
	TXT    []string
	IP     net.IP
}

type dnsMessage struct {
	ID        uint16
	Answer    bool
	Questions []dnsQuestion
	Records   []dnsRecord
}

// ---- the format of messages (RFC 1035) ----

func putName(b []byte, name string) []byte {
	for _, l := range splitName(name) {
		if len(l) > 63 {
			l = l[:63]
		}
		b = append(append(b, byte(len(l))), l...)
	}
	return append(b, 0)
}

// splitName divides a name into labels. Dots and backslashes in a label are
// written with a backslash.
func splitName(name string) []string {
	var labels []string
	var l []byte
	for i := 0; i < len(name); i++ {
		switch {
		case name[i] == '\\' && i+1 < len(name):
			i++
			l = append(l, name[i])
		case name[i] == '.':
			if len(l) > 0 {
				labels = append(labels, string(l))
			}
			l = nil
		default:
			l = append(l, name[i])
		}
	}
	if len(l) > 0 {
		labels = append(labels, string(l))
	}
	return labels
}

func escapeLabel(l string) string {
	return strings.NewReplacer(`\`, `\\`, ".", `\.`).Replace(l)
}

func (m dnsMessage) pack() []byte {
	flags := uint16(0)
	if m.Answer {
		flags = 0x8400
	} else if m.ID != 0 {
		flags = 0x0100 // ask the DNS server to look further
	}
	b := binary.BigEndian.AppendUint16(nil, m.ID)
	for _, v := range []uint16{flags, uint16(len(m.Questions)), uint16(len(m.Records)), 0, 0} {
		b = binary.BigEndian.AppendUint16(b, v)
	}
	for _, q := range m.Questions {
		class := uint16(1)
		if q.QU {
			class |= 0x8000
		}
		b = binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(putName(b, q.Name), q.Type), class)
	}
	for _, r := range m.Records {
		class := uint16(1)
		if r.Flush {
			class |= 0x8000
		}
		b = binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(putName(b, r.Name), r.Type), class)
		b = binary.BigEndian.AppendUint32(b, r.TTL)
		var d []byte
		switch r.Type {
		case dnsPTR:
			d = putName(nil, r.Target)
		case dnsSRV:
			d = putName([]byte{0, 0, 0, 0, byte(r.Port >> 8), byte(r.Port)}, r.Target)
		case dnsTXT:
			for _, t := range r.TXT {
				d = append(append(d, byte(len(t))), t...)
			}
			if len(d) == 0 {
				d = []byte{0}
			}
		case dnsA:
			d = r.IP.To4()
		}
		b = append(binary.BigEndian.AppendUint16(b, uint16(len(d))), d...)
	}
	return b
}

var errDNS = errors.New("not a DNS message")

func getName(b []byte, at int) (name string, next int, err error) {
	var labels []string
	total, jumps := 0, 0
	for {
		if at >= len(b) {
			return "", 0, errDNS
		}
		n := int(b[at])
		switch {
		case n == 0:
			if next == 0 {
				next = at + 1
			}
			return strings.Join(labels, "."), next, nil
		case n&0xc0 == 0xc0:
			if at+1 >= len(b) || jumps == 20 {
				return "", 0, errDNS
			}
			if next == 0 {
				next = at + 2
			}
			jumps++
			at = int(binary.BigEndian.Uint16(b[at:]) & 0x3fff)
		case n > 63 || at+1+n > len(b) || total+n > 255:
			return "", 0, errDNS
		default:
			labels = append(labels, escapeLabel(string(b[at+1:at+1+n])))
			total += n + 1
			at += 1 + n
		}
	}
}

func unpackDNS(b []byte) (m dnsMessage, err error) {
	if len(b) < 12 {
		return m, errDNS
	}
	m.ID, m.Answer = binary.BigEndian.Uint16(b), b[2]&0x80 != 0
	questions := int(binary.BigEndian.Uint16(b[4:]))
	records := int(binary.BigEndian.Uint16(b[6:])) + int(binary.BigEndian.Uint16(b[8:])) + int(binary.BigEndian.Uint16(b[10:]))
	if questions+records > maxInfo {
		return m, errDNS
	}
	at := 12
	for range questions {
		var q dnsQuestion
		if q.Name, at, err = getName(b, at); err != nil || at+4 > len(b) {
			return m, errDNS
		}
		q.Type, q.QU = binary.BigEndian.Uint16(b[at:]), b[at+2]&0x80 != 0
		at += 4
		m.Questions = append(m.Questions, q)
	}
	for range records {
		var r dnsRecord
		if r.Name, at, err = getName(b, at); err != nil || at+10 > len(b) {
			return m, errDNS
		}
		r.Type, r.Flush, r.TTL = binary.BigEndian.Uint16(b[at:]), b[at+2]&0x80 != 0, binary.BigEndian.Uint32(b[at+4:])
		n := int(binary.BigEndian.Uint16(b[at+8:]))
		at += 10
		if at+n > len(b) {
			return m, errDNS
		}
		switch d := b[at : at+n]; r.Type {
		case dnsPTR:
			if r.Target, _, err = getName(b, at); err != nil {
				return m, err
			}
		case dnsSRV:
			if n < 7 {
				return m, errDNS
			}
			r.Pri, r.Port = int(binary.BigEndian.Uint16(d)), int(binary.BigEndian.Uint16(d[4:]))
			if r.Target, _, err = getName(b, at+6); err != nil {
				return m, err
			}
		case dnsTXT:
			for i := 0; i < len(d); i += 1 + int(d[i]) {
				if i+1+int(d[i]) > len(d) {
					return m, errDNS
				}
				if d[i] > 0 {
					r.TXT = append(r.TXT, string(d[i+1:i+1+int(d[i])]))
				}
			}
		case dnsA:
			if n != 4 {
				return m, errDNS
			}
			r.IP = append(net.IP(nil), d...)
		}
		at += n
		m.Records = append(m.Records, r)
	}
	return m, nil
}

// ---- found services ----

type dnsService struct {
	Name string // the instance
	Host string // the machine, in small letters without a dot at the end
	IP   string
	Port int
	TXT  map[string]string
}

func (s dnsService) addr() string { return net.JoinHostPort(s.IP, strconv.Itoa(s.Port)) }

// dnsCache gathers records until services are complete.
type dnsCache struct {
	ptr map[string][]string // of a service type
	srv map[string]dnsRecord
	txt map[string][]string
	a   map[string]net.IP
}

func newDNSCache() *dnsCache {
	return &dnsCache{map[string][]string{}, map[string]dnsRecord{}, map[string][]string{}, map[string]net.IP{}}
}

func (c *dnsCache) add(list []dnsRecord) {
	if len(c.srv)+len(c.a)+len(c.txt)+len(c.ptr) > 5000 {
		return
	}
	for _, r := range list {
		name := strings.ToLower(r.Name)
		switch r.Type {
		case dnsPTR:
			var keep []string
			for _, t := range c.ptr[name] {
				if !strings.EqualFold(t, r.Target) {
					keep = append(keep, t)
				}
			}
			if r.TTL > 0 && len(keep) < 2000 {
				keep = append(keep, r.Target)
			}
			c.ptr[name] = keep
		case dnsSRV:
			c.srv[name] = r
		case dnsTXT:
			c.txt[name] = r.TXT
		case dnsA:
			c.a[name] = r.IP
		}
	}
}

// services lists what is complete, and the questions for what is not.
func (c *dnsCache) services(kind string) (list []dnsService, missing []dnsQuestion) {
	for _, name := range c.ptr[strings.ToLower(kind)] {
		labels := splitName(name)
		if len(labels) == 0 {
			continue
		}
		n := strings.ToLower(name)
		srv, ok := c.srv[n]
		if !ok {
			missing = append(missing, dnsQuestion{Name: name, Type: dnsSRV}, dnsQuestion{Name: name, Type: dnsTXT})
			continue
		}
		txt, ok := c.txt[n]
		if !ok {
			missing = append(missing, dnsQuestion{Name: name, Type: dnsTXT})
			continue
		}
		ip := c.a[strings.ToLower(srv.Target)]
		if ip == nil {
			missing = append(missing, dnsQuestion{Name: srv.Target, Type: dnsA})
			continue
		}
		s := dnsService{Name: labels[0], Host: strings.TrimSuffix(strings.ToLower(srv.Target), "."), IP: ip.String(), Port: srv.Port, TXT: map[string]string{}}
		for _, t := range txt {
			k, v, _ := strings.Cut(t, "=")
			s.TXT[strings.ToLower(k)] = v
		}
		list = append(list, s)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	return list, missing
}

// ---- multicast ----

var mdnsGroup = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}

type mdns struct {
	conn *net.UDPConn
	ip   net.IP
	host string // such as polytron-1a2b3c4d.local

	mu      sync.Mutex
	offers  map[string]mdnsOffer // by offerKey
	listens map[chan dnsMessage]bool
}

type mdnsOffer struct {
	kind string // the service type, such as _nmos-node._tcp.local
	name string // the instance, one label
	port int
	txt  []string
}

func offerKey(kind, name string) string { return strings.ToLower(name) + "." + kind }

// openMDNS joins the mDNS group on one network port. The socket is bound to
// the group, so avahi keeps getting its own unicast answers.
func openMDNS(ip, host string) (*mdns, error) {
	addr := net.ParseIP(ip).To4()
	if addr == nil {
		return nil, errors.New("mDNS needs an IPv4 address")
	}
	lc := net.ListenConfig{Control: func(_, _ string, rc syscall.RawConn) error {
		var err error
		rc.Control(func(fd uintptr) {
			s := int(fd)
			const reusePort = 15 // SO_REUSEPORT, as avahi sets it
			syscall.SetsockoptInt(s, syscall.SOL_SOCKET, reusePort, 1)
			if err = syscall.SetsockoptInt(s, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); err != nil {
				return
			}
			if err = syscall.SetsockoptIPMreq(s, syscall.IPPROTO_IP, syscall.IP_ADD_MEMBERSHIP,
				&syscall.IPMreq{Multiaddr: [4]byte{224, 0, 0, 251}, Interface: [4]byte(addr)}); err != nil {
				return
			}
			syscall.SetsockoptInt(s, syscall.IPPROTO_IP, 49, 0) // IP_MULTICAST_ALL: only this network port
			if err = syscall.SetsockoptInet4Addr(s, syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF, [4]byte(addr)); err != nil {
				return
			}
			err = syscall.SetsockoptInt(s, syscall.IPPROTO_IP, syscall.IP_MULTICAST_TTL, 255)
		})
		return err
	}}
	c, err := lc.ListenPacket(context.Background(), "udp4", mdnsGroup.String())
	if err != nil {
		return nil, err
	}
	return &mdns{conn: c.(*net.UDPConn), ip: addr, host: host, offers: map[string]mdnsOffer{}, listens: map[chan dnsMessage]bool{}}, nil
}

// rejoin joins the group again after the network port was gone for a while,
// such as a USB adapter: Linux then forgets the group. Otherwise it is refused
// and nothing happens.
func (m *mdns) rejoin() {
	rc, err := m.conn.SyscallConn()
	if err != nil {
		return
	}
	rc.Control(func(fd uintptr) {
		if syscall.SetsockoptIPMreq(int(fd), syscall.IPPROTO_IP, syscall.IP_ADD_MEMBERSHIP,
			&syscall.IPMreq{Multiaddr: [4]byte{224, 0, 0, 251}, Interface: [4]byte(m.ip)}) == nil {
			syscall.SetsockoptInet4Addr(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF, [4]byte(m.ip))
		}
	})
}

func (m *mdns) run(ctx context.Context) {
	go func() {
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
			case <-time.After(time.Minute):
				m.rejoin()
			}
		}
		m.conn.Close()
	}()
	b := make([]byte, dnsMax)
	for {
		n, from, err := m.conn.ReadFromUDP(b)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			time.Sleep(100 * time.Millisecond) // such as a network port that went down
			continue
		}
		msg, err := unpackDNS(b[:n])
		if err != nil {
			continue
		}
		if !msg.Answer {
			m.answer(msg, from)
			continue
		}
		if from.Port != 5353 {
			continue // answers come from this port only
		}
		m.mu.Lock()
		for c := range m.listens {
			select {
			case c <- msg:
			default:
			}
		}
		m.mu.Unlock()
	}
}

func (m *mdns) records(kind string, o mdnsOffer, ttl uint32) []dnsRecord {
	name := escapeLabel(o.name) + "." + kind
	return []dnsRecord{{Name: kind, Type: dnsPTR, TTL: ttl, Target: name},
		{Name: name, Type: dnsSRV, TTL: min(ttl, 120), Flush: true, Target: m.host, Port: o.port},
		{Name: name, Type: dnsTXT, TTL: ttl, Flush: true, TXT: o.txt},
		{Name: m.host, Type: dnsA, TTL: min(ttl, 120), Flush: true, IP: m.ip}}
}

const mdnsTTL = 4500

func (m *mdns) answer(q dnsMessage, from *net.UDPAddr) {
	res := dnsMessage{Answer: true}
	m.mu.Lock()
	kinds := map[string]bool{}
	var host *dnsRecord
	any := false
	for _, o := range m.offers {
		kind, all := o.kind, m.records(o.kind, o, mdnsTTL)
		hit := false
		for _, x := range q.Questions {
			for i, r := range all {
				// The host name alone is an answer too, but no reason to send the service.
				if (x.Type == r.Type || x.Type == dnsANY) && strings.EqualFold(x.Name, r.Name) {
					if i == 3 {
						host = &r
					} else {
						hit = true
					}
				}
			}
			if x.Type == dnsPTR && strings.EqualFold(x.Name, "_services._dns-sd._udp.local") && !kinds[kind] {
				kinds[kind] = true
				res.Records = append(res.Records, dnsRecord{Name: x.Name, Type: dnsPTR, TTL: mdnsTTL, Target: kind})
			}
		}
		if hit {
			res.Records = append(res.Records, all...)
			any = true
		}
	}
	if host != nil && !any {
		res.Records = append(res.Records, *host)
	}
	m.mu.Unlock()
	if len(res.Records) == 0 {
		return
	}
	if from.Port != 5353 { // a simple resolver, which expects its own question back
		res.ID, res.Questions = q.ID, q.Questions
		for i := range res.Records {
			res.Records[i].Flush, res.Records[i].TTL = false, min(res.Records[i].TTL, 10)
		}
		m.conn.WriteToUDP(res.pack(), from)
		return
	}
	// Many sources do not fit into one packet. Their records stay together by four.
	for all := res.Records; len(all) > 0; {
		n := min(len(all), 20)
		m.conn.WriteToUDP(dnsMessage{Answer: true, Records: all[:n]}.pack(), mdnsGroup)
		all = all[n:]
	}
}

// offer announces a service, or its changed TXT record.
func (m *mdns) offer(kind string, o mdnsOffer) {
	o.kind = kind
	key := offerKey(kind, o.name)
	m.mu.Lock()
	m.offers[key] = o
	b := dnsMessage{Answer: true, Records: m.records(kind, o, mdnsTTL)}.pack()
	m.mu.Unlock()
	m.conn.WriteToUDP(b, mdnsGroup)
	time.AfterFunc(time.Second, func() { // announcements are sent twice (RFC 6762 section 8.3)
		m.mu.Lock()
		now, ok := m.offers[key]
		m.mu.Unlock()
		if ok && now.port == o.port && strings.Join(now.txt, "|") == strings.Join(o.txt, "|") {
			m.conn.WriteToUDP(b, mdnsGroup)
		}
	})
}

func (m *mdns) withdraw(kind, name string) {
	key := offerKey(kind, name)
	m.mu.Lock()
	o, ok := m.offers[key]
	delete(m.offers, key)
	m.mu.Unlock()
	if ok {
		// The address stays: other services of this machine may use the name.
		m.conn.WriteToUDP(dnsMessage{Answer: true, Records: m.records(kind, o, 0)[:3]}.pack(), mdnsGroup)
	}
}

func (m *mdns) listen() (chan dnsMessage, func()) {
	c := make(chan dnsMessage, 64)
	m.mu.Lock()
	m.listens[c] = true
	m.mu.Unlock()
	return c, func() {
		m.mu.Lock()
		delete(m.listens, c)
		m.mu.Unlock()
	}
}

// browse looks for services such as "_nmos-register._tcp" for the given time.
func (m *mdns) browse(ctx context.Context, service string, wait time.Duration) []dnsService {
	kind := service + ".local"
	in, stop := m.listen()
	defer stop()
	cache := newDNSCache()
	ask := func(q ...dnsQuestion) { m.conn.WriteToUDP(dnsMessage{Questions: q}.pack(), mdnsGroup) }
	ask(dnsQuestion{Name: kind, Type: dnsPTR})
	end := time.NewTimer(wait)
	defer end.Stop()
	again := time.NewTicker(max(wait/3, 300*time.Millisecond))
	defer again.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-end.C:
			list, _ := cache.services(kind)
			return list
		case msg := <-in:
			cache.add(msg.Records)
		case <-again.C:
			if _, missing := cache.services(kind); len(missing) > 0 {
				ask(missing[:min(len(missing), 40)]...)
			} else {
				ask(dnsQuestion{Name: kind, Type: dnsPTR})
			}
		}
	}
}

// mdnsWatch knows the services of one kind at any time, so nobody has to wait
// for a search when a server fails.
type mdnsWatch struct {
	kind string
	mu   sync.Mutex
	now  *dnsCache
	next *dnsCache // filled from time to time, so that what is gone gets forgotten
}

func (m *mdns) watch(ctx context.Context, service string) *mdnsWatch {
	w := &mdnsWatch{kind: service + ".local", now: newDNSCache()}
	in, stop := m.listen()
	ask := func(q ...dnsQuestion) { m.conn.WriteToUDP(dnsMessage{Questions: q}.pack(), mdnsGroup) }
	ask(dnsQuestion{Name: w.kind, Type: dnsPTR})
	go func() {
		defer stop()
		tick := time.NewTicker(300 * time.Millisecond)
		defer tick.Stop()
		for n := 1; ; {
			select {
			case <-ctx.Done():
				return
			case msg := <-in:
				w.mu.Lock()
				w.now.add(msg.Records)
				if w.next != nil {
					w.next.add(msg.Records)
				}
				w.mu.Unlock()
			case <-tick.C:
				var questions []dnsQuestion
				w.mu.Lock()
				switch n % 100 { // every 30 s
				case 3, 6:
					questions = append(questions, dnsQuestion{Name: w.kind, Type: dnsPTR})
				case 90:
					w.next = newDNSCache()
					questions = append(questions, dnsQuestion{Name: w.kind, Type: dnsPTR})
				case 0:
					if w.next != nil {
						w.now, w.next = w.next, nil
					}
				}
				for _, c := range []*dnsCache{w.now, w.next} {
					if c != nil && (n < 10 || n%4 == 0 || c == w.next) { // a service without an answer is not asked all the time
						_, missing := c.services(w.kind)
						questions = append(questions, missing[:min(len(missing), 20)]...)
					}
				}
				w.mu.Unlock()
				if len(questions) > 0 {
					ask(questions...)
				}
				n++
			}
		}
	}()
	return w
}

func (w *mdnsWatch) services() []dnsService {
	w.mu.Lock()
	defer w.mu.Unlock()
	list, _ := w.now.services(w.kind)
	return list
}

// ---- the DNS servers of the machine ----

func dnsServers() (servers, domains []string) {
	b, _ := os.ReadFile("/etc/resolv.conf")
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "nameserver":
			servers = append(servers, net.JoinHostPort(f[1], "53"))
		case "domain", "search":
			domains = nil
			for _, d := range f[1:] {
				if d = strings.Trim(d, "."); d != "" && !strings.EqualFold(d, "local") {
					domains = append(domains, d)
				}
			}
		}
	}
	return servers[:min(len(servers), 3)], domains[:min(len(domains), 3)]
}

// askDNS sends one question to the servers until one answers.
func askDNS(ctx context.Context, servers []string, q dnsQuestion) []dnsRecord {
	for i, s := range servers {
		var d net.Dialer
		c, err := d.DialContext(ctx, "udp", s)
		if err != nil {
			continue
		}
		c.SetDeadline(time.Now().Add(1500 * time.Millisecond))
		id := uint16(time.Now().UnixNano()>>8)&0x7fff + uint16(i) + 1
		c.Write(dnsMessage{ID: id, Questions: []dnsQuestion{q}}.pack())
		b := make([]byte, dnsMax)
		for {
			n, err := c.Read(b)
			if err != nil {
				break
			}
			if m, err := unpackDNS(b[:n]); err == nil && m.ID == id && m.Answer {
				c.Close()
				return m.Records
			}
		}
		c.Close()
	}
	return nil
}

// browseDNS looks for services in the search domains of the machine.
func browseDNS(ctx context.Context, service string) []dnsService {
	servers, domains := dnsServers()
	for _, d := range domains {
		cache := newDNSCache()
		kind := service + "." + d
		cache.add(askDNS(ctx, servers, dnsQuestion{Name: kind, Type: dnsPTR}))
		asked := map[dnsQuestion]bool{}
		for range 3 { // the service, its details, its address
			_, missing := cache.services(kind)
			for _, q := range missing[:min(len(missing), 20)] {
				if !asked[q] {
					asked[q] = true
					cache.add(askDNS(ctx, servers, q))
				}
			}
		}
		if list, _ := cache.services(kind); len(list) > 0 {
			return list
		}
	}
	return nil
}
