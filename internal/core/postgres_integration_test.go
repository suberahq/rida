package core_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	_ "github.com/suberahq/rida/internal/driver/postgres"
)

// These tests exercise the core against the compose database. They run when
// RIDA_TEST_PG=1; see internal/driver/postgres for the connection variables.
func pgConfig(t *testing.T) driver.ConnConfig {
	t.Helper()
	if os.Getenv("RIDA_TEST_PG") != "1" {
		t.Skip("set RIDA_TEST_PG=1 to run against PostgreSQL")
	}
	env := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return def
	}
	port, _ := strconv.Atoi(env("RIDA_TEST_PG_PORT", "5432"))
	return driver.ConnConfig{
		Host: env("RIDA_TEST_PG_HOST", "localhost"), Port: port,
		Database: env("RIDA_TEST_PG_DATABASE", "rida"), User: env("RIDA_TEST_PG_USER", "rida"),
		Password: env("RIDA_TEST_PG_PASSWORD", "rida"), Options: map[string]string{"sslmode": "disable"},
	}
}

type events struct{ ch chan core.Progress }

func (e events) on(p core.Progress) { e.ch <- p }

// await returns the next progress for qid that satisfies ok.
func (e events) await(t *testing.T, qid string, ok func(core.Progress) bool) core.Progress {
	t.Helper()
	timeout := time.After(30 * time.Second)
	for {
		select {
		case p := <-e.ch:
			if p.QueryID == qid && ok(p) {
				return p
			}
		case <-timeout:
			t.Fatalf("query %s: timed out waiting for progress", qid)
		}
	}
}

func ended(p core.Progress) bool { return p.State != core.StateRunning }

func TestFirstRowsAndWindowsFromPostgres(t *testing.T) {
	cfg := pgConfig(t)
	ev := events{ch: make(chan core.Progress, 1024)}
	m := core.NewManager(core.Options{OnProgress: ev.on, SpoolDir: t.TempDir()})
	defer m.Shutdown(context.Background())
	s, err := m.Connect(context.Background(), "postgres", cfg)
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	qid, err := m.Run(s.ID, "SELECT g AS id, 'row ' || g AS label FROM generate_series(1, 1000000) AS g")
	if err != nil {
		t.Fatal(err)
	}
	first := ev.await(t, qid, func(p core.Progress) bool { return p.Rows > 0 })
	firstRows := time.Since(start)
	rows, err := m.Rows(qid, 0, 50)
	if err != nil || len(rows) != 50 || *rows[0][0] != "1" {
		t.Fatalf("first window: %d rows, err %v", len(rows), err)
	}
	t.Logf("first %d rows readable after %v", first.Rows, firstRows)
	if firstRows > time.Second {
		t.Errorf("first rows took %v, want under 1s", firstRows)
	}

	done := ev.await(t, qid, ended)
	if done.State != core.StateDone || done.Rows != 1_000_000 {
		t.Fatalf("final progress = %+v", done)
	}
	t.Logf("all rows after %v", time.Since(start))
	rows, err = m.Rows(qid, 999_990, 50)
	if err != nil || len(rows) != 10 || *rows[9][1] != "row 1000000" {
		t.Fatalf("last window: %d rows, err %v", len(rows), err)
	}
}

// TestCancelSleepingQuery is the spike's cancel acceptance test: cancelling
// SELECT pg_sleep(60) returns control in under a second and the backend no
// longer runs the statement.
func TestCancelSleepingQuery(t *testing.T) {
	cfg := pgConfig(t)
	ev := events{ch: make(chan core.Progress, 64)}
	m := core.NewManager(core.Options{OnProgress: ev.on, SpoolDir: t.TempDir()})
	defer m.Shutdown(context.Background())
	work, err := m.Connect(context.Background(), "postgres", cfg)
	if err != nil {
		t.Fatal(err)
	}
	probe, err := m.Connect(context.Background(), "postgres", cfg)
	if err != nil {
		t.Fatal(err)
	}
	activity := func() string {
		qid, err := m.Run(probe.ID, fmt.Sprintf(
			"SELECT coalesce((SELECT state || ':' || query FROM pg_stat_activity WHERE pid = %d), 'gone')", work.ProcessID))
		if err != nil {
			t.Fatal(err)
		}
		ev.await(t, qid, ended)
		rows, err := m.Rows(qid, 0, 1)
		if err != nil || len(rows) != 1 {
			t.Fatalf("probe: %v", err)
		}
		return *rows[0][0]
	}

	qid, err := m.Run(work.ID, "SELECT pg_sleep(60)")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for a := activity(); a[:7] != "active:"; a = activity() {
		if time.Now().After(deadline) {
			t.Fatalf("query never became active: %s", a)
		}
		time.Sleep(50 * time.Millisecond)
	}

	start := time.Now()
	if err := m.Cancel(qid); err != nil {
		t.Fatal(err)
	}
	p := ev.await(t, qid, ended)
	took := time.Since(start)
	t.Logf("cancel returned after %v; backend: %s", took, activity())
	if p.State != core.StateCancelled {
		t.Fatalf("state = %s (%s), want cancelled", p.State, p.Error)
	}
	if took > time.Second {
		t.Errorf("cancel took %v, want under 1s", took)
	}
	if a := activity(); a != "gone" && a[:5] != "idle:" {
		t.Errorf("backend still busy after cancel: %s", a)
	}
}

// TestActivityWhileBusy checks the activity monitor answers while the
// session runs a statement, can stop it, and goes with the session.
func TestActivityWhileBusy(t *testing.T) {
	cfg := pgConfig(t)
	ev := events{ch: make(chan core.Progress, 64)}
	m := core.NewManager(core.Options{OnProgress: ev.on, SpoolDir: t.TempDir()})
	defer m.Shutdown(context.Background())
	ctx := context.Background()
	work, err := m.Connect(ctx, "postgres", cfg)
	if err != nil {
		t.Fatal(err)
	}
	qid, err := m.Run(work.ID, "SELECT pg_sleep(60)")
	if err != nil {
		t.Fatal(err)
	}
	pid := int32(work.ProcessID)
	deadline := time.Now().Add(5 * time.Second)
	for {
		a, err := m.Activity(ctx, work.ID)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(a.Sessions, func(s driver.ServerSession) bool { return s.PID == pid })
		if i >= 0 && a.Sessions[i].State == "active" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the session's query never showed as active")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := m.CancelStatement(ctx, work.ID, pid); err != nil {
		t.Fatal(err)
	}
	if p := ev.await(t, qid, ended); p.State != core.StateFailed || !strings.Contains(p.Error, "canceling statement") {
		t.Errorf("query ended %s: %s", p.State, p.Error)
	}
	if err := m.Disconnect(ctx, work.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Activity(ctx, work.ID); !errors.Is(err, core.ErrNoSession) {
		t.Errorf("activity after disconnect: %v", err)
	}
}

func TestCatalogFromPostgres(t *testing.T) {
	cfg := pgConfig(t)
	m := core.NewManager(core.Options{SpoolDir: t.TempDir()})
	defer m.Shutdown(context.Background())
	ctx := context.Background()
	s, err := m.Connect(ctx, "postgres", cfg)
	if err != nil {
		t.Fatal(err)
	}
	cat, err := m.Catalog(ctx, s.ID, "public")
	if err != nil || cat.CurrentRole != cfg.User {
		t.Fatalf("catalog: role %q, %v", cat.CurrentRole, err)
	}
	a, err := m.RoleAccess(ctx, s.ID, "public", cfg.User)
	if err != nil || a.Role != cfg.User {
		t.Fatalf("access = %+v, %v", a, err)
	}
	if _, err := m.RoleAccess(ctx, s.ID, "public", ""); err == nil {
		t.Error("access without a role")
	}

	sel := driver.Select{Schema: "pg_catalog", Name: "pg_roles", Columns: []string{"rolname"},
		Filters: []driver.Filter{{Column: "rolname", Op: driver.OpEq, Value: cfg.User}}, Limit: 5}
	cols, rows, err := m.Lookup(ctx, s.ID, sel)
	if err != nil || len(cols) != 1 || len(rows) != 1 || *rows[0][0] != cfg.User {
		t.Fatalf("lookup: %v, %v, %v", cols, rows, err)
	}
	sel.Limit = core.MaxLookupRows + 1
	if _, _, err := m.Lookup(ctx, s.ID, sel); err == nil {
		t.Error("a lookup over the limit")
	}
}

// TestLostConnectionFromPostgres ends a session's backend from another
// session: the next statement fails as lost, and Reconnect brings it back.
func TestLostConnectionFromPostgres(t *testing.T) {
	cfg := pgConfig(t)
	ev := events{ch: make(chan core.Progress, 256)}
	m := core.NewManager(core.Options{OnProgress: ev.on, SpoolDir: t.TempDir()})
	defer m.Shutdown(context.Background())
	ctx := context.Background()
	a, err := m.Connect(ctx, "postgres", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if a.User != cfg.User {
		t.Errorf("session user %q", a.User)
	}
	run := func(sid, sql string) core.Progress {
		t.Helper()
		qid, err := m.Run(sid, sql)
		if err != nil {
			t.Fatal(err)
		}
		return ev.await(t, qid, ended)
	}

	// A plain failure keeps the connection, and says which error it is.
	p := run(a.ID, "SELECT * FROM rida_no_such_table")
	if p.State != core.StateFailed || p.Code != "42P01" || p.Lost || p.Position != 15 {
		t.Errorf("missing table: %+v", p)
	}
	// It says where in the statement the error is.
	if p := run(a.ID, "SELECT oid,\n  emial FROM pg_class"); p.Code != "42703" || p.Position != 15 {
		t.Errorf("missing column: %+v", p)
	}

	b, err := m.Connect(ctx, "postgres", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if p := run(b.ID, fmt.Sprintf("SELECT pg_terminate_backend(%d)", a.ProcessID)); p.State != core.StateDone {
		t.Fatalf("terminate: %+v", p)
	}
	p = run(a.ID, "SELECT 1")
	if p.State != core.StateFailed || !p.Lost {
		t.Fatalf("after the backend ended: %+v", p)
	}
	if err := m.Reconnect(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if p := run(a.ID, "SELECT 1"); p.State != core.StateDone || p.Lost {
		t.Errorf("after Reconnect: %+v", p)
	}
}

// TestQueryReadOnlyFromPostgres: reads work and stop at the row cap; writes,
// and a second statement that would end the transaction, do not.
func TestQueryReadOnlyFromPostgres(t *testing.T) {
	cfg := pgConfig(t)
	m := core.NewManager(core.Options{OnProgress: func(core.Progress) {}, SpoolDir: t.TempDir()})
	defer m.Shutdown(context.Background())
	ctx := context.Background()
	s, err := m.Connect(ctx, "postgres", cfg)
	if err != nil {
		t.Fatal(err)
	}
	cols, rows, truncated, err := m.QueryReadOnly(ctx, s.ID, "SELECT g AS n FROM generate_series(1, 50) g", nil, 10, 5*time.Second)
	if err != nil || len(cols) != 1 || cols[0].Name != "n" || len(rows) != 10 || !truncated || *rows[9][0] != "10" {
		t.Fatalf("read: %v rows, truncated %v, err %v", len(rows), truncated, err)
	}
	for _, sql := range []string{
		"CREATE TEMP TABLE ro_t (a int)",
		"SELECT 1; COMMIT; CREATE TEMP TABLE ro_t2 (a int)",
	} {
		if _, _, _, err := m.QueryReadOnly(ctx, s.ID, sql, nil, 10, 5*time.Second); err == nil {
			t.Errorf("%q ran", sql)
		}
	}
	if _, _, _, err := m.QueryReadOnly(ctx, s.ID, "SELECT pg_sleep(2)", nil, 10, 200*time.Millisecond); err == nil {
		t.Error("the time limit did not stop the statement")
	}
	// The session is usable afterwards, outside any transaction.
	if _, rows, _, err := m.QueryReadOnly(ctx, s.ID, "SELECT 1", nil, 10, time.Second); err != nil || len(rows) != 1 {
		t.Errorf("after: %v", err)
	}
	// Parameters are bound, not spliced into the text.
	days, quote := "3", "it's"
	_, rows, _, err = m.QueryReadOnlyParams(ctx, s.ID, "SELECT :days + 1, :q", map[string]*string{"days": &days, "q": &quote}, map[string]string{"days": "int"}, 10, time.Second)
	if err != nil || *rows[0][0] != "4" || *rows[0][1] != "it's" {
		t.Errorf("params: %v %v", rows, err)
	}
}

// TestExplainFromPostgres: a read is measured, with each step's share and a
// full scan that wants an index; a write is planned without running.
func TestExplainFromPostgres(t *testing.T) {
	cfg := pgConfig(t)
	ended := make(chan core.Progress, 8)
	m := core.NewManager(core.Options{SpoolDir: t.TempDir(), OnProgress: func(p core.Progress) {
		if p.State != core.StateRunning {
			ended <- p
		}
	}})
	t.Cleanup(func() { m.Shutdown(context.Background()) })
	ctx := context.Background()
	s, err := m.Connect(ctx, "postgres", cfg)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string) {
		t.Helper()
		if _, err := m.Run(s.ID, sql); err != nil {
			t.Fatal(err)
		}
		if p := <-ended; p.State != core.StateDone {
			t.Fatalf("%s: %s", sql, p.Error)
		}
	}
	exec("CREATE TABLE explain_t (id int PRIMARY KEY, status text, created_at timestamptz)")
	t.Cleanup(func() { exec("DROP TABLE explain_t") })
	exec("INSERT INTO explain_t SELECT g, CASE WHEN g % 100 = 0 THEN 'paid' ELSE 'open' END, now() - g * interval '1 minute' FROM generate_series(1, 30000) g")
	exec("ANALYZE explain_t")

	p, err := m.Explain(ctx, s.ID, "SELECT status, count(*) FROM explain_t t WHERE status = :st AND created_at > now() - interval '30 days' GROUP BY 1",
		map[string]*string{"st": ptr("paid")}, nil, true, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Analyzed || p.ExecutionMs <= 0 || p.RowsRead < 30000 || p.Slowest == "" {
		t.Errorf("plan %+v", p)
	}
	var sum float64
	var scan *driver.PlanNode
	var walk func(n *driver.PlanNode)
	walk = func(n *driver.PlanNode) {
		sum += n.Share
		if n.Op == "Seq Scan" {
			scan = n
		}
		for i := range n.Children {
			walk(&n.Children[i])
		}
	}
	walk(&p.Root)
	if sum < 0.99 || sum > 1.01 {
		t.Errorf("shares add to %v", sum)
	}
	if scan == nil || scan.Label != "Seq Scan on explain_t t" || !strings.Contains(scan.Detail, "30,000 rows read, 300 kept") {
		t.Errorf("scan %+v", scan)
	}
	if len(p.Findings) == 0 || p.Findings[0].Title != "Full table scan on explain_t" ||
		p.Findings[0].SQL != "CREATE INDEX CONCURRENTLY explain_t_status_created_at_idx\nON public.explain_t (status, created_at);" {
		t.Errorf("findings %+v", p.Findings)
	}

	w, err := m.Explain(ctx, s.ID, "DELETE FROM explain_t WHERE id = 1", nil, nil, true, 10*time.Second)
	if err != nil || w.Analyzed || w.NotRun == "" || w.Root.Op != "Delete" {
		t.Fatalf("write: %+v, %v", w, err)
	}
	_, rows, _, err := m.QueryReadOnly(ctx, s.ID, "SELECT count(*) FROM explain_t", nil, 1, time.Second)
	if err != nil || *rows[0][0] != "30000" {
		t.Errorf("rows after: %v %v", rows, err)
	}
	if _, err := m.Explain(ctx, s.ID, "EXPLAIN SELECT 1", nil, nil, true, time.Second); err == nil {
		t.Error("explained an EXPLAIN")
	}
}

func ptr(s string) *string { return &s }
