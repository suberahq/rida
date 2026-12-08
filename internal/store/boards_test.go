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
	b := NewBoards(filepath.Join(dir, "boards"), "~/rida/boards")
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
	text, _ := os.ReadFile(filepath.Join(dir, "boards", "shop-overview.yaml"))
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
	_ = os.WriteFile(filepath.Join(dir, "boards", "broken.yaml"), []byte("name: [x"), 0o644)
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
