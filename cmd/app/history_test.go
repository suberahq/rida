package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

func TestHistoryRecorder(t *testing.T) {
	h, err := store.NewHistory(t.TempDir(), 100)
	if err != nil {
		t.Fatal(err)
	}
	var emitted []store.HistoryEntry
	r := newHistoryRecorder(h, func(e store.HistoryEntry) { emitted = append(emitted, e) }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.track("s1", store.Connection{ID: "c1", Name: "shop-staging", Environment: store.EnvStaging})
	at := time.Date(2026, 12, 8, 13, 41, 7, 0, time.Local)

	r.record(core.QueryEnd{SessionID: "s1", SQL: "SELECT 1", Started: at, Progress: core.Progress{
		QueryID: "q1", State: core.StateDone, Columns: []driver.Column{{Name: "x"}}, Rows: 1, Tag: "SELECT 1", ElapsedMs: 2.5,
	}})
	r.record(core.QueryEnd{SessionID: "s1", SQL: "UPDATE t SET a = 1", Started: at, Progress: core.Progress{
		QueryID: "q2", State: core.StateDone, Tag: "UPDATE 12",
	}})
	r.record(core.QueryEnd{SessionID: "s1", SQL: "SELEC", Started: at, Progress: core.Progress{
		QueryID: "q3", State: core.StateFailed, Error: "syntax error",
	}})
	// A session not opened from a saved connection, like the benchmark's.
	r.record(core.QueryEnd{SessionID: "bench", SQL: "SELECT 2", Started: at, Progress: core.Progress{QueryID: "q4", State: core.StateDone}})

	svc := &HistoryService{h: h, history: r}
	all, err := svc.List("s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 || len(emitted) != 3 {
		t.Fatalf("recorded %d, emitted %d; want 3 each", len(all), len(emitted))
	}
	sel, upd, bad := all[2], all[1], all[0] // newest first
	if sel.ID != "q1" || sel.Connection != "shop-staging" || sel.ConnectionID != "c1" || sel.Environment != store.EnvStaging ||
		sel.RunBy != "you" || sel.Rows != 1 || sel.Write || sel.ElapsedMs != 2.5 || !sel.At.Equal(at) || sel.At.Location() != time.UTC {
		t.Errorf("select entry = %+v", sel)
	}
	if !upd.Write || upd.Rows != 12 {
		t.Errorf("update entry = %+v, want a write of 12 rows", upd)
	}
	if bad.State != "failed" || bad.Error != "syntax error" || bad.Write {
		t.Errorf("failed entry = %+v", bad)
	}

	if err := svc.Clear("s1"); err != nil {
		t.Fatal(err)
	}
	if all, _ := svc.List("s1"); len(all) != 0 {
		t.Errorf("after Clear: %d entries", len(all))
	}
}

func TestIsWriteAndTagRows(t *testing.T) {
	for tag, want := range map[string]bool{
		"SELECT 3": false, "INSERT 0 5": true, "UPDATE 0": true, "DELETE 2": true, "MERGE 1": true,
		"CREATE TABLE": true, "ALTER TABLE": true, "DROP INDEX": true, "TRUNCATE TABLE": true,
		"SHOW": false, "SET": false, "BEGIN": false, "EXPLAIN": false, "": false, "UPDATED": false,
	} {
		if got := isWrite(tag); got != want {
			t.Errorf("isWrite(%q) = %v, want %v", tag, got, want)
		}
	}
	for tag, want := range map[string]int64{"INSERT 0 5": 5, "UPDATE 12": 12, "CREATE TABLE": 0, "": 0, "SELECT": 0} {
		if got := tagRows(tag); got != want {
			t.Errorf("tagRows(%q) = %d, want %d", tag, got, want)
		}
	}
}

func TestMaskPasswords(t *testing.T) {
	for in, want := range map[string]string{
		"ALTER ROLE app PASSWORD 'hunter2'":                                           "ALTER ROLE app PASSWORD '••••'",
		"create user x with encrypted password 'it''s secret' valid until 'infinity'": "create user x with encrypted password '••••' valid until 'infinity'",
		"SELECT dblink_connect('host=db user=a password=s3cr3t dbname=b')":            "SELECT dblink_connect('host=db user=a password=•••• dbname=b')",
		"SELECT password FROM users WHERE password_reset IS NULL":                     "SELECT password FROM users WHERE password_reset IS NULL",
		"ALTER ROLE app PASSWORD NULL":                                                "ALTER ROLE app PASSWORD NULL",
	} {
		if got := maskPasswords(in); got != want {
			t.Errorf("maskPasswords(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}

// TestHistoryEndToEnd connects through the service, as the app does, and
// checks what history keeps of typed statements and browsing.
func TestHistoryEndToEnd(t *testing.T) {
	if os.Getenv("RIDA_TEST_PG") != "1" {
		t.Skip("set RIDA_TEST_PG=1 to test against PostgreSQL")
	}
	dir := t.TempDir()
	h, _ := store.NewHistory(dir, 100)
	added := make(chan store.HistoryEntry, 8)
	r := newHistoryRecorder(h, func(e store.HistoryEntry) { added <- e }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	mgr := core.NewManager(core.Options{OnQueryEnd: r.record, SpoolDir: t.TempDir()})
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })
	conns, _ := store.NewConnections(dir)
	cs := &ConnectionService{mgr: mgr, conns: conns, secrets: &store.MemorySecrets{}, history: r}
	qs := &QueryService{mgr: mgr}

	res, err := cs.Connect(context.Background(), ConnectForm{
		Name: "compose", Driver: "postgres", Host: "localhost", Port: 5432, Database: "rida", User: "rida", Password: "rida",
		Environment: store.EnvLocal,
	})
	if err != nil {
		t.Fatal(err)
	}
	sid := res.Session.ID
	next := func() store.HistoryEntry {
		t.Helper()
		select {
		case e := <-added:
			return e
		case <-time.After(10 * time.Second):
			t.Fatal("nothing recorded")
			return store.HistoryEntry{}
		}
	}
	run := func(sql string) store.HistoryEntry {
		t.Helper()
		if _, err := qs.Run(sid, sql); err != nil {
			t.Fatal(err)
		}
		return next()
	}

	e := run("SELECT g FROM generate_series(1, 42) g")
	if e.Connection != "compose" || e.ConnectionID != res.ConnectionID || e.Environment != store.EnvLocal || e.State != "done" || e.Rows != 42 || e.Write || e.Tag != "SELECT 42" {
		t.Errorf("select = %+v", e)
	}
	run("CREATE TEMP TABLE hist_t (a int)")
	e = run("INSERT INTO hist_t SELECT generate_series(1, 5)")
	if !e.Write || e.Rows != 5 {
		t.Errorf("insert = %+v, want a write of 5 rows", e)
	}
	e = run("SELECT * FROM no_such_table")
	if e.State != "failed" || e.Error == "" {
		t.Errorf("failed = %+v", e)
	}
	// The role does not exist, so this fails; the password must still not be kept.
	e = run("ALTER ROLE no_such_role PASSWORD 'hunter2'")
	if e.SQL != "ALTER ROLE no_such_role PASSWORD '••••'" {
		t.Errorf("password kept: %q", e.SQL)
	}

	// Browsing a table is not typed SQL and is not recorded.
	if _, err := qs.Browse(sid, driver.Select{Schema: "pg_catalog", Name: "pg_class", Limit: 5}); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-added:
		t.Errorf("browse recorded: %+v", e)
	case <-time.After(500 * time.Millisecond):
	}

	all, _ := (&HistoryService{h: h, history: r}).List(sid)
	if len(all) != 5 || all[0].SQL != "ALTER ROLE no_such_role PASSWORD '••••'" {
		t.Errorf("history has %d entries, newest %q", len(all), all[0].SQL)
	}
	b, _ := os.ReadFile(dir + "/history/" + res.ConnectionID + ".jsonl")
	if len(b) == 0 || strings.Contains(string(b), "hunter2") {
		t.Error("history file is empty or holds the password")
	}
}
