package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"testing"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

// TestUndoCommit commits row changes, changes one row again, and undoes
// the commit: the rows unchanged since go back, the other is left alone,
// and the row's history shows each change.
func TestUndoCommit(t *testing.T) {
	if os.Getenv("RIDA_TEST_PG") != "1" {
		t.Skip("set RIDA_TEST_PG=1 to test against PostgreSQL")
	}
	ctx := context.Background()
	dir := t.TempDir()
	h, _ := store.NewHistory(dir, 100)
	commits, _ := store.NewCommits(dir, 50)
	var entries []store.HistoryEntry
	r := newHistoryRecorder(h, func(e store.HistoryEntry) { entries = append(entries, e) }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.commits = commits
	ended := make(chan core.Progress, 64)
	mgr := core.NewManager(core.Options{SpoolDir: t.TempDir(), OnQueryEnd: func(q core.QueryEnd) {
		r.record(q)
		ended <- q.Progress
	}})
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })
	sess, err := mgr.Connect(ctx, "postgres", driver.ConnConfig{Host: "localhost", Port: 5432, Database: "rida", User: "rida", Password: "rida", Options: map[string]string{"sslmode": "disable"}})
	if err != nil {
		t.Fatal(err)
	}
	r.track(sess.ID, store.Connection{ID: "c1", Name: "compose", Environment: store.EnvStaging})
	exec := func(sql string) {
		t.Helper()
		id, err := mgr.Run(sess.ID, sql)
		if err != nil {
			t.Fatal(err)
		}
		for p := range ended {
			if p.QueryID == id {
				if p.State != core.StateDone {
					t.Fatalf("%s: %s", sql, p.Error)
				}
				return
			}
		}
	}
	exec("CREATE TABLE undo_t (id int PRIMARY KEY, status text NOT NULL, total numeric(10,2), twice int GENERATED ALWAYS AS (id * 2) STORED)")
	t.Cleanup(func() { exec("DROP TABLE undo_t") })
	exec("INSERT INTO undo_t VALUES (1, 'pending', 10), (2, 'pending', 20), (3, 'paid', 30)")

	svc := &QueryService{mgr: mgr, history: r}
	var o driver.Object
	objs, err := mgr.Objects(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range objs {
		if x.Schema == "public" && x.Name == "undo_t" {
			o = x
		}
	}
	s := func(v string) *string { return &v }
	key := func(id string) map[string]string { return map[string]string{"id": id} }
	commit := func(changes ...driver.RowChange) string {
		t.Helper()
		if _, err := svc.ApplyRows(ctx, sess.ID, o, changes, ""); err != nil {
			t.Fatal(err)
		}
		e := entries[len(entries)-1]
		if !e.Undoable {
			t.Fatalf("not kept: %+v", e)
		}
		return e.ID
	}
	// The commit to undo: an update typed as "12.5" but kept as "12.50", a
	// delete of a row with a generated column, and an insert.
	first := commit(
		driver.RowChange{Kind: driver.RowUpdate, Key: key("1"), Values: map[string]*string{"status": s("paid"), "total": s("12.5")},
			Original: map[string]*string{"status": s("pending"), "total": s("10.00")}},
		driver.RowChange{Kind: driver.RowDelete, Key: key("2"),
			Original: map[string]*string{"id": s("2"), "status": s("pending"), "total": s("20.00"), "twice": s("4")}},
		driver.RowChange{Kind: driver.RowInsert, Values: map[string]*string{"id": s("4"), "status": s("new")}},
	)
	// Row 4 is changed again afterwards.
	commit(driver.RowChange{Kind: driver.RowUpdate, Key: key("4"), Values: map[string]*string{"status": s("paid")},
		Original: map[string]*string{"status": s("new")}})

	rev, err := svc.UndoReview(ctx, sess.ID, first)
	if err != nil {
		t.Fatal(err)
	}
	states := []UndoState{}
	for _, row := range rev.Rows {
		states = append(states, row.State)
	}
	if rev.Restore != 2 || rev.Skipped != 1 || states[0] != UndoRestore || states[1] != UndoRestore || states[2] != UndoEdited {
		t.Fatalf("review %+v %v", rev, states)
	}
	if len(rev.Problems) != 0 || len(rev.Statements) != 2 {
		t.Errorf("plan %+v %+v", rev.Statements, rev.Problems)
	}
	if c := rev.Rows[0].Columns; c[1].Column != "total" || *c[1].Now != "12.50" || *c[1].Restores != "10.00" {
		t.Errorf("columns %+v", c)
	}

	res, err := svc.Undo(ctx, sess.ID, first, "")
	if err != nil || res.Restored != 2 || res.Skipped != 1 {
		t.Fatalf("undo %+v %v", res, err)
	}
	cols, rows, err := mgr.Lookup(ctx, sess.ID, driver.Select{Schema: "public", Name: "undo_t", OrderBy: []string{"id"}, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	got := ""
	for _, row := range rows {
		for j := range cols {
			if row[j] != nil {
				got += *row[j]
			}
			got += ","
		}
		got += ";"
	}
	if got != "1,pending,10.00,2,;2,pending,20.00,4,;3,paid,30.00,6,;4,paid,,8,;" {
		t.Errorf("after undo %q", got)
	}
	// Undoing again finds nothing to put back.
	if _, err := svc.Undo(ctx, sess.ID, first, ""); !errors.Is(err, ErrNothingToUndo) {
		t.Errorf("again %v", err)
	}

	// Row 1: changed by the commit, then by the undo, newest first.
	events, err := svc.RowHistory(sess.ID, o, key("1"))
	if err != nil || len(events) != 2 || *events[0].Columns[0].Now != "pending" || *events[1].Columns[0].Now != "paid" {
		t.Fatalf("history %+v %v", events, err)
	}
	if ev, _ := svc.RowHistory(sess.ID, o, key("4")); len(ev) != 2 || ev[1].Kind != driver.RowInsert {
		t.Errorf("row 4 %+v", ev)
	}
	// Another connection cannot undo it.
	r.track(sess.ID, store.Connection{ID: "c2", Name: "other"})
	if _, err := svc.UndoReview(ctx, sess.ID, first); err == nil {
		t.Error("undone from another connection")
	}
}
