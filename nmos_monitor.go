package main

// How a sender or receiver is doing, as NMOS controllers want to see it
// (BCP-008-01 and -02): getting worse shows at once, getting better only when
// it lasts, and an activation starts with a time in which nothing counts.
// Nothing here looks at a clock: the caller tells the time.

import (
	"slices"
	"strings"
	"time"
)

// NMOSHealth is what is known about a stream at one moment.
type NMOSHealth struct {
	Link    verdict // the network ports
	Flow    verdict // transmission or connection
	Sync    verdict // the clock
	Essence verdict // the content of a sender, the stream of a receiver
	Source  *string // of the clock
	Total   streamTotals
}

// domain is one status with its message and the count of its changes for the worse.
type domain struct {
	level   int
	message *string
	worse   uint64
	told    string                   // the last reason, also after the message was taken away
	since   [healthBad + 1]time.Time // since when it has been this good or better without a break
	why     [healthBad + 1]string    // the last reason seen on each level
}

// see takes a new verdict. While hold is on nothing gets worse.
func (d *domain) see(v verdict, now time.Time, delay time.Duration, hold bool) {
	if v.level == healthOff {
		*d = domain{message: d.message, worse: d.worse}
		return
	}
	d.why[v.level] = v.why
	for l := healthGood; l <= healthBad; l++ {
		if v.level > l {
			d.since[l] = time.Time{}
		} else if d.since[l].IsZero() {
			d.since[l] = now
		}
	}
	switch {
	case d.level == healthOff:
		d.set(v.level, v.why)
	case v.level > d.level:
		if !hold {
			d.worse++
			d.set(v.level, v.why)
		}
	case v.level == d.level:
		if v.why != "" && v.why != d.told {
			d.set(v.level, v.why)
		}
	default:
		for l := v.level; l < d.level; l++ {
			if now.Sub(d.since[l]) < delay {
				continue
			}
			if l == healthGood {
				d.level = l
				d.message = previously(d.message)
				d.told = ""
			} else {
				d.set(l, d.why[l])
			}
		}
	}
}

func (d *domain) set(level int, why string) {
	d.level, d.told = level, why
	if why != "" {
		d.message = &why
	}
}

func previously(m *string) *string {
	if m == nil || strings.HasPrefix(*m, "Previously: ") {
		return m
	}
	return ptr("Previously: " + *m)
}

// monitor is the state of one sender or receiver.
type monitor struct {
	active                    bool
	until                     time.Time // the end of the quiet time after an activation
	link, flow, sync, essence domain
	overall                   int
	message                   *string
	source                    *string // of the clock
	delay                     int     // seconds
	auto                      bool    // an activation takes counters and messages back
	total, base               streamTotals
	counts                    bool // the totals are known, and with them where to count from
}

func newMonitor() *monitor { return &monitor{delay: 3, auto: true} }

func (m *monitor) domains() []*domain { return []*domain{&m.link, &m.flow, &m.sync, &m.essence} }

// activate: a controller or a person switched the stream on, or connected it anew.
func (m *monitor) activate(now time.Time) {
	if m.auto {
		m.reset()
	}
	m.active, m.until = true, now.Add(time.Duration(m.delay)*time.Second)
	for _, d := range []*domain{&m.flow, &m.essence} {
		*d = domain{level: healthGood, message: previously(d.message), worse: d.worse}
	}
	m.message = previously(m.message)
	m.sum()
}

func (m *monitor) deactivate() {
	m.active = false
	m.flow.see(verdict{}, time.Time{}, 0, false)
	m.essence.see(verdict{}, time.Time{}, 0, false)
	m.sum()
}

// see takes what is known now.
func (m *monitor) see(h NMOSHealth, now time.Time) {
	delay := time.Duration(m.delay) * time.Second
	hold := m.active && now.Before(m.until)
	if m.total = h.Total; !m.counts {
		m.counts, m.base = true, h.Total // they run on while there is no monitor
	}
	holdSync := hold
	if m.source != nil && h.Source != nil && *m.source != *h.Source && h.Sync.level == healthGood && m.sync.level != healthOff {
		h.Sync = verdict{healthPartly, "Source change from: " + *m.source}
		holdSync = false // it has to be seen, and the next look finds the new source already
	}
	m.source = h.Source
	m.link.see(h.Link, now, delay, hold)
	m.sync.see(h.Sync, now, delay, holdSync)
	if m.active {
		m.flow.see(h.Flow, now, delay, hold)
		m.essence.see(h.Essence, now, delay, hold)
	}
	m.sum()
}

// sum works out the overall status from what the four show.
func (m *monitor) sum() {
	before := m.overall
	m.overall = healthOff
	if !m.active {
		return
	}
	m.overall = healthGood
	for _, d := range m.domains() {
		m.overall = max(m.overall, d.level)
	}
	if m.overall == healthGood {
		if before > healthGood {
			m.message = previously(m.message)
		}
		return
	}
	var why []string
	for _, d := range m.domains() {
		if d.level == m.overall && d.message != nil && !slices.Contains(why, *d.message) {
			why = append(why, *d.message)
		}
	}
	if m.message = nil; why != nil {
		m.message = ptr(strings.Join(why, ", "))
	}
}

// reset takes counters and messages back.
func (m *monitor) reset() {
	for _, d := range m.domains() {
		d.worse, d.message = 0, nil
	}
	m.message, m.base = nil, m.total
}

// counted is what was counted since the last reset.
func (m *monitor) counted() streamTotals {
	t := m.total
	t.Lost -= m.base.Lost
	t.Late -= m.base.Late
	for k := range t.Path {
		t.Path[k] -= m.base.Path[k]
	}
	return t
}
