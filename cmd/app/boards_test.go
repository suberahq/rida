package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

func TestBoardTiles(t *testing.T) {
	if os.Getenv("RIDA_TEST_PG") != "1" {
		t.Skip("set RIDA_TEST_PG=1 to test against PostgreSQL")
	}
	ctx := context.Background()
	dir := t.TempDir()
	h, _ := store.NewHistory(dir, 100)
	r := newHistoryRecorder(h, func(store.HistoryEntry) {}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	mgr := core.NewManager(core.Options{SpoolDir: t.TempDir()})
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })
	sess, err := mgr.Connect(ctx, "postgres", driver.ConnConfig{Host: "localhost", Port: 5432, Database: "rida", User: "rida", Password: "rida", Options: map[string]string{"sslmode": "disable"}})
	if err != nil {
		t.Fatal(err)
	}
	r.track(sess.ID, store.Connection{ID: "c1", Name: "compose", Environment: store.EnvStaging})

	queries := filepath.Join(dir, "queries")
	_ = os.MkdirAll(filepath.Join(queries, "compose"), 0o755)
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(queries, "compose", name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("series.sql", "-- name: Series\n-- param: days int = 7\n-- param: label = a | b\nSELECT g AS day, g * 10 AS total, :label AS label FROM generate_series(1, :days) g")
	write("needs.sql", "-- name: Needs\nSELECT :who")
	write("writes.sql", "-- name: Writes\nCREATE TABLE board_t (a int)")
	svc := &BoardService{boards: store.NewBoards(filepath.Join(dir, "boards"), "~/rida/boards"), saved: store.NewSavedQueries(queries, "~/rida/queries", dir), mgr: mgr, history: r}

	// Defaults fill what the board does not choose.
	res := svc.RunTile(ctx, sess.ID, "series.sql", nil, false)
	if res.Error != "" || res.Name != "Series" || len(res.Rows) != 7 || *res.Rows[6][1] != "70" || *res.Rows[0][2] != "a" || len(res.Params) != 2 {
		t.Fatalf("defaults: %+v", res)
	}
	res = svc.RunTile(ctx, sess.ID, "series.sql", map[string]string{"days": "30", "label": "b"}, true)
	if res.Error != "" || len(res.Rows) != 30 || *res.Rows[0][2] != "b" {
		t.Errorf("chosen: %+v", res)
	}
	if res := svc.RunTile(ctx, sess.ID, "needs.sql", nil, false); !strings.Contains(res.Error, ":who") {
		t.Errorf("no value: %+v", res)
	}
	if res := svc.RunTile(ctx, sess.ID, "gone.sql", nil, false); !res.Missing {
		t.Errorf("missing: %+v", res)
	}
	// Tiles run read-only.
	if res := svc.RunTile(ctx, sess.ID, "writes.sql", nil, false); res.Error == "" {
		t.Errorf("the write ran: %+v", res)
	}
	// Runs by the user are in history; runs by the timer are not.
	all, _ := h.For("c1")
	if len(all) != 2 || all[0].RunBy != "Board" {
		t.Errorf("history %d %+v", len(all), all)
	}
	// Parameters shared between tiles are listed once.
	params := svc.Params(sess.ID, []string{"series.sql", "needs.sql", "series.sql"})
	if len(params) != 3 || params[0].Name != "label" || params[1].Name != "days" || params[2].Name != "who" {
		t.Errorf("params %+v", params)
	}
}
