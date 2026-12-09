package store

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseAndFormatSaved(t *testing.T) {
	text := `-- name: Unpaid orders older than N days
-- description: Orders still waiting for payment,
-- Description: newest first.
-- tags: orders, support, orders
-- param: status = pending | payment_failed
-- param: :days int = 7
-- param: limit
-- param:

-- a comment that belongs to the SQL
SELECT * FROM orders WHERE status = :status
`
	q := ParseSaved(text)
	if q.Name != "Unpaid orders older than N days" || q.Description != "Orders still waiting for payment, newest first." {
		t.Errorf("name %q, description %q", q.Name, q.Description)
	}
	if !reflect.DeepEqual(q.Tags, []string{"orders", "support"}) {
		t.Errorf("tags %q", q.Tags)
	}
	want := []SavedParam{
		{Name: "status", Default: "pending", Choices: []string{"pending", "payment_failed"}},
		{Name: "days", Type: "int", Default: "7", Choices: []string{}},
		{Name: "limit", Choices: []string{}},
	}
	if !reflect.DeepEqual(q.Params, want) {
		t.Errorf("params %+v", q.Params)
	}
	if q.SQL != "-- a comment that belongs to the SQL\nSELECT * FROM orders WHERE status = :status" {
		t.Errorf("sql %q", q.SQL)
	}

	again := ParseSaved(FormatSaved(q))
	again.Path, q.Path = "", ""
	if !reflect.DeepEqual(again, q) {
		t.Errorf("round trip:\n%+v\n%+v", again, q)
	}

	// A plain .sql file is all SQL.
	plain := ParseSaved("-- just a comment\r\nSELECT 1;\r\n")
	if plain.Name != "" || plain.SQL != "-- just a comment\nSELECT 1;" {
		t.Errorf("plain %+v", plain)
	}
}

func TestSavedQueries(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "queries")
	s := NewSavedQueries(root, "~/q", filepath.Join(dir, "state"))

	list, err := s.List()
	if err != nil || len(list.Queries) != 0 || list.Dir != "~/q" {
		t.Fatalf("empty: %+v %v", list, err)
	}
	if _, err := s.Save(SavedQuery{Name: " "}, ""); !errors.Is(err, ErrSavedName) {
		t.Errorf("no name: %v", err)
	}
	for _, bad := range []string{"../out", "/abs", ".git", "a/../../b", "a/.hidden"} {
		if _, err := s.Save(SavedQuery{Name: "x", Folder: bad}, ""); !errors.Is(err, ErrSavedFolder) {
			t.Errorf("folder %q: %v", bad, err)
		}
	}

	a, err := s.Save(SavedQuery{Name: "Unpaid orders!", Folder: "support", SQL: "SELECT :days", Tags: []string{"orders"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if a.Path != "support/unpaid-orders.sql" || a.Folder != "support" || a.Changed.IsZero() {
		t.Errorf("saved %+v", a)
	}
	b, _ := s.Save(SavedQuery{Name: "Unpaid orders", Folder: "support", SQL: "SELECT 2"}, "")
	if b.Path != "support/unpaid-orders-2.sql" {
		t.Errorf("second path %q", b.Path)
	}

	if err := s.SetFavorite(a.Path, true); err != nil {
		t.Fatal(err)
	}
	run := SavedRun{At: time.Date(2026, 12, 8, 13, 22, 0, 0, time.UTC), State: "done", Rows: 37, ElapsedMs: 84, Connection: "shop"}
	if err := s.RecordRun(a.Path, run); err != nil {
		t.Fatal(err)
	}

	// Moving keeps the favorite and the last run.
	a.Folder = "reports"
	a.SQL = "SELECT 3"
	moved, err := s.Save(a, a.Path)
	if err != nil {
		t.Fatal(err)
	}
	if moved.Path != "reports/unpaid-orders.sql" || !moved.Favorite || moved.LastRun == nil || *moved.LastRun != run || moved.SQL != "SELECT 3" {
		t.Errorf("moved %+v", moved)
	}
	if _, err := os.Stat(filepath.Join(root, "support", "unpaid-orders.sql")); !os.IsNotExist(err) {
		t.Errorf("old file left: %v", err)
	}

	if _, err := s.NewFolder("scratch"); err != nil {
		t.Fatal(err)
	}
	imp, err := s.Import("/somewhere/Top customers.sql", "SELECT 4\n", "", "")
	if err != nil || imp.Path != "top-customers.sql" || imp.Name != "Top customers" {
		t.Errorf("import %+v %v", imp, err)
	}
	// Files that are not .sql, and hidden folders, are not listed.
	os.WriteFile(filepath.Join(root, "notes.txt"), []byte("x"), 0o644)
	os.MkdirAll(filepath.Join(root, ".git"), 0o755)
	os.WriteFile(filepath.Join(root, ".git", "x.sql"), []byte("x"), 0o644)

	list, err = s.List()
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, q := range list.Queries {
		paths = append(paths, q.Path)
	}
	if !reflect.DeepEqual(paths, []string{"reports/unpaid-orders.sql", "support/unpaid-orders-2.sql", "top-customers.sql"}) {
		t.Errorf("paths %q", paths)
	}
	if !reflect.DeepEqual(list.Folders, []string{"reports", "scratch", "support"}) {
		t.Errorf("folders %q", list.Folders)
	}

	if err := s.Delete(moved.Path); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(moved.Path); !errors.Is(err, ErrSavedPath) {
		t.Errorf("delete twice: %v", err)
	}
	if err := s.Delete("../x.sql"); err == nil {
		t.Error("deleted outside the folder")
	}
	// A new query at the old path does not inherit the favorite.
	again, _ := s.Save(SavedQuery{Name: "Unpaid orders", Folder: "reports"}, "")
	if again.Favorite || again.LastRun != nil {
		t.Errorf("inherited state %+v", again)
	}
}

func TestSavedConnectionLine(t *testing.T) {
	q := ParseSaved("-- name: Orders\n-- connection: shop-prod\n-- tags: a\n\nSELECT 1\n")
	if q.Connection != "shop-prod" || q.Name != "Orders" || q.SQL != "SELECT 1" {
		t.Fatalf("%+v", q)
	}
	if text := FormatSaved(q); !strings.HasPrefix(text, "-- name: Orders\n-- connection: shop-prod\n") {
		t.Errorf("%q", text)
	}
	if !q.For("Shop-Prod") || q.For("school") || !q.For("") {
		t.Error("For")
	}
	if !(SavedQuery{}).For("x") {
		t.Error("a query tied to nothing is for every connection")
	}
}
