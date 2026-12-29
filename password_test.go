package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestChangePassword(t *testing.T) {
	st, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := hashPassword("old-password", "salt")
	st.update(func(c *Config) error { c.PasswordSalt, c.PasswordHash, c.Role = "salt", hash, "master"; return nil })
	s := &Server{store: st, sessions: map[string]time.Time{"other": time.Now().Add(time.Hour)}}

	change := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("PUT", "/api/password", strings.NewReader(body))
		s.changePassword(w, r)
		return w
	}
	if w := change(`{"current":"wrong-password","new":"new-password"}`); w.Code != http.StatusForbidden {
		t.Errorf("wrong current password: got %d, want 403", w.Code)
	}
	if w := change(`{"current":"old-password","new":"short"}`); w.Code != http.StatusBadRequest {
		t.Errorf("short new password: got %d, want 400", w.Code)
	}
	if !st.get().checkPassword("old-password") || len(s.sessions) != 1 {
		t.Fatal("a refused change must keep the password and the sessions")
	}

	w := change(`{"current":"old-password","new":"new-password"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("change: got %d %s", w.Code, w.Body)
	}
	cfg := st.get()
	if cfg.checkPassword("old-password") || !cfg.checkPassword("new-password") || cfg.PasswordSalt == "salt" {
		t.Error("the new password with a new salt must replace the old one")
	}
	if _, ok := s.sessions["other"]; ok || len(s.sessions) != 1 {
		t.Errorf("other sessions must end and the caller get a new one: %v", s.sessions)
	}
	if c := w.Result().Cookies(); len(c) != 1 || c[0].Name != cookieHTTP {
		t.Errorf("the caller must get a new session cookie: %v", c)
	}
}
