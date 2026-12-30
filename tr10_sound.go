package main

// Which channel of the sound goes to the left and to the right: of a received
// TR-10 stream, and of what is sent (AMWA IS-08). The helpers read it from
// small files and follow a change without a break, so it is in no restart key.

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// SoundMap holds what goes to the left and to the right: 0 the usual channel,
// -1 silence, otherwise the number of the channel, counted from 1.
type SoundMap struct {
	In  [2]int `json:"in,omitzero"`  // from the received stream
	Out [2]int `json:"out,omitzero"` // from the channel's sound to the sent stream
}

func (s SoundMap) check() error {
	for k := range 2 {
		if s.In[k] < -1 || s.In[k] > 64 || s.Out[k] < -1 || s.Out[k] > 2 {
			return errors.New("the sound has no such channel")
		}
	}
	return nil
}

// usual gives the channels nobody has to choose: the first two, and one alone goes to both sides.
func usual(channels int) [2]int { return [2]int{1, min(channels, 2)} }

// route tells which channel each side gets now, 0: silence.
func route(set [2]int, channels int) [2]int {
	to := usual(channels)
	for k, n := range set {
		if n < 0 || n > channels {
			to[k] = 0
		} else if n > 0 {
			to[k] = n
		}
	}
	return to
}

// choose changes one side, to a channel or to silence (0). The other one keeps
// its choice, also when the sound has no such channel at the moment.
func choose(set *[2]int, side, n, channels int) {
	switch {
	case n == 0:
		set[side] = -1
	case n == usual(channels)[side]:
		set[side] = 0
	default:
		set[side] = n
	}
}

// soundChannels is how many channels the received sound has, two as long as nothing is connected.
func (c Channel) soundChannels() int {
	if s, err := c.TR10In.Audio.stream("audio"); err == nil && s.Channels > 0 {
		return s.Channels
	}
	return 2
}

func (c Channel) routeIn() [2]int  { return route(c.SoundMap.In, c.soundChannels()) }
func (c Channel) routeOut() [2]int { return route(c.SoundMap.Out, 2) }

// ---- the files for the helpers ----

// soundFiles are in memory if there is a place for them, like the keys. The
// file with the addresses of the sent streams lies beside them (tr10_places.go).
type soundFiles struct {
	dir string

	mu   sync.Mutex
	last map[string][2]int
}

// sounds is set up before anything runs.
var sounds soundFiles

func (f *soundFiles) path(id, way string) string { return filepath.Join(f.dir, id+"."+way) }

// setup makes the folder. The files of the last run are of no use any more.
func (f *soundFiles) setup(dataDir string) error {
	f.dir = filepath.Join(cmp.Or(os.Getenv("RUNTIME_DIRECTORY"), dataDir), "sound")
	f.last = map[string][2]int{}
	if err := os.RemoveAll(f.dir); err != nil {
		return err
	}
	return os.MkdirAll(f.dir, 0o700)
}

// write brings the files to what the settings say now. It reads the settings
// itself, so that of two writers at once the later one has the newer ones.
func (f *soundFiles) write(store *Store) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dir == "" {
		return nil
	}
	want := map[string][2]int{}
	for _, c := range store.get().Channels {
		if c.URL == tr10Scheme {
			want[f.path(c.ID, "in")] = c.routeIn()
		}
		if c.TR10.Audio {
			want[f.path(c.ID, "out")] = c.routeOut()
		}
	}
	var failed error
	for path, to := range want {
		if old, ok := f.last[path]; ok && old == to {
			continue
		}
		err := os.WriteFile(path+".new", fmt.Appendf(nil, "%d %d\n", to[0], to[1]), 0o600)
		if err == nil {
			err = os.Rename(path+".new", path)
		}
		if err != nil {
			failed = errors.New("the sound could not be switched: " + err.Error())
			continue
		}
		f.last[path] = to
	}
	for path := range f.last {
		if _, ok := want[path]; !ok {
			os.Remove(path)
			delete(f.last, path)
		}
	}
	return failed
}

// ---- for NMOS ----

// SetSound switches the sound of receivers and senders, all or nothing.
func (b tr10Backend) SetSound(to map[string]map[int]int) error {
	err := b.m.store.update(func(cfg *Config) error {
		found := 0
		for i := range cfg.Channels {
			c := &cfg.Channels[i]
			if sides, ok := to[b.receiver(*c, "audio")]; ok {
				for side, n := range sides {
					choose(&c.SoundMap.In, side, n, c.soundChannels())
				}
				found++
			}
			if sides, ok := to[b.sender(*c, "audio")]; ok {
				for side, n := range sides {
					choose(&c.SoundMap.Out, side, n, 2)
				}
				found++
			}
		}
		if found != len(to) {
			return errors.New("this stream does not exist any more")
		}
		return nil
	})
	if err == nil {
		err = sounds.write(b.m.store)
	}
	return err
}
