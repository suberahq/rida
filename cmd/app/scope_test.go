package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/suberahq/rida/internal/store"
)

// Each connection keeps its saved queries and boards in its own folder,
// and lists only those.
func TestKeptByConnection(t *testing.T) {
	dir := t.TempDir()
	saved := store.NewSavedQueries(filepath.Join(dir, "queries"), "~/rida/queries", dir)
	boards := store.NewBoards(filepath.Join(dir, "boards"), "~/rida/boards")
	r := newHistoryRecorder(nil, func(store.HistoryEntry) {}, nil)
	for _, n := range []string{"shop-prod", "school"} {
		r.track(n, store.Connection{Name: n})
	}
	ss := &SavedService{s: saved, boards: boards, history: r}
	bs := &BoardService{boards: boards, saved: saved, history: r}

	orders, err := ss.Save(store.SavedQuery{Name: "Orders", Folder: "shop", SQL: "SELECT 1"}, "", "shop-prod")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ss.Save(store.SavedQuery{Name: "Lessons", SQL: "SELECT 2"}, "", "school"); err != nil {
		t.Fatal(err)
	}
	if _, err := ss.NewFolder("school", "empty"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "queries", "shop-prod", "shop", "orders.sql")); err != nil {
		t.Errorf("not in the connection's folder: %v", err)
	}
	if orders.Connection != "shop-prod" {
		t.Errorf("file names %q", orders.Connection)
	}

	names := func(conn string) (qs, folders []string, dir string) {
		l, err := ss.List(conn)
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range l.Queries {
			qs = append(qs, q.Name)
		}
		return qs, l.Folders, l.Dir
	}
	if qs, fs, d := names("shop-prod"); !slices.Equal(qs, []string{"Orders"}) || !slices.Equal(fs, []string{"shop"}) || d != "~/rida/queries/shop-prod" {
		t.Errorf("shop-prod lists %v in %v at %s", qs, fs, d)
	}
	if qs, fs, _ := names("school"); !slices.Equal(qs, []string{"Lessons"}) || !slices.Equal(fs, []string{"empty"}) {
		t.Errorf("school lists %v in %v", qs, fs)
	}
	// Another connection's query is not there to read, star or delete.
	if _, err := queryFor(saved, r, "school", orders.Path); err == nil {
		t.Error("school reads shop-prod's query")
	}
	if err := ss.Delete("school", orders.Path); err == nil {
		t.Error("school deletes shop-prod's query")
	}

	board, err := bs.Save(store.Board{Name: "Shop", Tiles: []store.BoardTile{{Query: orders.Path}}}, "shop-prod")
	if err != nil {
		t.Fatal(err)
	}
	if l, _ := bs.List("school"); len(l.Boards) != 0 {
		t.Errorf("school boards %+v", l.Boards)
	}
	if l, _ := bs.List("shop-prod"); len(l.Boards) != 1 || l.Boards[0].Connection != "shop-prod" || l.Dir != "~/rida/boards/shop-prod" {
		t.Errorf("shop-prod boards %+v", l)
	}
	if ps := bs.Params("school", []string{orders.Path}); len(ps) != 0 {
		t.Errorf("school params %v", ps)
	}

	// Moving a query to another folder points the connection's boards at it.
	moved, err := ss.Save(store.SavedQuery{Name: "Orders", Folder: "reports", SQL: "SELECT 1"}, orders.Path, "shop-prod")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := bs.Get("shop-prod", board.Path); b.Tiles[0].Query != moved.Path {
		t.Errorf("tile still shows %s", b.Tiles[0].Query)
	}

	// Renaming the connection takes its folders along.
	if n, err := saved.RenameConnection("shop-prod", "shop"); err != nil || n != 1 {
		t.Fatalf("renamed %d %v", n, err)
	}
	if n, err := boards.RenameConnection("shop-prod", "shop"); err != nil || n != 1 {
		t.Fatalf("renamed boards %d %v", n, err)
	}
	r.track("shop", store.Connection{Name: "shop"})
	if qs, _, _ := names("shop"); !slices.Equal(qs, []string{"Orders"}) {
		t.Errorf("after rename %v", qs)
	}
	if l, _ := bs.List("shop"); len(l.Boards) != 1 {
		t.Errorf("after rename boards %+v", l.Boards)
	}
}

// Saved queries and boards kept before each connection had its own folder
// move to it; those for no connection wait to be adopted.
func TestMigrateAndAdopt(t *testing.T) {
	dir := t.TempDir()
	qdir, bdir := filepath.Join(dir, "queries"), filepath.Join(dir, "boards")
	os.MkdirAll(qdir, 0o755)
	os.MkdirAll(bdir, 0o755)
	os.WriteFile(filepath.Join(qdir, "orders.sql"), []byte("-- name: Orders\n-- connection: shop\n\nSELECT 1\n"), 0o644)
	os.WriteFile(filepath.Join(qdir, "free.sql"), []byte("SELECT 2\n"), 0o644)
	// A board naming no connection goes with its tiles' queries.
	os.WriteFile(filepath.Join(bdir, "b.yaml"), []byte("name: B\ntiles:\n  - query: orders.sql\n"), 0o644)
	os.WriteFile(filepath.Join(bdir, "c.yaml"), []byte("name: C\ntiles:\n  - query: free.sql\n"), 0o644)

	saved := store.NewSavedQueries(qdir, "~/rida/queries", dir)
	boards := store.NewBoards(bdir, "~/rida/boards")
	owners, err := saved.Migrate()
	if err != nil {
		t.Fatal(err)
	}
	if n, err := boards.Migrate(func(b store.BoardInfo) string { return boardOwner(b, owners) }); err != nil || n != 2 {
		t.Fatalf("boards %d %v", n, err)
	}
	r := newHistoryRecorder(nil, func(store.HistoryEntry) {}, nil)
	r.track("s1", store.Connection{Name: "shop"})
	r.track("s2", store.Connection{Name: "school"})
	ss := &SavedService{s: saved, boards: boards, history: r}
	bs := &BoardService{boards: boards, saved: saved, history: r}
	if l, _ := bs.List("s1"); len(l.Boards) != 1 || l.Boards[0].Name != "B" {
		t.Errorf("shop boards %+v", l.Boards)
	}
	if u := ss.Unassigned(); u.Queries != 1 || u.Boards != 1 || u.Dir != "~/rida/queries/_unassigned" {
		t.Errorf("unassigned %+v", u)
	}
	if u, err := ss.Adopt("s2"); err != nil || u.Queries != 1 || u.Boards != 1 {
		t.Fatalf("adopt %+v %v", u, err)
	}
	if l, _ := ss.List("s2"); len(l.Queries) != 1 || l.Queries[0].Connection != "school" {
		t.Errorf("school %+v", l.Queries)
	}
	if u := ss.Unassigned(); u.Queries != 0 || u.Boards != 0 {
		t.Errorf("left %+v", u)
	}
}
