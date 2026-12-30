package main

// How the TR-10 streams are doing. The helper reports every second for each
// stream; this keeps what it means until somebody asks (nmos_monitor.go).

import (
	"bytes"
	"cmp"
	"encoding/json"
	"strings"
	"sync"
	"time"
)

// What a stream or its network can be like, as in the NMOS monitoring classes.
const (
	healthOff    = iota // inactive or not used
	healthGood          // as it should be
	healthPartly        // it works, but something is wrong
	healthBad
)

type verdict struct {
	level int
	why   string // empty when all is well
}

const (
	healthFresh   = 2500 * time.Millisecond // a report counts for so long
	healthRestart = 5 * time.Second         // a program this server starts anew needs so long until it reports
	healthFirst   = 8 * time.Second         // until the first picture: key pictures are up to 5 seconds apart
)

// tr10Health keeps the state of every stream by its place, such as "<channel>/in/video".
type tr10Health struct {
	mu sync.Mutex
	of map[string]*streamHealth
}

type streamHealth struct {
	paths         [2]bool // that are used
	last          tr10Event
	reports       int // of the program that runs now
	began, seen   time.Time
	valid         time.Time // the verdicts count until then
	flow, essence verdict
	trouble       string // why there is no program
	failed        bool   // it ended by itself and nothing was sent since
	total         streamTotals
}

// streamTotals count since the server started.
type streamTotals struct {
	Lost, Late uint64    // packets; of a sent stream pictures that were late
	Path       [2]uint64 // packets lost on a path or not sent there
	Paths      [2]bool
}

func (h *tr10Health) get(place string) *streamHealth {
	if h.of == nil {
		h.of = map[string]*streamHealth{}
	}
	s := h.of[place]
	if s == nil {
		s = &streamHealth{}
		h.of[place] = s
	}
	return s
}

func inputPlace(id, kind string) string  { return id + "/in/" + kind }
func outputPlace(id, kind string) string { return id + "/out/" + kind }

// inputPlaces are the streams the program of a channel's input reports about,
// outputPlaces those of its sender.
func inputPlaces(id string) []string {
	return []string{inputPlace(id, "video"), inputPlace(id, "audio")}
}
func outputPlaces(id string) []string {
	return []string{outputPlace(id, "video"), outputPlace(id, "audio"), outputPlace(id, "data"), inputPlace(id, "data")}
}

// begin says that a program starts to carry a stream over these paths. Its counters start at 0.
func (h *tr10Health) begin(place string, paths [2]bool, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.get(place)
	s.paths, s.last, s.reports, s.began, s.seen, s.trouble = paths, tr10Event{}, 0, now, time.Time{}, ""
}

// turn says that a sent stream was switched or moved while its program runs
// on. It may need a moment again; the counters go on.
func (h *tr10Health) turn(place string, paths [2]bool, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.get(place)
	s.paths, s.began, s.valid, s.failed, s.trouble = paths, now, time.Time{}, false, ""
}

// ended says that there is no program any more, and why. Without a reason this
// server ended it, usually to start it with other settings: a short moment
// that is no fault.
func (h *tr10Health) ended(places []string, why string, now time.Time) {
	if i := strings.Index(why, "tr10-bridge: "); i >= 0 {
		why = why[i+len("tr10-bridge: "):]
	}
	why, _, _ = strings.Cut(why, " | ") // the rest is for the log
	why = keyPathPattern.ReplaceAllString(why, "in/***")
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, place := range places {
		s := h.get(place)
		s.trouble, s.began, s.failed = why, time.Time{}, s.failed || why != ""
		if why != "" {
			s.valid = time.Time{}
		} else if now.Before(s.valid) {
			s.valid = now.Add(healthRestart)
		}
	}
}

// look gives the present verdicts about a stream and what was counted.
func (h *tr10Health) look(place string, now time.Time) (flow, essence verdict, total streamTotals) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.of[place]
	if s == nil {
		s = &streamHealth{}
	}
	s.total.Paths = s.paths
	if now.Before(s.valid) {
		return s.flow, s.essence, s.total
	}
	why := "nothing is running for this stream"
	if !s.began.IsZero() {
		if strings.Contains(place, "/out/") && s.starts(now) {
			v := verdict{level: healthGood}
			return v, v, s.total
		}
		if why = "the program does not report"; s.reports == 0 {
			if why = "the program is starting"; !strings.HasSuffix(place, "/video") {
				why = "waiting for the picture" // a coded one is looked at first, without the others
			}
		}
	}
	v := verdict{healthBad, cmp.Or(s.trouble, why)}
	return v, v, s.total
}

// starts tells whether an encoder may still need its time: that is no fault of a sender.
func (s *streamHealth) starts(now time.Time) bool { return !s.failed && now.Sub(s.began) < healthFirst }

var healthPaths = [2]string{"first", "second"}

// report takes what the helper says about a stream.
func (h *tr10Health) report(place string, e tr10Event, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.get(place)
	last := s.last
	s.last, s.valid = e, now.Add(healthFresh)
	s.reports++
	grown := func(now, before int64) int64 { return max(now-before, 0) }
	two := s.paths[0] && s.paths[1]
	if e.Packets < last.Packets { // switched off, a sender counts them from 0 again
		last.Packets = 0
	}
	came := grown(e.Packets, last.Packets)
	s.total.Late += uint64(grown(e.Late, last.Late))
	if strings.Contains(place, "/out/") {
		s.flow = verdict{level: healthGood}
		if e.Packets > 0 {
			s.failed = false
		}
		bad, which, first := 0, "", 0
		if !s.paths[0] {
			first = 1 // the helper counts only the paths it uses
		}
		for k := first; k < 2; k++ {
			errors := grown(e.PathErrors[k-first], last.PathErrors[k-first])
			s.total.Path[k] += uint64(errors)
			s.total.Lost += uint64(errors)
			if s.paths[k] && (errors > 0 || !e.Works[k-first]) {
				bad, which = bad+1, healthPaths[k]
			}
		}
		switch {
		case came == 0 && (e.Packets > 0 || !s.starts(now)):
			s.flow = verdict{healthBad, "nothing is sent"}
		case bad == 1 && two:
			s.flow = verdict{healthPartly, "the " + which + " network does not take all packets"}
		case bad > 0:
			s.flow = verdict{healthBad, "the network does not take all packets"}
		case e.Late > last.Late && s.reports > 1:
			s.flow = verdict{healthPartly, "some pictures are sent late"}
		}
		s.essence = verdict{level: healthGood} // whether the channel has a signal is known elsewhere
		return
	}

	lost := grown(e.Lost, last.Lost)
	s.total.Lost += uint64(lost)
	s.flow = verdict{level: healthGood}
	if two {
		for k := range s.paths {
			missing := grown(e.PathLost[k], last.PathLost[k])
			s.total.Path[k] += uint64(missing)
			if e.PathPackets[k] == last.PathPackets[k] {
				s.flow = verdict{healthPartly, "nothing arrives over the " + healthPaths[k] + " network"}
			} else if missing > 0 && s.flow.level == healthGood {
				s.flow = verdict{healthPartly, "the " + healthPaths[k] + " network loses packets, the other one has them"}
			}
		}
	}
	if e.Repaired > last.Repaired && s.flow.level == healthGood {
		s.flow = verdict{healthPartly, "the network loses packets, the error correction repairs them"}
	}
	if lost > 0 && s.reports > 1 { // a program can begin in the middle of something
		s.flow = verdict{healthBad, "packets are lost"}
	}
	if came == 0 {
		s.flow = verdict{healthBad, "no packets arrive"}
	}

	s.essence = verdict{level: healthGood}
	if came == 0 {
		s.essence = verdict{healthBad, "there is no stream to decode"}
	} else if strings.HasSuffix(place, "/video") {
		if e.Good > last.Good {
			s.seen = now
		}
		since, patience := s.seen, healthFresh
		if since.IsZero() {
			since, patience = s.began, healthFirst
		}
		if now.Sub(since) > patience {
			s.essence = verdict{healthBad, "the pictures cannot be decoded"}
		} else if e.Broken > last.Broken && s.reports > 1 {
			s.essence = verdict{healthPartly, "some pictures are damaged"}
		}
	}
}

// helperOutput takes what a helper prints while it only looks at a stream:
// reports go to on, the rest is kept.
type helperOutput struct {
	other []byte // not embedded as a buffer: io.Copy would go around Write
	line  []byte
	on    func(tr10Event)
}

func (w *helperOutput) Write(b []byte) (int, error) {
	w.line = append(w.line, b...)
	for {
		i := bytes.IndexByte(w.line, '\n')
		if i < 0 {
			return len(b), nil
		}
		line := w.line[:i+1]
		var e tr10Event
		if !bytes.HasPrefix(line, []byte(`{"event"`)) {
			w.other = append(w.other, line...)
		} else if json.Unmarshal(line, &e) == nil {
			w.on(e)
		}
		w.line = w.line[i+1:]
	}
}

// rest is everything but the reports.
func (w *helperOutput) rest() []byte { return append(w.other, w.line...) }

// paths are the ones a received stream comes over.
func (s StreamInfo) paths() [2]bool { return [2]bool{s.Group != "", s.Path2.Group != ""} }

// watchInput prepares for the reports about streams a channel receives.
func (m *Manager) watchInput(cfg Config, c Channel, kinds []string) {
	for _, kind := range kinds {
		t := c.TR10In.of(kind)
		if s, err := t.use(cfg, kind); err == nil && !t.Off {
			m.tr10.health.begin(inputPlace(c.ID, kind), s.paths(), time.Now())
		}
	}
}

func (m *Manager) watchOutput(cfg Config, c Channel) {
	for _, kind := range c.TR10.kinds() {
		m.tr10.health.begin(outputPlace(c.ID, kind), tr10Uses(cfg, kind, c.TR10), time.Now())
	}
}
