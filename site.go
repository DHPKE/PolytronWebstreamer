package main

// The public website: the channels with a player, in one of several layouts
// and designs, with a logo and a corner bug. It is shown at the main address
// once it is published; the administration is then at /admin/. Only a master
// has a website; its player sends viewers to the edges.

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

type Site struct {
	Published bool          `json:"published"` // shown at the main address
	Title     string        `json:"title"`
	Intro     string        `json:"intro"`
	Footer    string        `json:"footer"`
	Layout    string        `json:"layout"` // theater, wall, guide
	Theme     string        `json:"theme"`  // dark, light, black
	Accent    string        `json:"accent"` // #rrggbb
	Logo      string        `json:"logo"`   // uploaded picture, such as logo-0123456789ab; empty: none
	Bug       Bug           `json:"bug"`
	Channels  []SiteChannel `json:"channels"` // order and texts; channels not listed are shown at the end
}

// Bug is the corner bug: a small logo over the picture of the website's player.
type Bug struct {
	On      bool   `json:"on"`
	Image   string `json:"image"`   // uploaded picture; empty: the logo
	Corner  string `json:"corner"`  // top-left, top-right, bottom-left, bottom-right
	Size    int    `json:"size"`    // width in percent of the picture
	Opacity int    `json:"opacity"` // percent
}

type SiteChannel struct {
	ID          string `json:"id"`
	Show        bool   `json:"show"`
	Description string `json:"description"`
}

var (
	accentPattern = regexp.MustCompile(`^#[0-9a-f]{6}$`)
	imagePattern  = regexp.MustCompile(`^(logo|bug)-[0-9a-f]{12}$`)
	layouts       = []string{"theater", "wall", "guide"}
	themes        = []string{"dark", "light", "black"}
	corners       = []string{"top-left", "top-right", "bottom-left", "bottom-right"}
)

const maxImage = 600 << 10

// withDefaults fills what was never set, and lists every channel in order:
// first those the site lists, then new ones, which are shown.
func (st Site) withDefaults(channels []Channel) Site {
	if st.Title == "" && st.Layout == "" {
		st.Title = "Live"
	}
	if !slices.Contains(layouts, st.Layout) {
		st.Layout = "theater"
	}
	if !slices.Contains(themes, st.Theme) {
		st.Theme = "dark"
	}
	if !accentPattern.MatchString(st.Accent) {
		st.Accent = "#3478a8"
	}
	if !slices.Contains(corners, st.Bug.Corner) {
		st.Bug.Corner = "top-right"
	}
	if st.Bug.Size == 0 {
		st.Bug.Size = 12
	}
	if st.Bug.Opacity == 0 {
		st.Bug.Opacity = 85
	}
	var list []SiteChannel
	listed := map[string]bool{}
	for _, sc := range st.Channels {
		if !listed[sc.ID] && slices.ContainsFunc(channels, func(c Channel) bool { return c.ID == sc.ID }) {
			list = append(list, sc)
			listed[sc.ID] = true
		}
	}
	for _, c := range channels {
		if !listed[c.ID] {
			list = append(list, SiteChannel{ID: c.ID, Show: true})
		}
	}
	st.Channels = list
	if st.Channels == nil {
		st.Channels = []SiteChannel{}
	}
	return st
}

func checkText(name, s string, limit int, lines bool) (string, error) {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	if utf8.RuneCountInString(s) > limit {
		return "", fmt.Errorf("the %s is too long, use at most %d characters", name, limit)
	}
	if strings.ContainsFunc(s, func(r rune) bool { return (r < 32 && !(lines && r == '\n')) || r == 127 }) {
		return "", fmt.Errorf("the %s contains characters that are not allowed", name)
	}
	return s, nil
}

// checkSite validates a website from the editor.
func (s *Server) checkSite(st Site, channels []Channel) (Site, error) {
	var err error
	if st.Title, err = checkText("title", st.Title, 100, false); err != nil {
		return st, err
	}
	if st.Intro, err = checkText("introduction", st.Intro, 600, true); err != nil {
		return st, err
	}
	if st.Footer, err = checkText("footer", st.Footer, 600, true); err != nil {
		return st, err
	}
	switch {
	case !slices.Contains(layouts, st.Layout):
		return st, errors.New("unknown layout")
	case !slices.Contains(themes, st.Theme):
		return st, errors.New("unknown design")
	case !accentPattern.MatchString(st.Accent):
		return st, errors.New("choose the colour as #rrggbb")
	case !slices.Contains(corners, st.Bug.Corner):
		return st, errors.New("unknown corner for the corner bug")
	case st.Bug.Size < 4 || st.Bug.Size > 30:
		return st, errors.New("the corner bug can be 4 to 30 % of the picture wide")
	case st.Bug.Opacity < 20 || st.Bug.Opacity > 100:
		return st, errors.New("the corner bug can be 20 to 100 % visible")
	}
	for _, img := range []struct{ name, kind string }{{st.Logo, "logo"}, {st.Bug.Image, "bug"}} {
		if img.name == "" {
			continue
		}
		if !imagePattern.MatchString(img.name) || !strings.HasPrefix(img.name, img.kind+"-") {
			return st, errors.New("unknown picture")
		}
		if _, err := os.Stat(s.siteFile(img.name)); err != nil {
			return st, errors.New("the picture is missing, upload it again")
		}
	}
	if st.Bug.On && st.Bug.Image == "" && st.Logo == "" {
		return st, errors.New("the corner bug needs a picture: upload one, or a logo")
	}
	seen := map[string]bool{}
	var list []SiteChannel
	for _, sc := range st.Channels {
		if seen[sc.ID] || !slices.ContainsFunc(channels, func(c Channel) bool { return c.ID == sc.ID }) {
			continue
		}
		seen[sc.ID] = true
		if sc.Description, err = checkText("description", sc.Description, 300, false); err != nil {
			return st, err
		}
		list = append(list, sc)
	}
	st.Channels = list
	return st, nil
}

func (s *Server) siteDir() string { return filepath.Join(filepath.Dir(s.store.path), "site") }

func (s *Server) siteFile(name string) string { return filepath.Join(s.siteDir(), name) }

func imageURL(name string) string {
	if name == "" {
		return ""
	}
	return "/site/img/" + name
}

// siteVisible tells whether the website may be shown to this visitor.
func (s *Server) siteVisible(cfg Config, r *http.Request) bool {
	return cfg.Role == "master" && (cfg.Site.Published || s.signedIn(r))
}

// siteHome shows the website at the main address, or leads to the administration.
func (s *Server) siteHome(web fs.FS) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if cfg := s.store.get(); cfg.Role == "master" && cfg.Site.Published {
			http.ServeFileFS(w, r, web, "site.html")
			return
		}
		http.Redirect(w, r, "/admin/", http.StatusFound)
	}
}

// siteInfo is what the website shows. Signed in (for the editor's preview) it
// includes hidden channels, so the preview can show changes before saving.
func (s *Server) siteInfo(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.get()
	if !s.siteVisible(cfg, r) {
		fail(w, http.StatusNotFound, errors.New("this website is not published"))
		return
	}
	st := cfg.Site.withDefaults(cfg.Channels)
	status := s.manager.status()
	all := s.signedIn(r)
	type channel struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Description string `json:"description"`
		Show        bool   `json:"show"`     // chosen for the website
		Playable    bool   `json:"playable"` // on, with HLS or WebRTC
		Live        bool   `json:"live"`
		Login       bool   `json:"login"` // this visitor must sign in first
	}
	key := s.viewerKey(cfg, r)
	list := []channel{}
	for _, sc := range st.Channels {
		i := slices.IndexFunc(cfg.Channels, func(c Channel) bool { return c.ID == sc.ID })
		c := cfg.Channels[i]
		playable := c.Enabled && (c.Outputs.HLS || c.Outputs.WebRTC)
		if !all && (!sc.Show || !playable) {
			continue
		}
		list = append(list, channel{ID: c.ID, Name: c.Name, Description: sc.Description, Show: sc.Show, Playable: playable,
			Live: playable && status[c.ID].State == "live", Login: c.Login && key == ""})
	}
	reply(w, map[string]any{
		"title": st.Title, "intro": st.Intro, "footer": st.Footer, "layout": st.Layout, "theme": st.Theme,
		"accent": st.Accent, "logo": imageURL(st.Logo), "bug": bugView(st), "channels": list, "signedIn": key != "" && !all,
	})
}

// bugView is the corner bug for a player, or nil when it is off.
func bugView(st Site) map[string]any {
	img := st.Bug.Image
	if img == "" {
		img = st.Logo
	}
	if !st.Bug.On || img == "" {
		return nil
	}
	return map[string]any{"url": imageURL(img), "corner": st.Bug.Corner, "size": st.Bug.Size, "opacity": st.Bug.Opacity}
}

// sitePreview is a channel's still picture for the website.
func (s *Server) sitePreview(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.get()
	id := r.PathValue("id")
	st := cfg.Site.withDefaults(cfg.Channels)
	i := slices.IndexFunc(st.Channels, func(sc SiteChannel) bool { return sc.ID == id })
	if !s.siteVisible(cfg, r) || i < 0 || !(st.Channels[i].Show || s.signedIn(r)) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if cfg.needsLogin(id) && s.viewerKey(cfg, r) == "" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	b, err := os.ReadFile(s.manager.previewFile(id))
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "max-age=10")
	w.Write(b)
}

// siteImage serves an uploaded logo or corner bug. Each upload has its own name, so it can be cached.
func (s *Server) siteImage(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !imagePattern.MatchString(name) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	b, err := os.ReadFile(s.siteFile(name))
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", http.DetectContentType(b))
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Write(b)
}

// uploadSiteImage stores a picture for the logo or the corner bug. It is used once the website is saved.
func (s *Server) uploadSiteImage(w http.ResponseWriter, r *http.Request) {
	var q struct{ Kind, Data string }
	if !read(w, r, &q) {
		return
	}
	if q.Kind != "logo" && q.Kind != "bug" {
		fail(w, http.StatusBadRequest, errors.New("unknown picture"))
		return
	}
	b, err := base64.StdEncoding.DecodeString(q.Data)
	if err != nil || len(b) == 0 {
		fail(w, http.StatusBadRequest, errors.New("the picture could not be read"))
		return
	}
	if len(b) > maxImage {
		fail(w, http.StatusBadRequest, fmt.Errorf("the picture is too large, use at most %d KB", maxImage>>10))
		return
	}
	// SVG could carry scripts; pixel formats cannot.
	switch http.DetectContentType(b) {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
	default:
		fail(w, http.StatusBadRequest, errors.New("use a PNG, JPEG, WebP or GIF picture (PNG keeps a transparent background)"))
		return
	}
	name := q.Kind + "-" + randomHex(6)
	if err = os.MkdirAll(s.siteDir(), 0o750); err == nil {
		err = writeFile(s.siteFile(name), b)
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	reply(w, map[string]string{"name": name, "url": imageURL(name)})
}

// saveSite stores the website from the editor and removes pictures it no longer uses.
func (s *Server) saveSite(w http.ResponseWriter, r *http.Request) {
	var q Site
	if !read(w, r, &q) {
		return
	}
	var keep Site
	err := s.store.update(func(c *Config) error {
		st, err := s.checkSite(q, c.Channels)
		if err != nil {
			return err
		}
		c.Site, keep = st, st
		return nil
	})
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	s.removeImages(keep, func(os.DirEntry) bool { return true })
	reply(w, true)
}

// removeImages removes uploaded pictures the website does not use.
func (s *Server) removeImages(site Site, which func(os.DirEntry) bool) {
	entries, _ := os.ReadDir(s.siteDir())
	for _, e := range entries {
		if n := e.Name(); imagePattern.MatchString(n) && n != site.Logo && n != site.Bug.Image && which(e) {
			os.Remove(s.siteFile(n))
		}
	}
}
