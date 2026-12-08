// Package providers builds the ai.Client for a provider's kind. A new
// provider or SDK is added here and nowhere else.
package providers

import (
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/suberahq/rida/internal/ai"
	"github.com/suberahq/rida/internal/ai/anthropic"
	"github.com/suberahq/rida/internal/ai/openai"
)

// httpClient bounds a whole request; a long answer can take minutes.
var httpClient = &http.Client{Timeout: 5 * time.Minute}

// New returns a client for cfg.
func New(cfg ai.Config) (ai.Client, error) {
	switch cfg.Kind {
	case ai.KindAnthropic:
		return anthropic.New(cfg)
	case ai.KindOpenAI, ai.KindOllama, ai.KindCompatible:
		return openai.New(cfg, httpClient)
	default:
		return nil, ai.ErrUnknownKind
	}
}

// IsLocal reports whether requests to cfg stay on this computer: Ollama at
// its default address, or any endpoint on a loopback address.
func IsLocal(cfg ai.Config) bool {
	raw := cfg.BaseURL
	if raw == "" {
		if cfg.Kind != ai.KindOllama {
			return false
		}
		raw = openai.OllamaURL
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
