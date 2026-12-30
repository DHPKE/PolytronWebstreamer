package main

// Which TR-10 streams of a channel go out, where to and with which key. One
// program sends them all, so that picture and sound share one time line. It
// reads this from a small file (places.c): when a controller switches or moves
// one stream, the others go on without a break.

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

type tr10Places struct {
	mu     sync.Mutex
	cfg    Config
	c      Channel // the settings now; the program may have started with older ones
	format tr10Format
	kinds  []string          // the streams the program carries; nil: it is not that far yet
	lines  map[string]string // of the file, by kind
	again  map[string]int    // how often a stream was activated again without a change
}

func (p *tr10Places) set(cfg Config, c Channel) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cfg, p.c = cfg, c
}

func (p *tr10Places) get() (Config, Channel) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cfg, p.c
}

// carry notes what a program that is about to start has; nothing when it has ended.
func (p *tr10Places) carry(kinds []string, format tr10Format) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.kinds, p.format, p.lines = kinds, format, nil
}

// fixed are the settings a sender is started with. What is missing changes while it runs.
func (o TR10Output) fixed() TR10Output {
	for _, kind := range tr10Kinds {
		s := o.of(kind)
		*s.off, *s.pathOff = false, [2]bool{}
		*s.groups[0], *s.groups[1] = "", ""
	}
	return o
}

// tr10Goes tells where a stream goes now; empty: not over this network.
func tr10Goes(cfg Config, kind string, o TR10Output) (to [2]string, on bool) {
	s, uses := o.of(kind), tr10Uses(cfg, kind, o)
	for i := range to {
		if uses[i] {
			to[i] = *s.groups[i]
		}
	}
	return to, s.on() && to != [2]string{}
}

// tr10Uses tells which networks a stream takes when it is on.
func tr10Uses(cfg Config, kind string, o TR10Output) [2]bool {
	if tr10Second(cfg) == "" {
		return [2]bool{true, false}
	}
	off := *o.of(kind).pathOff
	return [2]bool{!off[0], !off[1]}
}

// tr10Fits tells why a picture cannot be sent.
func tr10Fits(cfg Config, o TR10Output, f tr10Format) error {
	if o.Video == "jxs" && !tr10JXS {
		return errors.New("the tr10-bridge helper was built without JPEG XS, see the README")
	}
	if need, speed := tr10PortKbit(o, f)/1000, tr10Fastest(cfg, o.VideoPathOff); speed > 0 && need > speed*95/100 {
		return fmt.Errorf("this picture needs about %d Mbit/s, the network port has %d", need, speed)
	}
	if most := tr10MaxKbit(o.Video); isCoded(o.Video) && tr10CodedKbit(o, f) > most {
		return fmt.Errorf("this format allows at most %d Mbit/s", most/1000)
	}
	return nil
}

func placesFile(id string) string { return sounds.path(id, "send") }

// tr10Place tells the sender of a channel what has changed. After an error it has to start anew.
func (m *Manager) tr10Place(r *running) error {
	p := &r.places
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.kinds == nil {
		return nil // it does this itself when it starts
	}
	o := p.c.TR10
	keys, err := m.tr10.sendKeys(p.cfg, p.c)
	if err != nil {
		return err
	}
	lines, text := map[string]string{}, ""
	for _, kind := range tr10Kinds {
		to, on := tr10Goes(p.cfg, kind, o)
		if !slices.Contains(p.kinds, kind) {
			if on && kind == "video" { // the others are only left out when the channel does not have them
				return errors.New("the picture is switched on, which was left out")
			}
			continue
		}
		state := map[bool]string{true: "on", false: "off"}[on]
		lines[kind] = fmt.Sprintln(kind, p.again[kind], state, cmp.Or(to[0], "-"), cmp.Or(to[1], "-"), cmp.Or(keys[kind], "-"))
		text += lines[kind]
		// Not while it goes on as it is: a port that has become slower must not take the sound away.
		if on && kind == "video" && lines[kind] != p.lines[kind] {
			if err := tr10Fits(p.cfg, o, p.format); err != nil {
				return err
			}
		}
	}
	for kind, line := range lines {
		if was := p.lines[kind]; was != "" && was != line { // before the program knows it, so that its next report counts
			m.tr10.health.turn(outputPlace(p.c.ID, kind), tr10Uses(p.cfg, kind, o), time.Now())
			r.sent.forget(kind)
		}
	}
	if p.lines != nil && text == joined(p.lines) {
		return nil
	}
	path := placesFile(p.c.ID)
	if err := os.WriteFile(path+".new", []byte(text), 0o600); err != nil {
		return err
	}
	if err := os.Rename(path+".new", path); err != nil {
		return err
	}
	p.lines = lines
	return nil
}

func joined(lines map[string]string) string {
	text := strings.Builder{}
	for _, kind := range tr10Kinds {
		text.WriteString(lines[kind])
	}
	return text.String()
}

// tr10Again carries out an activation that changes nothing (IS-05, Behaviour).
// A sender opens this stream again and disturbs no other; a receiver starts
// anew, and so leaves the group and joins it again. One that has just started
// has the settings already: controllers activate picture and sound one after
// the other.
func (m *Manager) tr10Again(id, kind string, input bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.channels[id]
	if r == nil {
		return
	}
	if !input {
		r.places.mu.Lock()
		if r.places.again == nil {
			r.places.again = map[string]int{}
		}
		r.places.again[kind]++
		r.places.mu.Unlock()
		if err := m.tr10Place(r); err != nil && r.tr10 != nil {
			r.tr10.restart(err.Error())
		}
		return
	}
	p := r.ingest
	if !slices.Contains(tr10Main, kind) {
		p = r.tr10 // which receives it
	}
	if p != nil && p.age() > 3*time.Second {
		p.restart("a controller activated it again")
	}
}
