package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNotesFile(t *testing.T) {
	root := t.TempDir()
	s := NewNotes(root, "~/rida/notes")
	if n, err := s.Load("shop"); err != nil || !n.Empty() {
		t.Fatalf("missing file: %+v %v", n, err)
	}
	err := s.Save("shop", Notes{
		Terms: []Term{
			{Name: " Unpaid order ", Kind: TermFilter, SQL: "orders.status = 'pending'", Aliases: []string{"open order", " ", "Open order"}},
			{Name: "Paid revenue", Kind: "", Meaning: "Money received.", SQL: "sum(orders.total) FILTER (WHERE orders.status = 'paid')", Aliases: []string{"revenue"}, TimeColumn: "orders.created_at"},
			{Name: "  "},
		},
		Tables: map[string]TableNotes{
			"public.orders": {Columns: map[string]ColumnNote{
				"total":    {Note: "Tax included."},
				"currency": {Note: "ISO code.", Draft: true},
				"empty":    {Note: "  "},
			}},
			"public.none": {Columns: map[string]ColumnNote{"x": {Note: ""}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(root, "shop", "notes.yaml"))
	text := string(b)
	for _, want := range []string{
		"# Semantic notes for shop.",
		"total: Tax included.",
		"currency:\n        note: ISO code.\n        draft: true",
		"aliases: [revenue]",
		"time_column: orders.created_at",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("file lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "public.none") || strings.Contains(text, "empty") {
		t.Errorf("empty notes kept:\n%s", text)
	}
	if s.Shown("shop") != "~/rida/notes/shop/notes.yaml" {
		t.Errorf("shown %s", s.Shown("shop"))
	}

	n, err := s.Load("shop")
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Terms) != 2 || n.Terms[0].Name != "Paid revenue" || n.Terms[0].Kind != TermMetric || n.Terms[1].Name != "Unpaid order" {
		t.Fatalf("terms %+v", n.Terms)
	}
	if a := n.Terms[1].Aliases; len(a) != 1 || a[0] != "open order" {
		t.Errorf("aliases %q", a)
	}
	if c := n.Tables["public.orders"].Columns; c["total"] != (ColumnNote{Note: "Tax included."}) || !c["currency"].Draft {
		t.Errorf("columns %+v", c)
	}
	if r := n.Reviewed(); len(r.Tables["public.orders"].Columns) != 1 {
		t.Errorf("reviewed %+v", r)
	}

	// A word can name one term only.
	if _, err := s.Update("shop", func(n *Notes) error {
		n.Terms = append(n.Terms, Term{Name: "Revenue", SQL: "sum(1)"})
		return nil
	}); err == nil || !strings.Contains(err.Error(), "used by both") {
		t.Errorf("clash: %v", err)
	}
	if _, err := s.Update("shop", func(n *Notes) error {
		n.Terms = append(n.Terms, Term{Name: "paid REVENUE"})
		return nil
	}); err == nil || !strings.Contains(err.Error(), "two terms") {
		t.Errorf("same name: %v", err)
	}

	// Renaming the connection moves the file.
	if err := s.RenameConnection("shop", "shop/prod"); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.Load("shop/prod"); len(n.Terms) != 2 {
		t.Errorf("after rename %+v", n)
	}

	os.WriteFile(filepath.Join(root, "broken", "notes.yaml"), nil, 0o644)
	os.MkdirAll(filepath.Join(root, "broken"), 0o755)
	os.WriteFile(filepath.Join(root, "broken", "notes.yaml"), []byte("terms: [x"), 0o644)
	if _, err := s.Load("broken"); err == nil || !strings.Contains(err.Error(), "~/rida/notes/broken/notes.yaml") {
		t.Errorf("broken: %v", err)
	}
}

func TestTermUses(t *testing.T) {
	u := NewTermUses(t.TempDir())
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	u.Add("c1", t0, []string{"Paid revenue"})
	u.Add("c1", t0.Add(24*time.Hour), []string{"paid revenue", "Unpaid order"})
	u.Add("c2", t0, []string{"Paid revenue"})
	if c := u.Counts("c1", t0.Add(48*time.Hour)); c["paid revenue"] != 2 || c["unpaid order"] != 1 {
		t.Errorf("counts %v", c)
	}
	if c := u.Counts("c1", t0.Add(30*24*time.Hour+time.Hour)); c["paid revenue"] != 1 {
		t.Errorf("after 30 days %v", c)
	}
	if err := u.Rename("c1", "Paid revenue", "Revenue"); err != nil {
		t.Fatal(err)
	}
	if c := u.Counts("c1", t0.Add(48*time.Hour)); c["revenue"] != 2 || c["paid revenue"] != 0 {
		t.Errorf("renamed %v", c)
	}
	if c := u.Counts("c2", t0); c["paid revenue"] != 1 {
		t.Errorf("other connection %v", c)
	}
}
