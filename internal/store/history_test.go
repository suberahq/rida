package store

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestHistoryAddAndReload(t *testing.T) {
	dir := t.TempDir()
	h, err := NewHistory(dir, 100)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 8, 13, 41, 7, 0, time.UTC)
	for i := 0; i < 3; i++ {
		if err := h.Add(HistoryEntry{ID: strconv.Itoa(i), At: at, SQL: "SELECT " + strconv.Itoa(i), State: "done"}); err != nil {
			t.Fatal(err)
		}
	}
	// A new History reads the file back, in order.
	h2, _ := NewHistory(dir, 100)
	all, err := h2.All()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 || all[0].SQL != "SELECT 0" || all[2].SQL != "SELECT 2" || !all[1].At.Equal(at) {
		t.Fatalf("reloaded %+v", all)
	}
	info, _ := os.Stat(filepath.Join(dir, "history.jsonl"))
	if info.Mode().Perm() != 0o600 {
		t.Errorf("history file mode %v, want 0600", info.Mode().Perm())
	}
}

func TestHistoryKeepsNewest(t *testing.T) {
	dir := t.TempDir()
	h, _ := NewHistory(dir, 10)
	for i := 0; i < 25; i++ {
		if err := h.Add(HistoryEntry{ID: strconv.Itoa(i)}); err != nil {
			t.Fatal(err)
		}
	}
	all, _ := h.All()
	if len(all) > 12 || all[len(all)-1].ID != "24" {
		t.Fatalf("kept %d entries, last %s", len(all), all[len(all)-1].ID)
	}
	h2, _ := NewHistory(dir, 10)
	all, _ = h2.All()
	if len(all) != 10 || all[0].ID != "15" || all[9].ID != "24" {
		t.Fatalf("reloaded %d entries from %s to %s, want the newest 10", len(all), all[0].ID, all[len(all)-1].ID)
	}
}

func TestHistorySkipsTornLine(t *testing.T) {
	dir := t.TempDir()
	h, _ := NewHistory(dir, 10)
	_ = h.Add(HistoryEntry{ID: "a"})
	// A crash mid-write leaves half a line.
	f, _ := os.OpenFile(filepath.Join(dir, "history.jsonl"), os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(`{"id":"b","sql":"SEL`)
	f.Close()
	h2, _ := NewHistory(dir, 10)
	if err := h2.Add(HistoryEntry{ID: "c"}); err != nil {
		t.Fatal(err)
	}
	all, err := h2.All()
	if err != nil || len(all) != 2 || all[0].ID != "a" || all[1].ID != "c" {
		t.Fatalf("after a torn line: %+v, %v", all, err)
	}
}

func TestHistoryCapsSQL(t *testing.T) {
	h, _ := NewHistory(t.TempDir(), 10)
	long := strings.Repeat("é", MaxHistorySQL) // two bytes each
	_ = h.Add(HistoryEntry{SQL: long})
	all, _ := h.All()
	got := all[0].SQL
	if len(got) > MaxHistorySQL+len("…") || !strings.HasSuffix(got, "…") || !strings.HasPrefix(got, "éé") {
		t.Fatalf("capped SQL: %d bytes, ends %q", len(got), got[len(got)-6:])
	}
	if strings.ContainsRune(got, '�') {
		t.Error("cut inside a character")
	}
}

func TestHistoryClear(t *testing.T) {
	dir := t.TempDir()
	h, _ := NewHistory(dir, 10)
	_ = h.Add(HistoryEntry{ID: "a"})
	if err := h.Clear(); err != nil {
		t.Fatal(err)
	}
	if all, _ := h.All(); len(all) != 0 {
		t.Errorf("after Clear: %+v", all)
	}
	h2, _ := NewHistory(dir, 10)
	if all, _ := h2.All(); len(all) != 0 {
		t.Errorf("after Clear, reloaded: %+v", all)
	}
	if err := h.Clear(); err != nil {
		t.Errorf("Clear twice: %v", err)
	}
}
