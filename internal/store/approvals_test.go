package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestApprovals(t *testing.T) {
	dir := t.TempDir()
	a := NewApprovals(dir)
	day := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	for i, c := range []string{"c1", "c2", "c1"} {
		if err := a.Add(Approval{ID: "r" + string(rune('1'+i)), ConnectionID: c, Status: "approved", Decided: day.Add(time.Duration(i) * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	// Each connection has its own file.
	if _, err := os.Stat(filepath.Join(dir, "approvals", "c2.jsonl")); err != nil {
		t.Fatal(err)
	}
	got, err := a.Since(day.Add(30 * time.Minute))
	if err != nil || len(got) != 2 || got[0].ID != "r3" || got[1].ID != "r2" {
		t.Fatalf("%+v %v", got, err)
	}
	// A file keeps its latest maxApprovals.
	for i := 0; i < maxApprovals+5; i++ {
		if err := a.Add(Approval{ID: "x", ConnectionID: "c3", SQL: strings.Repeat("s", 10), Decided: day}); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(filepath.Join(dir, "approvals", "c3.jsonl"))
	if n := strings.Count(string(b), "\n"); n != maxApprovals {
		t.Fatalf("%d lines", n)
	}
}
