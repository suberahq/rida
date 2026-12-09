package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBoards(t *testing.T) {
	dir := t.TempDir()
	b := NewBoards(filepath.Join(dir, "boards"), "~/rida/boards").For("shop")
	if list, err := b.List(); err != nil || len(list) != 0 {
		t.Fatalf("empty: %v %v", list, err)
	}
	limit := 25.0
	saved, err := b.Save(Board{
		Name: "Shop overview", RefreshMinutes: 5, Params: map[string]string{"days": "30"},
		Tiles: []BoardTile{
			{Query: "paid-revenue.sql", Show: ShowNumber, Prefix: "€"},
			{Query: "support/unpaid-orders.sql", Show: ShowNumber, AlertAbove: &limit},
			{Query: "revenue-by-day.sql", Show: ShowLine, Size: SizeLarge},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if saved.Path != "shop-overview.yaml" || saved.RefreshMinutes != 5 || len(saved.Tiles) != 3 || *saved.Tiles[1].AlertAbove != 25 || saved.Params["days"] != "30" {
		t.Errorf("saved %+v", saved)
	}
	text, _ := os.ReadFile(filepath.Join(dir, "boards", "shop", "shop-overview.yaml"))
	for _, want := range []string{"name: Shop overview", "refresh: 5m", "alert_above: 25", "show: line", "size: large"} {
		if !strings.Contains(string(text), want) {
			t.Errorf("file lacks %q:\n%s", want, text)
		}
	}
	// A second board of the same name gets its own file.
	again, err := b.Save(Board{Name: "Shop overview"})
	if err != nil || again.Path != "shop-overview-2.yaml" {
		t.Errorf("second: %+v %v", again, err)
	}
	// A broken file is listed, with why.
	_ = os.WriteFile(filepath.Join(dir, "boards", "shop", "broken.yaml"), []byte("name: [x"), 0o644)
	list, _ := b.List()
	if len(list) != 3 || list[0].Path != "broken.yaml" || list[0].Error == "" || list[1].Name != "Shop overview" {
		t.Errorf("list %+v", list)
	}
	if err := b.Delete("shop-overview-2.yaml"); err != nil {
		t.Error(err)
	}
	for _, bad := range []string{"../x.yaml", "a/b.yaml", ".hidden.yaml", "x.txt", ""} {
		if _, err := b.Load(bad); !errors.Is(err, ErrBoardPath) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestParseBoard(t *testing.T) {
	for _, bad := range []string{
		"tiles: []",
		"name: x\nrefresh: soon",
		"name: x\ntiles:\n  - query: a.txt",
		"name: x\ntiles:\n  - query: a.sql\n    show: pie",
		"name: x\ntiles:\n  - query: a.sql\n    size: huge",
	} {
		if _, err := ParseBoard([]byte(bad)); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	board, err := ParseBoard([]byte("name: x\nrefresh: 1h\ntiles:\n  - query: a.sql\n"))
	if err != nil || board.RefreshMinutes != 60 || board.Tiles[0].Show != ShowAuto {
		t.Errorf("%+v %v", board, err)
	}
}

func TestBoardsMigrate(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "boards")
	b := NewBoards(root, "~/b")
	os.MkdirAll(root, 0o755)
	os.WriteFile(filepath.Join(root, "named.yaml"), []byte("name: Named\nconnection: shop\ntiles: []\n"), 0o644)
	os.WriteFile(filepath.Join(root, "old.yaml"), []byte("name: Old\ntiles:\n  - query: a.sql\n"), 0o644)
	os.WriteFile(filepath.Join(root, "loose.yaml"), []byte("name: Loose\ntiles: []\n"), 0o644)
	n, err := b.Migrate(func(i BoardInfo) string {
		if i.Name == "Old" {
			return "school"
		}
		return ""
	})
	if err != nil || n != 3 {
		t.Fatalf("migrate %d %v", n, err)
	}
	names := func(conn string) []string {
		l, _ := b.For(conn).List()
		var out []string
		for _, x := range l {
			out = append(out, x.Name)
		}
		return out
	}
	if got := names("shop"); len(got) != 1 || got[0] != "Named" {
		t.Errorf("shop %v", got)
	}
	if got := names("school"); len(got) != 1 || got[0] != "Old" {
		t.Errorf("school %v", got)
	}
	if b.Unassigned() != 1 {
		t.Errorf("unassigned %d", b.Unassigned())
	}
	if n, err := b.Adopt("shop"); err != nil || n != 1 || b.Unassigned() != 0 {
		t.Errorf("adopt %d %v", n, err)
	}
	if n, err := b.RenameConnection("shop", "shop-prod"); err != nil || n != 2 {
		t.Fatalf("rename %d %v", n, err)
	}
	moved, err := b.For("shop-prod").Load("named.yaml")
	if err != nil || moved.Connection != "shop-prod" {
		t.Errorf("renamed %+v %v", moved, err)
	}
	if _, err := os.Stat(filepath.Join(root, "shop")); !os.IsNotExist(err) {
		t.Errorf("old folder left: %v", err)
	}
}
