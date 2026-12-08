package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// AIKind is the kind of a model provider.
type AIKind string

const (
	AIAnthropic  AIKind = "anthropic"
	AIOpenAI     AIKind = "openai"
	AIOllama     AIKind = "ollama"
	AICompatible AIKind = "compatible"
)

// AIProvider is a place Rida may send requests to a model. Its API key,
// if any, lives in the keychain.
type AIProvider struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind AIKind `json:"kind"`
	// BaseURL overrides where the provider is; empty is its usual address.
	BaseURL string `json:"baseUrl"`
	Model   string `json:"model"`
}

// SecretKey is where the provider's API key is kept in the keychain.
func (p AIProvider) SecretKey() string { return "ai:" + p.ID }

// AIContext is what Rida may put into a request besides the question.
type AIContext struct {
	// Keys adds primary and foreign keys, indexes and constraints to the
	// table and column names and types, which always go.
	Keys bool `json:"keys"`
	// RecentQueries adds the SQL text of the connection's last queries.
	RecentQueries bool `json:"recentQueries"`
	// RowsToCloud lets rows read by Ask Rida go to providers off this
	// computer. Local providers always see them.
	RowsToCloud bool `json:"rowsToCloud"`
}

// AISettings are the providers and what they may see.
type AISettings struct {
	Providers []AIProvider `json:"providers"`
	// AskProvider is the provider Ask Rida uses; empty is the first.
	AskProvider string `json:"askProvider"`
	// ProductionAnyProvider lets production connections use any provider;
	// otherwise they use only providers on this computer.
	ProductionAnyProvider bool      `json:"productionAnyProvider"`
	Context               AIContext `json:"context"`
	// Masked are columns whose values are replaced before anything is
	// sent: "table.column", "schema.table.column" or a bare column name.
	Masked []string `json:"masked"`
	// MaskModes says how each masked column is replaced; a column without
	// one gets a stable fake value.
	MaskModes map[string]MaskMode `json:"maskModes"`
}

// MaskMode is how a masked column's values are replaced.
type MaskMode string

const (
	// MaskFake is a fake value that is the same for the same input, so
	// values can still be compared and joined.
	MaskFake MaskMode = "fake"
	// MaskStars is ****.
	MaskStars MaskMode = "stars"
	// MaskType is the column's type only, such as <text>.
	MaskType MaskMode = "type"
)

// MaskMode is how column, one of Masked, is replaced.
func (s AISettings) MaskMode(column string) MaskMode {
	if m, ok := s.MaskModes[column]; ok {
		return m
	}
	return MaskFake
}

// DefaultAISettings is what a new install starts with: no providers, keys
// and recent queries in the context, rows kept from cloud providers.
func DefaultAISettings() AISettings {
	return AISettings{
		Providers: []AIProvider{}, Context: AIContext{Keys: true, RecentQueries: true},
		Masked: []string{}, MaskModes: map[string]MaskMode{},
	}
}

// ErrBadProvider is returned for a provider that cannot be used as given.
var ErrBadProvider = errors.New("provider is not valid")

// Check reports what is wrong with s.
func (s AISettings) Check() error {
	seen := map[string]bool{}
	for _, p := range s.Providers {
		if p.ID == "" || seen[p.ID] {
			return fmt.Errorf("provider id %q: %w", p.ID, ErrBadProvider)
		}
		seen[p.ID] = true
		if strings.TrimSpace(p.Name) == "" {
			return fmt.Errorf("a provider needs a name: %w", ErrBadProvider)
		}
		if !slices.Contains([]AIKind{AIAnthropic, AIOpenAI, AIOllama, AICompatible}, p.Kind) {
			return fmt.Errorf("provider kind %q: %w", p.Kind, ErrBadProvider)
		}
		// Anthropic has a default model; the others serve whatever is named.
		if p.Kind != AIAnthropic && strings.TrimSpace(p.Model) == "" {
			return fmt.Errorf("%s needs a model: %w", p.Name, ErrBadProvider)
		}
		if p.Kind == AICompatible && p.BaseURL == "" {
			return fmt.Errorf("%s needs its URL: %w", p.Name, ErrBadProvider)
		}
		if p.BaseURL != "" {
			u, err := url.Parse(p.BaseURL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return fmt.Errorf("%s: the URL must start with http:// or https://: %w", p.Name, ErrBadProvider)
			}
		}
	}
	if s.AskProvider != "" && !seen[s.AskProvider] {
		return fmt.Errorf("ask provider %q: %w", s.AskProvider, ErrBadProvider)
	}
	for _, m := range s.Masked {
		if strings.TrimSpace(m) == "" || len(m) > 200 {
			return fmt.Errorf("masked column %q: %w", m, ErrBadProvider)
		}
	}
	for col, mode := range s.MaskModes {
		if !slices.Contains(s.Masked, col) || !slices.Contains([]MaskMode{MaskFake, MaskStars, MaskType}, mode) {
			return fmt.Errorf("mask %q for %q: %w", mode, col, ErrBadProvider)
		}
	}
	return nil
}

// Provider returns the provider with id.
func (s AISettings) Provider(id string) (AIProvider, bool) {
	i := slices.IndexFunc(s.Providers, func(p AIProvider) bool { return p.ID == id })
	if i < 0 {
		return AIProvider{}, false
	}
	return s.Providers[i], true
}

// AIFile keeps AI settings in ai.json.
type AIFile struct {
	mu   sync.Mutex
	path string
}

// NewAIFile keeps AI settings in dir.
func NewAIFile(dir string) (*AIFile, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &AIFile{path: filepath.Join(dir, "ai.json")}, nil
}

// Load reads the settings; a missing file is the defaults.
func (f *AIFile) Load() (AISettings, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := os.ReadFile(f.path)
	if errors.Is(err, os.ErrNotExist) {
		return DefaultAISettings(), nil
	}
	if err != nil {
		return AISettings{}, err
	}
	s := DefaultAISettings()
	if err := json.Unmarshal(b, &s); err != nil {
		return AISettings{}, fmt.Errorf("%s: %w", f.path, err)
	}
	if s.Providers == nil {
		s.Providers = []AIProvider{}
	}
	if s.Masked == nil {
		s.Masked = []string{}
	}
	if s.MaskModes == nil {
		s.MaskModes = map[string]MaskMode{}
	}
	return s, nil
}

// Save checks s and writes it atomically.
func (f *AIFile) Save(s AISettings) error {
	if err := s.Check(); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	tmp := f.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, f.path)
}
