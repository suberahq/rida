package main

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/suberahq/rida/internal/store"
)

func TestVersionMatchesBuildConfig(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "build", "config.yml"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s+version:\s*"([^"]+)"`).FindSubmatch(b)
	if m == nil || string(m[1]) != version {
		t.Errorf("build/config.yml has version %q, the app says %q", m, version)
	}
}

func TestSettingsService(t *testing.T) {
	dir := t.TempDir()
	f, err := store.NewSettingsFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := newSettingsService(f, dir, "~/Rida")
	var blocked []int
	quit := 0
	s.onBlocked = func(n int) { blocked = append(blocked, n) }
	s.quit = func() { quit++ }

	// Nothing pending: closing goes ahead.
	if s.holdClose() {
		t.Error("held with nothing pending")
	}
	s.SetPending(3)
	if !s.holdClose() || len(blocked) != 1 || blocked[0] != 3 {
		t.Errorf("pending: blocked %v", blocked)
	}
	// Turned off in settings: closing goes ahead.
	cur, _ := s.Get()
	cur.CloseWithoutAsking = true
	if _, err := s.Set(cur); err != nil {
		t.Fatal(err)
	}
	if s.holdClose() {
		t.Error("held although the setting says not to ask")
	}
	cur.CloseWithoutAsking = false
	if _, err := s.Set(cur); err != nil {
		t.Fatal(err)
	}
	// CloseNow closes past pending changes.
	s.CloseNow()
	if quit != 1 || s.holdClose() {
		t.Errorf("CloseNow: quit %d", quit)
	}
	if _, err := s.Set(store.Settings{FontSize: 40}); err == nil {
		t.Error("saved a font size not offered")
	}
}
