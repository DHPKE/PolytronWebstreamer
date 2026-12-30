package main

// The clock of the network (PTP, IEEE 1588). TR-10-1 section 7.2 wants senders
// to follow it when there is one. ptp4l of linuxptp does that for the clock in
// the network port; it needs root, so it is a service of its own
// (tools/ptp/polytron-ptp.service). This server only writes down which port to
// listen on, asks ptp4l how it is doing, and tells the TR-10 helper to read the
// port's clock. Without a clock on the network the streams follow this machine.

import (
	"cmp"
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	ptpDir    = "/run/polytron-ptp" // of the service, with the socket for questions
	ptpDomain = 127                 // default of SMPTE ST 2059-2; AES67 devices often use 0
)

// ptpState is what the streams follow. Empty: this machine's own clock.
type ptpState struct {
	Device    string // /dev/ptp0
	GM        string // the grandmaster, as EC-46-70-FF-FE-10-FF-B0
	Domain    int
	Traceable bool
}

func (p ptpState) refClock() string {
	return "ptp=IEEE1588-2008:" + p.GM + ":" + strconv.Itoa(p.Domain)
}

type ptpFollower struct {
	mu      sync.Mutex
	state   ptpState
	problem string
	heard   ptpState // the last answer; the state changes only when it lasts
	port    string
	used    bool // there was a clock with the present settings
	missed  int  // answers without a clock, in a row
}

var ptp ptpFollower

func (f *ptpFollower) now() ptpState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}

// sync says for the NMOS monitors whether the clock is there now, and which it
// is. Without one from the start this server's own clock is meant.
func (f *ptpFollower) sync() (verdict, *string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case !f.used:
		return verdict{}, ptr("internal")
	case f.heard.GM == "":
		return verdict{healthBad, "the PTP clock is gone"}, nil
	}
	return verdict{level: healthGood}, ptr(strings.ToLower(strings.ReplaceAll(f.heard.GM, "-", ":")) + " on " + f.port)
}

// view says how it is going, for the settings page.
func (f *ptpFollower) view() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.state.GM != "" {
		return "following the PTP clock " + f.state.GM + ", domain " + strconv.Itoa(f.state.Domain)
	}
	return f.problem
}

// tr10RefClock is the clock of the streams as an SDP names it.
func tr10RefClock(mac string) string {
	if p := ptp.now(); p.GM != "" {
		return p.refClock()
	}
	return "localmac=" + mac
}

func (t TR10Config) ptpDomain() int {
	if n, err := strconv.Atoi(t.PTPDomain); err == nil {
		return n
	}
	return ptpDomain
}

// ptpDevice finds the clock of a network port; only real ones have it.
func ptpDevice(port string) string {
	list, _ := filepath.Glob("/sys/class/net/" + port + "/device/ptp/ptp*")
	if port == "" || len(list) == 0 {
		return ""
	}
	return "/dev/" + filepath.Base(list[0])
}

// run keeps the state up to date. It changes only after two equal answers (the
// first clock counts at once, so that no stream starts without it), and a clock
// that is gone counts for half a minute more: every change starts the streams
// anew, and the port's clock runs on well without its master.
func (f *ptpFollower) run(ctx context.Context, m *Manager, dataDir string) {
	request, asked, followed := filepath.Join(dataDir, "ptp-port"), "?", ""
	var last ptpState
	same := 0
	for {
		cfg := m.store.get()
		name, want, device := "", "", ""
		if cfg.TR10.Enabled && tr10Ready && cfg.Role != "edge" {
			name, _, _ = portOf(tr10IP(cfg))
			if device = ptpDevice(name); device != "" {
				want = name + " " + strconv.Itoa(cfg.TR10.ptpDomain())
			}
		}
		if want != asked {
			if err := writeFile(request, []byte(want+"\n")); err == nil {
				asked = want
			}
		}
		var now ptpState
		problem := ""
		if want != "" {
			now, problem = askPTP(ctx, device, cfg.TR10.ptpDomain())
		} else if cfg.TR10.Enabled {
			problem = "the network port has no PTP clock, the streams follow this server's own clock"
		}
		if now == last {
			same++
		} else {
			last, same = now, 1
		}
		// Redundant streams go on over the second port when the first is gone,
		// and must not start anew for that. The port's clock runs on by itself.
		patience, ended := 6, want == ""
		if tr10Second(cfg) != "" && cfg.TR10.Enabled {
			patience = 24
			ended = want == "" && name != "" // another port, one without a clock
			if !portLinked(tr10IP(cfg)) && now.GM == "" {
				same = 0
			}
		}
		changed, wait := f.hear(now, problem, same, patience, ended, want != "" && want != followed)
		if want != "" {
			followed = want
		}
		f.mu.Lock()
		if f.port = cmp.Or(name, f.port); name != "" && device == "" || !cfg.TR10.Enabled {
			f.used = false // a port without a clock
		}
		f.mu.Unlock()
		if changed {
			if now.GM != "" {
				log.Printf("PTP: following the clock %s in domain %d", now.GM, now.Domain)
			} else {
				log.Printf("PTP: no clock on the network any more, the streams follow this server's own clock")
			}
			m.apply()
			m.tr10Tell()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// hear takes the present answer, the same one for so many times (0: it does not
// count for the streams, because the cable is pulled), and tells whether the
// streams change and when to ask again. fresh: another port or domain, where
// there may never have been a clock.
func (f *ptpFollower) hear(now ptpState, problem string, same, patience int, ended, fresh bool) (changed bool, wait time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if fresh {
		f.used = false
	}
	first := !f.used
	if f.problem, wait = problem, 5*time.Second; now.GM != "" {
		f.used = true
	}
	if f.missed++; now.GM != "" {
		f.missed = 0
	}
	if f.missed == 1 && f.heard.GM != "" && !ended && !fresh {
		wait = time.Second // one answer may come late or stand out: ask again before it is a fault
	} else {
		f.heard = now
	}
	if changed = now != f.state && (now.GM != "" && (same >= 2 || first) || same >= patience || ended); changed {
		f.state = now
	}
	return changed, wait
}

// askPTP asks the running ptp4l.
func askPTP(ctx context.Context, device string, domain int) (ptpState, string) {
	const missing = "the service polytron-ptp is not running, so the streams follow this server's own clock; see the README"
	if _, err := os.Stat(ptpDir + "/ptp4lro"); err != nil {
		return ptpState{}, missing
	}
	if f, err := os.Open(device); err != nil {
		return ptpState{}, "this server may not read the clock of the network port; see the README"
	} else {
		f.Close()
	}
	// The answers come to a socket in a directory of this server.
	own := os.Getenv("RUNTIME_DIRECTORY")
	if own == "" {
		own = os.TempDir()
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "pmc", "-u", "-b", "0", "-d", strconv.Itoa(domain), "-i", filepath.Join(own, "ptp-ask"), "-s", ptpDir+"/ptp4lro",
		"GET PORT_DATA_SET", "GET TIME_STATUS_NP", "GET TIME_PROPERTIES_DATA_SET").Output()
	if err != nil {
		return ptpState{}, missing
	}
	s, found := parsePMC(string(out))
	if s.GM == "" && found {
		return s, "a PTP clock was found, waiting until the clock of the network port follows it closely"
	} else if s.GM == "" {
		return s, "no PTP clock in domain " + strconv.Itoa(domain) + " (your clock may use another one, often 0), the streams follow this server's own clock"
	}
	s.Device, s.Domain = device, domain
	return s, ""
}

// parsePMC reads pmc's answers. Only a port in the state SLAVE whose offset is
// below 0.1 ms counts as following. found: there is a clock in any case.
func parsePMC(text string) (s ptpState, found bool) {
	v := map[string]string{}
	for _, l := range strings.Split(text, "\n") {
		if f := strings.Fields(l); len(f) == 2 {
			v[f[0]] = f[1]
		}
	}
	found = v["portState"] == "SLAVE" || v["portState"] == "UNCALIBRATED"
	offset, err := strconv.ParseInt(v["master_offset"], 10, 64)
	id := strings.ToUpper(strings.ReplaceAll(v["gmIdentity"], ".", ""))
	if v["portState"] != "SLAVE" || v["gmPresent"] != "true" || err != nil || offset > 100_000 || offset < -100_000 || len(id) != 16 {
		return s, found
	}
	var b []string
	for i := 0; i < 16; i += 2 {
		b = append(b, id[i:i+2])
	}
	s.GM, s.Traceable = strings.Join(b, "-"), v["timeTraceable"] == "1"
	if !ptpPattern.MatchString(s.GM + ":0") {
		return ptpState{}, found
	}
	return s, true
}
