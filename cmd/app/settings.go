package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/suberahq/rida/internal/store"
)

// version is Rida's version. Keep it in step with build/config.yml; a test
// checks.
const version = "0.1.0"

// EventCloseBlocked asks the window to confirm closing with changes not
// committed. It carries how many there are.
const EventCloseBlocked = "app:closeBlocked"

// SettingsService serves the app's settings, and holds closing the window
// while edits wait to be committed.
type SettingsService struct {
	file *store.SettingsFile
	// configDir is where Rida keeps its files, for About.
	configDir, queriesShown string
	// onBlocked tells the window that closing waits for its answer.
	onBlocked func(pending int)
	// quit closes the app.
	quit func()
	// onTheme hears that the theme changed.
	onTheme func(store.Theme)

	mu      sync.Mutex
	current store.Settings
	pending atomic.Int64
	force   atomic.Bool
}

// About describes this copy of Rida.
type About struct {
	Version string `json:"version"`
	// ConfigDir is where settings, connections and history are kept, with
	// the home directory as ~.
	ConfigDir string `json:"configDir"`
	// QueriesDir is where saved queries are kept.
	QueriesDir string `json:"queriesDir"`
}

// Choices lists what the numeric settings offer.
type Choices struct {
	FontSizes   []int `json:"fontSizes"`
	BrowseRows  []int `json:"browseRows"`
	MaxNullText int   `json:"maxNullText"`
}

func newSettingsService(file *store.SettingsFile, configDir, queriesShown string) *SettingsService {
	s := &SettingsService{file: file, configDir: configDir, queriesShown: queriesShown}
	s.current, _ = file.Load()
	if s.current == (store.Settings{}) {
		s.current = store.DefaultSettings()
	}
	return s
}

// Get returns the settings.
func (s *SettingsService) Get() (store.Settings, error) {
	cur, err := s.file.Load()
	if err != nil {
		return store.Settings{}, err
	}
	s.mu.Lock()
	s.current = cur
	s.mu.Unlock()
	return cur, nil
}

// Set saves the settings and returns them as saved.
func (s *SettingsService) Set(next store.Settings) (store.Settings, error) {
	saved, err := s.file.Save(next)
	if err != nil {
		return store.Settings{}, err
	}
	s.mu.Lock()
	themeChanged := saved.Theme != s.current.Theme
	s.current = saved
	s.mu.Unlock()
	if themeChanged && s.onTheme != nil {
		s.onTheme(saved.Theme)
	}
	return saved, nil
}

// theme is the theme in use.
func (s *SettingsService) theme() store.Theme {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current.Theme
}

// Defaults returns the settings a new install starts with.
func (s *SettingsService) Defaults() store.Settings { return store.DefaultSettings() }

// Choices lists the values the numeric settings offer.
func (s *SettingsService) Choices() Choices {
	return Choices{FontSizes: store.FontSizes, BrowseRows: store.BrowseRows, MaxNullText: store.MaxNullText}
}

// About describes this copy of Rida.
func (s *SettingsService) About() About {
	return About{Version: version, ConfigDir: tildePath(s.configDir), QueriesDir: s.queriesShown}
}

// SetPending tells the app how many changes wait to be committed, across
// all tabs.
func (s *SettingsService) SetPending(n int) { s.pending.Store(int64(max(n, 0))) }

// CloseNow closes the app, changes not committed or not.
func (s *SettingsService) CloseNow() {
	s.force.Store(true)
	if s.quit != nil {
		s.quit()
	}
}

// holdClose reports whether closing should wait for the window to confirm,
// and if so asks it to.
func (s *SettingsService) holdClose() bool {
	n := s.pending.Load()
	s.mu.Lock()
	ask := !s.current.CloseWithoutAsking
	s.mu.Unlock()
	if s.force.Load() || n == 0 || !ask {
		return false
	}
	if s.onBlocked != nil {
		s.onBlocked(int(n))
	}
	return true
}

func tildePath(p string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	if rel, ok := strings.CutPrefix(p, home+string(filepath.Separator)); ok {
		return filepath.Join("~", rel)
	}
	return p
}
