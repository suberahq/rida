package providers

import (
	"testing"

	"github.com/suberahq/rida/internal/ai"
)

func TestIsLocal(t *testing.T) {
	for _, c := range []struct {
		cfg  ai.Config
		want bool
	}{
		{ai.Config{Kind: ai.KindOllama}, true},
		{ai.Config{Kind: ai.KindOllama, BaseURL: "http://127.0.0.1:11434/v1"}, true},
		{ai.Config{Kind: ai.KindCompatible, BaseURL: "http://[::1]:8080/v1"}, true},
		{ai.Config{Kind: ai.KindOllama, BaseURL: "http://gpu-box.internal:11434/v1"}, false},
		{ai.Config{Kind: ai.KindCompatible, BaseURL: "https://localhost.example.com/v1"}, false},
		{ai.Config{Kind: ai.KindAnthropic}, false},
		{ai.Config{Kind: ai.KindOpenAI}, false},
	} {
		if got := IsLocal(c.cfg); got != c.want {
			t.Errorf("%+v: local = %v", c.cfg, got)
		}
	}
}
