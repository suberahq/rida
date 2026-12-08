package store

import (
	"errors"
	"testing"
)

func TestAIFile(t *testing.T) {
	f, err := NewAIFile(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s, err := f.Load()
	if err != nil || len(s.Providers) != 0 || !s.Context.Keys || s.Context.RowsToCloud {
		t.Fatalf("defaults %+v, %v", s, err)
	}
	s.Providers = []AIProvider{{ID: "p1", Name: "Ollama", Kind: AIOllama, Model: "qwen"}}
	s.AskProvider = "p1"
	s.Masked = []string{"customers.email", "customers.name"}
	s.MaskModes = map[string]MaskMode{"customers.name": MaskStars}
	if err := f.Save(s); err != nil {
		t.Fatal(err)
	}
	got, _ := f.Load()
	if p, ok := got.Provider("p1"); !ok || p.Model != "qwen" || got.Masked[0] != "customers.email" {
		t.Errorf("loaded %+v", got)
	}
	if got.MaskMode("customers.email") != MaskFake || got.MaskMode("customers.name") != MaskStars {
		t.Errorf("modes %+v", got.MaskModes)
	}

	for _, bad := range []AISettings{
		{Providers: []AIProvider{{ID: "a", Name: "x", Kind: "palm"}}},
		{Providers: []AIProvider{{ID: "a", Name: "x", Kind: AICompatible, Model: "m"}}},
		{Providers: []AIProvider{{ID: "a", Name: "x", Kind: AIOllama, Model: "m", BaseURL: "ftp://box"}}},
		{Providers: []AIProvider{{ID: "a", Name: "x", Kind: AIOllama, Model: "m"}, {ID: "a", Name: "y", Kind: AIOllama, Model: "m"}}},
		{Providers: []AIProvider{{ID: "a", Name: "x", Kind: AIOllama}}},
		{AskProvider: "gone"},
		{Masked: []string{"a.b"}, MaskModes: map[string]MaskMode{"a.b": "rot13"}},
		{MaskModes: map[string]MaskMode{"a.b": MaskStars}},
	} {
		if err := f.Save(bad); !errors.Is(err, ErrBadProvider) {
			t.Errorf("saved %+v: %v", bad, err)
		}
	}
}
