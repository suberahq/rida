package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDatabaseSizes(t *testing.T) {
	dir := t.TempDir()
	d := NewDatabaseSizes(dir)
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

	if base, err := d.Add("c1", t0, 100); err != nil || base != nil {
		t.Fatalf("first check: %v %v", base, err)
	}
	// Under an hour later there is nothing to compare with yet.
	if base, _ := d.Add("c1", t0.Add(30*time.Minute), 110); base != nil {
		t.Fatalf("too soon: %+v", base)
	}
	base, err := d.Add("c1", t0.Add(3*time.Hour), 130)
	if err != nil || base == nil || base.Bytes != 100 {
		t.Fatalf("a few hours later: %+v %v", base, err)
	}
	// Checks within a few hours replace the last point instead of adding one.
	pts, _ := d.load("c1")
	if len(pts) != 2 || pts[1].Bytes != 130 {
		t.Fatalf("points %+v", pts)
	}
	// After a week the first point is too old; the oldest within the week is used.
	d.Add("c1", t0.Add(3*24*time.Hour), 200)
	base, _ = d.Add("c1", t0.Add(8*24*time.Hour), 300)
	if base == nil || base.Bytes != 200 {
		t.Fatalf("a week later: %+v", base)
	}

	// Each connection has a file of its own.
	if base, _ := d.Add("c2", t0.Add(8*24*time.Hour), 5); base != nil {
		t.Fatalf("other connection: %+v", base)
	}
	if _, err := os.Stat(filepath.Join(dir, "health", "c2.json")); err != nil {
		t.Fatal(err)
	}

	// A damaged file loses the trend and starts again.
	os.WriteFile(d.path("c1"), []byte("{"), 0o600)
	if base, err := d.Add("c1", t0.Add(9*24*time.Hour), 1); err != nil || base != nil {
		t.Fatalf("damaged: %+v %v", base, err)
	}
}
