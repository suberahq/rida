package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

// Density is how much fits in tables and lists.
type Density string

const (
	DensityCompact     Density = "compact"
	DensityComfortable Density = "comfortable"
)

// Accent is the color used for selection and primary buttons.
type Accent string

const (
	AccentBlue     Accent = "blue"
	AccentTeal     Accent = "teal"
	AccentViolet   Accent = "violet"
	AccentGraphite Accent = "graphite"
)

// Theme is whether the window is light or dark.
type Theme string

const (
	// ThemeSystem follows the operating system's appearance.
	ThemeSystem Theme = "system"
	ThemeLight  Theme = "light"
	ThemeDark   Theme = "dark"
)

// OnLaunch is what opens when Rida starts.
type OnLaunch string

const (
	LaunchWelcome     OnLaunch = "welcome"
	LaunchConnections OnLaunch = "connections"
	// LaunchLast connects to the connection used last, with its saved
	// password.
	LaunchLast OnLaunch = "last"
)

// The choices offered for the numeric settings.
var (
	FontSizes  = []int{12, 13, 14, 15}
	BrowseRows = []int{500, 1000, 5000}
)

// Settings are the user's preferences for the app. The zero value of each
// field means its default.
type Settings struct {
	Theme   Theme   `json:"theme"`
	Density Density `json:"density"`
	// FontSize is the interface font size in pixels.
	FontSize int      `json:"fontSize"`
	Accent   Accent   `json:"accent"`
	OnLaunch OnLaunch `json:"onLaunch"`
	// BrowseRows is how many rows browsing a table reads at a time.
	BrowseRows int `json:"browseRows"`
	// CloseWithoutAsking closes the window even with changes not committed.
	CloseWithoutAsking bool `json:"closeWithoutAsking"`
	// NullText is how a NULL looks in the grid.
	NullText string `json:"nullText"`
	// Notify is how Rida tells you an agent is waiting for approval.
	Notify Notify `json:"notify"`
}

// Notify is how a request waiting for approval is told.
type Notify string

const (
	// NotifyBannerSound shows a banner and plays a sound.
	NotifyBannerSound Notify = "banner-sound"
	NotifyBanner      Notify = "banner"
	// NotifyBadge only counts requests on Agents in the rail.
	NotifyBadge Notify = "badge"
)

// DefaultSettings is what a new install starts with.
func DefaultSettings() Settings {
	return Settings{
		Theme: ThemeSystem, Density: DensityCompact, FontSize: 13, Accent: AccentBlue, OnLaunch: LaunchWelcome,
		BrowseRows: 1000, NullText: "NULL", Notify: NotifyBannerSound,
	}
}

// ErrBadSetting is returned for a value a setting does not offer.
var ErrBadSetting = errors.New("not a choice for this setting")

// MaxNullText caps how long the text shown for NULL may be.
const MaxNullText = 12

// withDefaults fills fields left at their zero value.
func (s Settings) withDefaults() Settings {
	d := DefaultSettings()
	if s.Theme == "" {
		s.Theme = d.Theme
	}
	if s.Density == "" {
		s.Density = d.Density
	}
	if s.FontSize == 0 {
		s.FontSize = d.FontSize
	}
	if s.Accent == "" {
		s.Accent = d.Accent
	}
	if s.OnLaunch == "" {
		s.OnLaunch = d.OnLaunch
	}
	if s.BrowseRows == 0 {
		s.BrowseRows = d.BrowseRows
	}
	if s.NullText == "" {
		s.NullText = d.NullText
	}
	if s.Notify == "" {
		s.Notify = d.Notify
	}
	return s
}

// field is one setting: whether its value is a choice, and how to reset it.
type field struct {
	err   func(s Settings) error
	reset func(s *Settings, d Settings)
}

var fields = []field{
	{func(s Settings) error {
		if !slices.Contains([]Theme{ThemeSystem, ThemeLight, ThemeDark}, s.Theme) {
			return fmt.Errorf("theme %q: %w", s.Theme, ErrBadSetting)
		}
		return nil
	}, func(s *Settings, d Settings) { s.Theme = d.Theme }},
	{func(s Settings) error {
		if s.Density != DensityCompact && s.Density != DensityComfortable {
			return fmt.Errorf("density %q: %w", s.Density, ErrBadSetting)
		}
		return nil
	}, func(s *Settings, d Settings) { s.Density = d.Density }},
	{func(s Settings) error {
		if !slices.Contains(FontSizes, s.FontSize) {
			return fmt.Errorf("font size %d: %w", s.FontSize, ErrBadSetting)
		}
		return nil
	}, func(s *Settings, d Settings) { s.FontSize = d.FontSize }},
	{func(s Settings) error {
		if !slices.Contains([]Accent{AccentBlue, AccentTeal, AccentViolet, AccentGraphite}, s.Accent) {
			return fmt.Errorf("accent %q: %w", s.Accent, ErrBadSetting)
		}
		return nil
	}, func(s *Settings, d Settings) { s.Accent = d.Accent }},
	{func(s Settings) error {
		if !slices.Contains([]OnLaunch{LaunchWelcome, LaunchConnections, LaunchLast}, s.OnLaunch) {
			return fmt.Errorf("on launch %q: %w", s.OnLaunch, ErrBadSetting)
		}
		return nil
	}, func(s *Settings, d Settings) { s.OnLaunch = d.OnLaunch }},
	{func(s Settings) error {
		if !slices.Contains(BrowseRows, s.BrowseRows) {
			return fmt.Errorf("rows %d: %w", s.BrowseRows, ErrBadSetting)
		}
		return nil
	}, func(s *Settings, d Settings) { s.BrowseRows = d.BrowseRows }},
	{func(s Settings) error {
		if len([]rune(s.NullText)) > MaxNullText {
			return fmt.Errorf("the text for NULL can be up to %d characters", MaxNullText)
		}
		return nil
	}, func(s *Settings, d Settings) { s.NullText = d.NullText }},
	{func(s Settings) error {
		if !slices.Contains([]Notify{NotifyBannerSound, NotifyBanner, NotifyBadge}, s.Notify) {
			return fmt.Errorf("notify %q: %w", s.Notify, ErrBadSetting)
		}
		return nil
	}, func(s *Settings, d Settings) { s.Notify = d.Notify }},
}

// Check reports the first setting that is not one of its choices.
func (s Settings) Check() error {
	s = s.withDefaults()
	for _, f := range fields {
		if err := f.err(s); err != nil {
			return err
		}
	}
	return nil
}

// SettingsFile keeps Settings in settings.json.
type SettingsFile struct {
	mu   sync.Mutex
	path string
}

// NewSettingsFile keeps settings in dir.
func NewSettingsFile(dir string) (*SettingsFile, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &SettingsFile{path: filepath.Join(dir, "settings.json")}, nil
}

// Load reads the settings, with defaults for what the file leaves out. A
// missing file is the defaults; a value no longer offered is reset to its
// default rather than refusing to start.
func (f *SettingsFile) Load() (Settings, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := os.ReadFile(f.path)
	if errors.Is(err, os.ErrNotExist) {
		return DefaultSettings(), nil
	}
	if err != nil {
		return Settings{}, err
	}
	var s Settings
	if err := json.Unmarshal(b, &s); err != nil {
		return Settings{}, fmt.Errorf("%s: %w", f.path, err)
	}
	s = s.withDefaults()
	d := DefaultSettings()
	for _, f := range fields {
		if f.err(s) != nil {
			f.reset(&s, d)
		}
	}
	return s, nil
}

// Save checks s and writes it, atomically. It returns s with defaults
// filled in.
func (f *SettingsFile) Save(s Settings) (Settings, error) {
	if err := s.Check(); err != nil {
		return Settings{}, err
	}
	s = s.withDefaults()
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return Settings{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	tmp := f.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return Settings{}, err
	}
	return s, os.Rename(tmp, f.path)
}
