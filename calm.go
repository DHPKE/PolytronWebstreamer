package main

// The log of a server that runs for years must stay readable and small: a
// message that repeats is logged once an hour, with the number of repeats.

import (
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"
)

type calm struct {
	every time.Duration

	mu   sync.Mutex
	seen map[string]*calmed
}

type calmed struct {
	last time.Time
	held int // repeats that were not logged since then
}

const maxCalmed = 500

var calmLog = &calm{every: time.Hour}

var (
	addressPattern = regexp.MustCompile(` @ 0x[0-9a-f]+`)
	numberPattern  = regexp.MustCompile(`[0-9a-f]*[0-9][0-9a-f]*`)
	keyPathPattern = regexp.MustCompile(`\bin/[0-9a-f]{24}\b`)
)

// pass tells whether a message from a source should be logged now, and how.
// Messages that differ only in numbers, such as ports or addresses, count as
// the same.
func (c *calm) pass(source, text string) (string, bool) {
	key := source + "\x00" + numberPattern.ReplaceAllString(text, "#")
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen == nil {
		c.seen = map[string]*calmed{}
	}
	e := c.seen[key]
	if e != nil && now.Sub(e.last) < c.every {
		e.held++
		return "", false
	}
	if e == nil {
		if len(c.seen) >= maxCalmed {
			c.tidyLocked(now)
		}
		e = &calmed{}
		c.seen[key] = e
	}
	if e.held > 0 {
		text += fmt.Sprintf(" (and %d more times in the last %s)", e.held, now.Sub(e.last).Round(time.Minute))
	}
	e.last, e.held = now, 0
	return text, true
}

func (c *calm) tidy(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tidyLocked(now)
}

func (c *calm) tidyLocked(now time.Time) {
	for k, e := range c.seen {
		if now.Sub(e.last) >= c.every {
			delete(c.seen, k)
		}
	}
	if len(c.seen) >= maxCalmed {
		clear(c.seen)
	}
}

func (c *calm) print(source, text string) {
	if text, ok := c.pass(source, text); ok {
		log.Printf("%s: %s", source, text)
	}
}

// Write makes it usable as the error log of the web server, which reports
// every broken connection.
func (c *calm) Write(b []byte) (int, error) {
	c.print("web interface", strings.TrimSpace(string(b)))
	return len(b), nil
}
