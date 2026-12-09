package postgres

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func TestCleanStatement(t *testing.T) {
	for in, want := range map[string]string{
		"CREATE INDEX ON t (a);;  \n":                  "CREATE INDEX ON t (a)",
		"-- why\nDROP INDEX x; -- done":                "DROP INDEX x",
		"COMMENT ON TABLE t IS 'a; b -- c'":            "COMMENT ON TABLE t IS 'a; b -- c'",
		"CREATE VIEW v AS SELECT $$;$$ /* ; */":        "CREATE VIEW v AS SELECT $$;$$",
		`ALTER TABLE "a;b" ADD COLUMN c int /* x */ ;`: `ALTER TABLE "a;b" ADD COLUMN c int`,
	} {
		got, err := cleanStatement(in)
		if err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := cleanStatement("DROP INDEX a; DROP INDEX b"); !errors.Is(err, driver.ErrManyStatements) {
		t.Errorf("two statements: %v", err)
	}
	if _, err := cleanStatement(" -- nothing\n ;"); !errors.Is(err, driver.ErrNotSchemaChange) {
		t.Errorf("empty: %v", err)
	}
}

func TestParseCreateIndex(t *testing.T) {
	ci, ok := parseCreateIndex(`CREATE INDEX ON public.orders (status, created_at DESC) WHERE status <> 'paid'`)
	if !ok || ci.name != "" || ci.table != "public.orders" || ci.concurrently || ci.rest != "WHERE status <> 'paid'" {
		t.Fatalf("%+v", ci)
	}
	if cols := ci.plainColumns(); strings.Join(cols, ",") != "status,created_at" {
		t.Errorf("columns %v", cols)
	}
	if got := ci.statement(true, "orders_status_created_at_idx"); got != `CREATE INDEX CONCURRENTLY orders_status_created_at_idx ON public.orders (status, created_at DESC) WHERE status <> 'paid'` {
		t.Errorf("statement %q", got)
	}
	if got := ci.hypothetical(); got != `CREATE INDEX ON public.orders (status, created_at DESC) WHERE status <> 'paid'` {
		t.Errorf("hypothetical %q", got)
	}

	ci, ok = parseCreateIndex("create unique index concurrently if not exists \"Odd\" on only t using btree (lower(email))")
	if !ok || !ci.unique || !ci.concurrently || !ci.ifNotExists || !ci.only || ci.name != "Odd" || ci.using != "btree" {
		t.Fatalf("%+v", ci)
	}
	if ci.plainColumns() != nil {
		t.Error("an expression is not a plain column")
	}
	if got := ci.statement(false, ""); got != `create unique index if not exists "Odd" on only t using btree (lower(email))` {
		t.Errorf("not concurrent %q", got)
	}
	if _, ok := parseCreateIndex("CREATE TABLE t (a int)"); ok {
		t.Error("CREATE TABLE is not an index")
	}
	if n := indexName("orders", []string{"status", "Created At"}); n != "orders_status_created_at_idx" {
		t.Errorf("name %q", n)
	}
	if n := indexName(strings.Repeat("x", 80), nil); len(n) != 63 {
		t.Errorf("long name %d", len(n))
	}
}

func TestChangeWords(t *testing.T) {
	if !widens("character varying(10)", "varchar(20)") || !widens("character varying(10)", "text") || widens("character varying(10)", "varchar(5)") || widens("integer", "bigint") {
		t.Error("widens")
	}
	if !concurrent("create index concurrently x on t (a)") || !concurrent("REINDEX (VERBOSE) INDEX CONCURRENTLY x") || concurrent("CREATE INDEX x ON t (a)") {
		t.Error("concurrent")
	}
	for n, want := range map[int64]string{1: "1 row", 812: "812 rows", 34_000: "34k rows", 1_234_567: "1.2M rows", 412_000_000: "412M rows"} {
		if got := rowWords(n); got != want {
			t.Errorf("%d: %q", n, got)
		}
	}
	if secondsWords(0.3) != "under a second" || secondsWords(40) != "about 40 s" || secondsWords(600) != "about 10 min" {
		t.Error("seconds")
	}
}

func TestReviewChange(t *testing.T) {
	if os.Getenv("RIDA_TEST_PG") != "1" {
		t.Skip("set RIDA_TEST_PG=1 to test against PostgreSQL")
	}
	c := open(t).(driver.ChangeConn)
	ctx := context.Background()
	s := "rida_change_test_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	exec := func(sql string) {
		t.Helper()
		collect(t, mustQuery(t, c, strings.ReplaceAll(sql, "S.", s+".")))
	}
	exec(`CREATE SCHEMA ` + s)
	t.Cleanup(func() { exec(`DROP SCHEMA ` + s + ` CASCADE`) })
	exec(`CREATE TABLE S.orders (id bigint PRIMARY KEY, status text NOT NULL, created_at timestamptz NOT NULL, note varchar(10))`)
	exec(`INSERT INTO S.orders SELECT g, CASE WHEN g % 10 = 0 THEN 'unpaid' ELSE 'paid' END, now() - g * interval '1 minute' FROM generate_series(1, 20000) g`)
	exec(`CREATE INDEX orders_status_idx ON S.orders (status)`)
	exec(`ANALYZE S.orders`)
	q := []driver.EffectQuery{
		{Label: "Unpaid orders", SQL: "SELECT id FROM " + s + ".orders WHERE status = 'unpaid' AND created_at > now() - interval '2 hours' ORDER BY created_at"},
		{Label: "Elsewhere", SQL: "SELECT 1 FROM pg_class"},
		{Label: "Broken", SQL: "SELECT nope FROM " + s + ".orders"},
	}

	stmt := "CREATE INDEX ON " + s + ".orders (status, created_at);"
	rv, err := c.ReviewChange(ctx, stmt, driver.ChangeOptions{Production: true, Queries: q})
	if err != nil {
		t.Fatal(err)
	}
	want := "CREATE INDEX CONCURRENTLY orders_status_created_at_idx ON " + s + ".orders (status, created_at)"
	if rv.Kind != driver.ChangeCreateIndex || rv.Statement != want || rv.InTransaction || len(rv.Edits) != 2 || rv.Blocked != "" {
		t.Fatalf("%+v", rv)
	}
	if rv.Summary != "Add an index to orders" || rv.Indexes != 2 || rv.IndexesAfter != 3 || rv.Schema != s {
		t.Errorf("%+v", rv)
	}
	if rv.Rollback != "DROP INDEX CONCURRENTLY IF EXISTS\n  "+s+".orders_status_created_at_idx;" {
		t.Errorf("rollback %q", rv.Rollback)
	}
	checks := map[string]string{}
	for _, ch := range rv.Checks {
		checks[ch.Name] = ch.Value
	}
	if checks["Lock taken"] != "Does not block reads or writes" || checks["Runs inside a transaction"] != "No, by design" || !strings.HasPrefix(checks["Disk needed"], "About ") || !strings.Contains(checks["Table size"], "20k rows") {
		t.Errorf("checks %v", checks)
	}
	// The old index on (status) becomes redundant.
	if !hasNote(rv, "An index becomes redundant") || !hasNote(rv, "If the build fails") {
		t.Errorf("notes %+v", rv.Notes)
	}
	// Only the query on the table that plans is compared; without hypopg,
	// a trial is offered off production only.
	if len(rv.Effects) != 1 || rv.Effects[0].Label != "Unpaid orders" || rv.Effects[0].Before <= 0 || rv.Effects[0].After != -1 || rv.CanTrial {
		t.Errorf("effects %+v can trial %v", rv.Effects, rv.CanTrial)
	}

	// Off production, a small table is built as written, and the trial
	// shows the cost after, then rolls the index back.
	rv, err = c.ReviewChange(ctx, stmt, driver.ChangeOptions{Queries: q, Trial: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rv.Statement, "CONCURRENTLY") || !rv.InTransaction || rv.EffectMethod != driver.EffectTrial {
		t.Fatalf("%+v", rv)
	}
	if e := rv.Effects[0]; e.After <= 0 || e.After >= e.Before {
		t.Errorf("the index should lower the cost: %+v", e)
	}
	if left := collect(t, mustQuery(t, c, "SELECT count(*) FROM pg_indexes WHERE schemaname = '"+s+"'")); left[0][0] != "2" {
		t.Errorf("the trial left an index: %v", left)
	}

	// Run it, then its rollback.
	if _, err := c.RunChange(ctx, want, time.Second); err != nil {
		t.Fatal(err)
	}
	rv, _ = c.ReviewChange(ctx, stmt, driver.ChangeOptions{})
	if rv.Index != "orders_status_created_at_idx1" {
		t.Errorf("a taken name gets a number: %q", rv.Index)
	}
	rv, _ = c.ReviewChange(ctx, "CREATE INDEX orders_status_created_at_idx ON "+s+".orders (status, created_at)", driver.ChangeOptions{})
	if !strings.Contains(rv.Blocked, "already") || !hasNote(rv, "It repeats an index") {
		t.Errorf("duplicate %+v", rv)
	}
	rv, err = c.ReviewChange(ctx, "drop index "+s+".orders_status_idx", driver.ChangeOptions{Production: true})
	if err != nil || rv.Kind != driver.ChangeDropIndex || rv.Statement != "DROP INDEX CONCURRENTLY "+s+".orders_status_idx" || !strings.HasPrefix(rv.Rollback, "CREATE INDEX CONCURRENTLY orders_status_idx\nON ") {
		t.Errorf("drop %+v %v", rv, err)
	}
	rv, _ = c.ReviewChange(ctx, "DROP INDEX "+s+".orders_pkey", driver.ChangeOptions{})
	if !strings.Contains(rv.Blocked, "primary key") {
		t.Errorf("pkey %q", rv.Blocked)
	}
	if _, err := c.RunChange(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+s+".orders_status_created_at_idx", time.Second); err != nil {
		t.Fatal(err)
	}

	// A failed concurrent unique build leaves an invalid index, named.
	bad := "CREATE UNIQUE INDEX CONCURRENTLY orders_status_key ON " + s + ".orders (status)"
	if _, err := c.RunChange(ctx, bad, time.Second); err == nil {
		t.Fatal("duplicates should fail the build")
	}
	if inv, err := c.LeftInvalid(ctx, bad); err != nil || inv != s+".orders_status_key" {
		t.Errorf("invalid %q %v", inv, err)
	}

	// ALTER TABLE: the lock, a rewrite and the undo.
	rv, err = c.ReviewChange(ctx, "ALTER TABLE "+s+".orders ADD COLUMN paid_at timestamptz, ALTER COLUMN note TYPE varchar(40)", driver.ChangeOptions{})
	if err != nil || rv.Kind != driver.ChangeAlterTable || rv.Summary != "Change orders: add the column paid_at, change note to varchar(40)" {
		t.Fatalf("alter %+v %v", rv, err)
	}
	if rv.Rollback != "ALTER TABLE "+s+".orders\n  ALTER COLUMN note TYPE character varying(10),\n  DROP COLUMN paid_at;" {
		t.Errorf("alter rollback %q", rv.Rollback)
	}
	rv, _ = c.ReviewChange(ctx, "ALTER TABLE "+s+".orders ALTER COLUMN status TYPE varchar(20)", driver.ChangeOptions{})
	if !hasNote(rv, "It rewrites the table") {
		t.Errorf("rewrite %+v", rv.Notes)
	}
	rv, _ = c.ReviewChange(ctx, "ALTER TABLE "+s+".orders ADD COLUMN must int NOT NULL", driver.ChangeOptions{})
	if !strings.Contains(rv.Blocked, "needs a DEFAULT") {
		t.Errorf("not null %q", rv.Blocked)
	}
	rv, _ = c.ReviewChange(ctx, "ALTER TABLE "+s+".orders DROP COLUMN note", driver.ChangeOptions{})
	if rv.Rollback != "" || !strings.Contains(rv.RollbackNote, "only a backup") {
		t.Errorf("drop column %+v", rv)
	}
	if _, err := c.RunChange(ctx, "ALTER TABLE "+s+".orders ADD COLUMN paid_at timestamptz", time.Second); err != nil {
		t.Fatal(err)
	}

	if _, err := c.ReviewChange(ctx, "SELECT 1", driver.ChangeOptions{}); !errors.Is(err, driver.ErrNotSchemaChange) {
		t.Errorf("select: %v", err)
	}
	if _, err := c.RunChange(ctx, "DELETE FROM "+s+".orders", time.Second); !errors.Is(err, driver.ErrNotSchemaChange) {
		t.Errorf("delete: %v", err)
	}
}

func hasNote(rv driver.ChangeReview, title string) bool {
	for _, n := range rv.Notes {
		if n.Title == title {
			return true
		}
	}
	return false
}
