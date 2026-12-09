package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func TestCommits(t *testing.T) {
	c, err := NewCommits(t.TempDir(), 2)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	v := "x"
	for i, id := range []string{"a1", "b2", "c3"} {
		err := c.Add(Commit{ID: id, At: at.Add(time.Duration(i) * time.Minute), Object: driver.Object{Name: "t"},
			Changes: []driver.RowChange{{Kind: driver.RowUpdate, Key: map[string]string{"id": "1"}, Values: map[string]*string{"n": &v}}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	// The oldest is dropped past the limit.
	if _, err := c.Get("", "a1"); !errors.Is(err, ErrNoCommit) {
		t.Errorf("a1: %v", err)
	}
	if m, err := c.Get("", "c3"); err != nil || *m.Changes[0].Values["n"] != "x" {
		t.Errorf("c3: %+v %v", m, err)
	}
	var order []string
	_ = c.Each("", func(m Commit) bool { order = append(order, m.ID); return true })
	if len(order) != 2 || order[0] != "c3" {
		t.Errorf("newest first: %v", order)
	}
	if _, err := c.Get("", "../x"); !errors.Is(err, ErrNoCommit) {
		t.Errorf("bad id: %v", err)
	}
	if err := c.Add(Commit{ID: "big", Changes: make([]driver.RowChange, MaxCommitChanges+1)}); !errors.Is(err, ErrCommitTooLarge) {
		t.Errorf("too large: %v", err)
	}
	if err := c.Clear(""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get("", "c3"); !errors.Is(err, ErrNoCommit) {
		t.Errorf("after clear: %v", err)
	}
}

// Each connection keeps its own commits; flat files move to their folder.
func TestCommitsByConnection(t *testing.T) {
	dir := t.TempDir()
	c, _ := NewCommits(dir, 10)
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	if err := c.Add(Commit{ID: "a1", ConnectionID: "c1", At: at}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get("c2", "a1"); !errors.Is(err, ErrNoCommit) {
		t.Errorf("found on another connection: %v", err)
	}
	if _, err := c.Get("c1", "a1"); err != nil {
		t.Error(err)
	}
	// A commit kept before each connection had its own folder.
	os.WriteFile(filepath.Join(dir, "commits", "20261209T090000.000000000-b2.json"), []byte(`{"id":"b2","connectionId":"c2"}`), 0o600)
	c2, err := NewCommits(dir, 10)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c2.Get("c2", "b2"); err != nil {
		t.Errorf("moved commit: %v", err)
	}
	if err := c2.Clear("c1"); err != nil {
		t.Fatal(err)
	}
	if _, err := c2.Get("c2", "b2"); err != nil {
		t.Errorf("clear took another connection's: %v", err)
	}
}
