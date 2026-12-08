package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/ai"
	"github.com/suberahq/rida/internal/ai/providers"
	"github.com/suberahq/rida/internal/store"
)

// AIProviderView is a provider as settings show it: never its key, only
// whether one is kept.
type AIProviderView struct {
	store.AIProvider
	HasKey bool `json:"hasKey"`
	// Local is true when requests stay on this computer.
	Local bool `json:"local"`
}

// AISettingsView is the AI settings with what each provider has.
type AISettingsView struct {
	store.AISettings
	Providers []AIProviderView `json:"providers"`
}

// AIService keeps the model providers and what they may see. Keys live in
// the keychain and never leave Go.
type AIService struct {
	file      *store.AIFile
	secrets   store.Secrets
	newClient func(ai.Config) (ai.Client, error)
}

func newAIService(file *store.AIFile, secrets store.Secrets) *AIService {
	return &AIService{file: file, secrets: secrets, newClient: providers.New}
}

func isLocalProvider(p store.AIProvider) bool {
	return providers.IsLocal(ai.Config{Kind: ai.Kind(p.Kind), BaseURL: p.BaseURL})
}

// needsKey says whether a kind of provider cannot work without a key.
func needsKey(k store.AIKind) bool { return k == store.AIAnthropic || k == store.AIOpenAI }

// Get returns the settings.
func (s *AIService) Get() (AISettingsView, error) {
	st, err := s.file.Load()
	if err != nil {
		return AISettingsView{}, err
	}
	return s.view(st), nil
}

func (s *AIService) view(st store.AISettings) AISettingsView {
	v := AISettingsView{AISettings: st, Providers: make([]AIProviderView, 0, len(st.Providers))}
	for _, p := range st.Providers {
		_, err := s.secrets.Get(p.SecretKey())
		v.Providers = append(v.Providers, AIProviderView{AIProvider: p, HasKey: err == nil, Local: isLocalProvider(p)})
	}
	return v
}

// Save keeps which provider does what, the context and masked columns.
// Providers are changed with SaveProvider and DeleteProvider.
func (s *AIService) Save(next store.AISettings) (AISettingsView, error) {
	cur, err := s.file.Load()
	if err != nil {
		return AISettingsView{}, err
	}
	next.Providers = cur.Providers
	masked := make([]string, 0, len(next.Masked))
	for _, m := range next.Masked {
		if m = strings.TrimSpace(m); m != "" && !contains(masked, m) {
			masked = append(masked, m)
		}
	}
	next.Masked = masked
	modes := map[string]store.MaskMode{}
	for col, mode := range next.MaskModes {
		if contains(masked, col) && mode != store.MaskFake {
			modes[col] = mode
		}
	}
	next.MaskModes = modes
	if err := s.file.Save(next); err != nil {
		return AISettingsView{}, err
	}
	return s.view(next), nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

// SaveProvider adds a provider, or changes one with p.ID. An empty apiKey
// keeps the key already kept.
func (s *AIService) SaveProvider(p store.AIProvider, apiKey string) (AISettingsView, error) {
	cur, err := s.file.Load()
	if err != nil {
		return AISettingsView{}, err
	}
	p.Name, p.BaseURL, p.Model = strings.TrimSpace(p.Name), strings.TrimSpace(p.BaseURL), strings.TrimSpace(p.Model)
	apiKey = strings.TrimSpace(apiKey)
	i := -1
	for j, x := range cur.Providers {
		if x.ID == p.ID && p.ID != "" {
			i = j
		}
	}
	if i < 0 {
		p.ID = newProviderID()
		cur.Providers = append(cur.Providers, p)
	} else {
		cur.Providers[i] = p
	}
	if needsKey(p.Kind) && apiKey == "" {
		if _, err := s.secrets.Get(p.SecretKey()); err != nil {
			return AISettingsView{}, errors.New("add the provider's API key")
		}
	}
	if err := s.file.Save(cur); err != nil {
		return AISettingsView{}, err
	}
	if apiKey != "" {
		if err := s.secrets.Set(p.SecretKey(), apiKey); err != nil {
			return AISettingsView{}, err
		}
	}
	return s.view(cur), nil
}

// DeleteProvider removes a provider and its key.
func (s *AIService) DeleteProvider(id string) (AISettingsView, error) {
	cur, err := s.file.Load()
	if err != nil {
		return AISettingsView{}, err
	}
	kept := cur.Providers[:0]
	for _, p := range cur.Providers {
		if p.ID != id {
			kept = append(kept, p)
		}
	}
	cur.Providers = kept
	if cur.AskProvider == id {
		cur.AskProvider = ""
	}
	if err := s.file.Save(cur); err != nil {
		return AISettingsView{}, err
	}
	if err := s.secrets.Delete(store.AIProvider{ID: id}.SecretKey()); err != nil && !errors.Is(err, store.ErrSecretNotFound) {
		return AISettingsView{}, err
	}
	return s.view(cur), nil
}

// Test reaches the provider and lists its models. An empty apiKey uses
// the key kept for p.ID.
func (s *AIService) Test(ctx context.Context, p store.AIProvider, apiKey string) ([]string, error) {
	if strings.TrimSpace(apiKey) == "" && p.ID != "" {
		apiKey, _ = s.secrets.Get(p.SecretKey())
	}
	c, err := s.newClient(ai.Config{Kind: ai.Kind(p.Kind), BaseURL: strings.TrimSpace(p.BaseURL), APIKey: strings.TrimSpace(apiKey), Model: p.Model})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	models, err := c.Models(ctx)
	if err != nil {
		return nil, err
	}
	if models == nil {
		models = []string{}
	}
	return models, nil
}

// client builds the client for p, with its key.
func (s *AIService) client(p store.AIProvider) (ai.Client, bool, error) {
	key, err := s.secrets.Get(p.SecretKey())
	if err != nil && !errors.Is(err, store.ErrSecretNotFound) {
		return nil, false, err
	}
	c, err := s.newClient(ai.Config{Kind: ai.Kind(p.Kind), BaseURL: p.BaseURL, APIKey: key, Model: p.Model})
	if err != nil {
		return nil, false, err
	}
	return c, isLocalProvider(p), nil
}

func newProviderID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "p" + hex.EncodeToString(b)
}
