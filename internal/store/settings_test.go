package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSettings(t *testing.T) {
	dir := t.TempDir()
	f, err := NewSettingsFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	s, err := f.Load()
	if err != nil || s != DefaultSettings() {
		t.Fatalf("no file: %+v, %v", s, err)
	}

	s.Theme, s.Density, s.FontSize, s.Accent, s.BrowseRows, s.NullText = ThemeDark, DensityComfortable, 15, AccentTeal, 5000, "∅"
	if _, err := f.Save(s); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.Load(); got != s {
		t.Errorf("saved %+v, loaded %+v", s, got)
	}

	for _, bad := range []Settings{
		{FontSize: 40}, {BrowseRows: 7}, {Accent: "pink"}, {Density: "huge"}, {OnLaunch: "nowhere"}, {Theme: "sepia"},
		{NullText: "far too long for a cell"},
	} {
		if _, err := f.Save(bad); err == nil {
			t.Errorf("saved %+v", bad)
		}
	}
	if _, err := f.Save(Settings{BrowseRows: 7}); !errors.Is(err, ErrBadSetting) {
		t.Errorf("error %v", err)
	}

	// A file with one value no longer offered keeps the rest.
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"fontSize": 99, "accent": "violet", "density": "comfortable", "theme": "dusk"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := f.Load()
	if err != nil || got.FontSize != 13 || got.Accent != AccentViolet || got.Density != DensityComfortable || got.NullText != "NULL" || got.Theme != ThemeSystem {
		t.Errorf("partly bad file: %+v, %v", got, err)
	}
}
