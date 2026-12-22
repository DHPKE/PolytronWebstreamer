package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSiteDefaults(t *testing.T) {
	chs := []Channel{{ID: "a"}, {ID: "b"}, {ID: "c"}}
	st := Site{Channels: []SiteChannel{{ID: "c", Show: false}, {ID: "gone", Show: true}, {ID: "a", Show: true}}}.withDefaults(chs)
	got := ""
	for _, sc := range st.Channels {
		got += sc.ID
		if sc.ID == "b" && !sc.Show {
			t.Error("a new channel is hidden")
		}
	}
	if got != "cab" || st.Layout != "theater" || st.Theme != "dark" || st.Title != "Live" || st.Bug.Corner != "top-right" {
		t.Errorf("order %q, %+v", got, st)
	}
}

func TestCheckSite(t *testing.T) {
	dir := t.TempDir()
	s := &Server{store: &Store{path: filepath.Join(dir, "config.json")}}
	os.MkdirAll(s.siteDir(), 0o750)
	os.WriteFile(s.siteFile("logo-0123456789ab"), []byte("x"), 0o600)
	chs := []Channel{{ID: "a"}, {ID: "b"}}
	good := Site{Title: " TV ", Footer: "Line one\r\nLine two", Layout: "guide", Theme: "light", Accent: "#e8833a",
		Logo: "logo-0123456789ab", Bug: Bug{On: true, Corner: "bottom-left", Size: 10, Opacity: 80},
		Channels: []SiteChannel{{ID: "b", Show: true, Description: "x"}, {ID: "b"}, {ID: "nope"}}}
	st, err := s.checkSite(good, chs)
	if err != nil {
		t.Fatal(err)
	}
	if st.Title != "TV" || st.Footer != "Line one\nLine two" || len(st.Channels) != 1 {
		t.Errorf("%q %q %v", st.Title, st.Footer, st.Channels)
	}
	bad := map[string]func(*Site){
		"layout":       func(x *Site) { x.Layout = "magazine" },
		"colour":       func(x *Site) { x.Accent = "red" },
		"title line":   func(x *Site) { x.Title = "a\nb" },
		"size":         func(x *Site) { x.Bug.Size = 50 },
		"opacity":      func(x *Site) { x.Bug.Opacity = 5 },
		"missing file": func(x *Site) { x.Logo = "logo-ffffffffffff" },
		"path":         func(x *Site) { x.Logo = "../config.json" },
		"bug kind":     func(x *Site) { x.Bug.Image = "logo-0123456789ab" },
		"no picture":   func(x *Site) { x.Logo = "" },
	}
	for name, change := range bad {
		x := good
		x.Channels = nil
		change(&x)
		if _, err := s.checkSite(x, chs); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
