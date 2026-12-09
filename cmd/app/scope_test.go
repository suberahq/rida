package main

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/suberahq/rida/internal/store"
)

// Saved queries and boards are listed only on the connection they are for.
func TestListedOnTheirConnection(t *testing.T) {
	dir := t.TempDir()
	saved := store.NewSavedQueries(filepath.Join(dir, "queries"), "~/rida/queries", dir)
	boards := store.NewBoards(filepath.Join(dir, "boards"), "~/rida/boards")
	r := newHistoryRecorder(nil, func(store.HistoryEntry) {}, nil)
	for _, n := range []string{"shop-prod", "school", "shop"} {
		r.track(n, store.Connection{Name: n})
	}
	ss := &SavedService{s: saved, boards: boards, history: r}
	bs := &BoardService{boards: boards, saved: saved, history: r}

	mustSave := func(name, folder, conn string) store.SavedQuery {
		q, err := ss.Save(store.SavedQuery{Name: name, Folder: folder, SQL: "SELECT 1"}, "", conn)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	shop := mustSave("Orders", "shop", "shop-prod")
	mustSave("Lessons", "school", "school")
	// Written before queries named a connection: it goes with its last run.
	old, err := saved.Save(store.SavedQuery{Name: "Old", SQL: "SELECT 2"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := saved.RecordRun(old.Path, store.SavedRun{State: "done", Connection: "school · rida@localhost"}); err != nil {
		t.Fatal(err)
	}
	anyConn, _ := saved.Save(store.SavedQuery{Name: "Anywhere", SQL: "SELECT 3"}, "")
	if _, err := ss.NewFolder("empty"); err != nil {
		t.Fatal(err)
	}

	names := func(conn string) (qs, folders []string) {
		l, err := ss.List(conn)
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range l.Queries {
			qs = append(qs, q.Name)
		}
		slices.Sort(qs)
		return qs, l.Folders
	}
	if qs, fs := names("shop-prod"); !slices.Equal(qs, []string{"Anywhere", "Orders"}) || slices.Contains(fs, "school") || !slices.Contains(fs, "empty") {
		t.Errorf("shop-prod lists %v in %v", qs, fs)
	}
	if qs, _ := names("school"); !slices.Equal(qs, []string{"Anywhere", "Lessons", "Old"}) {
		t.Errorf("school lists %v", qs)
	}
	if qs, _ := names(""); len(qs) != 4 {
		t.Errorf("all lists %v", qs)
	}

	// A new board is tied to the connection; an old one goes with its tiles.
	if _, err := bs.Save(store.Board{Name: "Shop", Tiles: []store.BoardTile{{Query: anyConn.Path}}}, "shop-prod"); err != nil {
		t.Fatal(err)
	}
	if _, err := boards.Save(store.Board{Name: "Old school", Tiles: []store.BoardTile{{Query: old.Path}, {Query: anyConn.Path}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := boards.Save(store.Board{Name: "Mixed", Tiles: []store.BoardTile{{Query: old.Path}, {Query: shop.Path}}}); err != nil {
		t.Fatal(err)
	}
	boardNames := func(conn string) []string {
		l, err := bs.List(conn)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, b := range l.Boards {
			out = append(out, b.Name)
		}
		return out
	}
	if got := boardNames("shop-prod"); !slices.Equal(got, []string{"Mixed", "Shop"}) {
		t.Errorf("shop-prod boards %v", got)
	}
	if got := boardNames("school"); !slices.Equal(got, []string{"Mixed", "Old school"}) {
		t.Errorf("school boards %v", got)
	}

	// Renaming the connection takes its queries and boards along.
	if n, err := saved.RenameConnection("shop-prod", "shop"); err != nil || n != 1 {
		t.Fatalf("renamed %d %v", n, err)
	}
	if n, err := boards.RenameConnection("shop-prod", "shop"); err != nil || n != 1 {
		t.Fatalf("renamed boards %d %v", n, err)
	}
	if qs, _ := names("shop"); !slices.Equal(qs, []string{"Anywhere", "Orders"}) {
		t.Errorf("after rename %v", qs)
	}
	if got := boardNames("shop"); !slices.Contains(got, "Shop") {
		t.Errorf("after rename boards %v", got)
	}
	q, _ := saved.Get(shop.Path)
	if q.Connection != "shop" || q.SQL != "SELECT 1" || q.Name != "Orders" {
		t.Errorf("rewritten %+v", q)
	}
}
