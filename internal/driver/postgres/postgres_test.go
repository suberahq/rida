package postgres

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// Integration tests run against a real server when RIDA_TEST_PG=1, for
// example the compose database: `docker compose up -d --wait`. The
// RIDA_TEST_PG_* variables override the compose defaults.
func testConfig(t *testing.T) driver.ConnConfig {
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
		Host:     env("RIDA_TEST_PG_HOST", "localhost"),
		Port:     port,
		Database: env("RIDA_TEST_PG_DATABASE", "rida"),
		User:     env("RIDA_TEST_PG_USER", "rida"),
		Password: env("RIDA_TEST_PG_PASSWORD", "rida"),
		Options:  map[string]string{"sslmode": "disable"},
	}
}

func open(t *testing.T) driver.Conn {
	t.Helper()
	d, err := driver.Lookup(Name)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := d.Open(ctx, testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

// collect reads a whole stream as strings, with "NULL" for SQL NULL.
func collect(t *testing.T, s driver.RowStream) [][]string {
	t.Helper()
	defer s.Close()
	var out [][]string
	for s.Next() {
		var row []string
		for _, c := range s.Row() {
			if c == nil {
				row = append(row, "NULL")
			} else {
				row = append(row, string(c))
			}
		}
		out = append(out, row)
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestStreamsLargeResultThroughCursor(t *testing.T) {
	c := open(t)
	ctx := context.Background()
	const n = 1_000_000
	start := time.Now()
	s, err := c.Query(ctx, "SELECT g, md5(g::text) FROM generate_series(1, 1000000) AS g;")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.(*cursorStream); !ok {
		t.Fatalf("stream is %T, want a server-side cursor", s)
	}
	if !s.Next() {
		t.Fatalf("no first row: %v", s.Err())
	}
	first := time.Since(start)
	count := 1
	for s.Next() {
		count++
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if count != n {
		t.Fatalf("read %d rows, want %d", count, n)
	}
	if got := s.Result().Tag; got != "SELECT 1000000" {
		t.Fatalf("tag = %q", got)
	}
	t.Logf("first row after %v, %d rows after %v", first, n, time.Since(start))
	if first > time.Second {
		t.Errorf("first row took %v, want under 1s", first)
	}
	// The cursor's transaction has ended.
	if rows := collect(t, mustQuery(t, c, "SELECT 1")); len(rows) != 1 {
		t.Fatal("connection unusable after the stream")
	}
}

func mustQuery(t *testing.T, c driver.Conn, sql string) driver.RowStream {
	t.Helper()
	s, err := c.Query(context.Background(), sql)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return s
}

func TestCellsAreDisplayText(t *testing.T) {
	c := open(t)
	s := mustQuery(t, c, `SELECT NULL::int, ''::text, 42::int8, 1.50::numeric(4,2), true,
		'2024-02-29 12:34:56+00'::timestamptz AT TIME ZONE 'UTC', '{"a": [1, 2]}'::jsonb,
		ARRAY['x', NULL], '\xdeadbeef'::bytea, 'a6d5c8e0-6b0e-4b8a-9b5c-1f2e3d4c5b6a'::uuid`)
	cols := s.Columns()
	rows := collect(t, s)
	want := []string{"NULL", "", "42", "1.50", "t", "2024-02-29 12:34:56", `{"a": [1, 2]}`, "{x,NULL}", `\xdeadbeef`, "a6d5c8e0-6b0e-4b8a-9b5c-1f2e3d4c5b6a"}
	if len(rows) != 1 {
		t.Fatalf("got %d rows", len(rows))
	}
	for i, w := range want {
		if rows[0][i] != w {
			t.Errorf("col %d = %q, want %q", i, rows[0][i], w)
		}
	}
	if cols[2].Type != "int8" || cols[6].Type != "jsonb" {
		t.Errorf("column types = %+v", cols)
	}
}

func TestEmptyResultKeepsColumns(t *testing.T) {
	c := open(t)
	s := mustQuery(t, c, "SELECT 1 AS a, 'x' AS b WHERE false")
	if cols := s.Columns(); len(cols) != 2 || cols[1].Name != "b" {
		t.Fatalf("columns = %+v", cols)
	}
	if rows := collect(t, s); len(rows) != 0 {
		t.Fatalf("got %d rows", len(rows))
	}
}

func TestStatementsThatAreNotQueriesRunDirectly(t *testing.T) {
	c := open(t)
	for _, tc := range []struct{ sql, tag string }{
		{"CREATE TEMP TABLE t (id int)", "CREATE TABLE"},
		{"INSERT INTO t SELECT generate_series(1, 3)", "INSERT 0 3"},
		{"UPDATE t SET id = id + 1 WHERE id > 1", "UPDATE 2"},
		{"SET work_mem = '8MB'", "SET"},
	} {
		s := mustQuery(t, c, tc.sql)
		collect(t, s)
		if got := s.Result().Tag; got != tc.tag {
			t.Errorf("%s: tag = %q, want %q", tc.sql, got, tc.tag)
		}
	}
	// Several statements in one string run as typed.
	rows := collect(t, mustQuery(t, c, "SELECT count(*) FROM t; SELECT max(id) FROM t"))
	if len(rows) == 0 {
		t.Fatal("multi-statement query returned nothing")
	}
}

func TestQueryErrorLeavesConnectionUsable(t *testing.T) {
	c := open(t)
	if _, err := c.Query(context.Background(), "SELECT * FROM no_such_table"); err == nil {
		t.Fatal("expected an error")
	}
	if rows := collect(t, mustQuery(t, c, "SELECT 1")); len(rows) != 1 || rows[0][0] != "1" {
		t.Fatalf("rows = %v", rows)
	}
}

func TestUserTransactionIsRespected(t *testing.T) {
	c := open(t)
	collect(t, mustQuery(t, c, "CREATE TEMP TABLE tx_test (id int)"))
	collect(t, mustQuery(t, c, "BEGIN"))
	collect(t, mustQuery(t, c, "INSERT INTO tx_test VALUES (1)"))
	// A SELECT inside the user's transaction must not commit it.
	if rows := collect(t, mustQuery(t, c, "SELECT count(*) FROM tx_test")); rows[0][0] != "1" {
		t.Fatalf("count inside tx = %v", rows)
	}
	collect(t, mustQuery(t, c, "ROLLBACK"))
	if rows := collect(t, mustQuery(t, c, "SELECT count(*) FROM tx_test")); rows[0][0] != "0" {
		t.Fatalf("count after rollback = %v; the SELECT committed the user's transaction", rows)
	}
}

func TestCancelStopsTheServerQuery(t *testing.T) {
	c := open(t)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		s, err := c.Query(ctx, "SELECT pg_sleep(60)")
		if err == nil {
			for s.Next() {
			}
			err = s.Err()
			_ = s.Close()
		}
		errc <- err
	}()
	time.Sleep(300 * time.Millisecond)
	start := time.Now()
	cancel()
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("cancelled query returned no error")
		}
		t.Logf("cancel returned after %v: %v", time.Since(start), err)
		if d := time.Since(start); d > time.Second {
			t.Errorf("cancel took %v, want under 1s", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not return")
	}
	if c.IsClosed() {
		t.Fatal("connection was lost; the cancel request was not honoured")
	}
	if rows := collect(t, mustQuery(t, c, "SELECT 1")); len(rows) != 1 {
		t.Fatal("connection unusable after cancel")
	}
}

func TestQuoteIdent(t *testing.T) {
	d, _ := driver.Lookup(Name)
	if got := d.Dialect().QuoteIdent(`we"ird`); got != `"we""ird"` {
		t.Fatalf("QuoteIdent = %s", got)
	}
}

func TestSelectRows(t *testing.T) {
	d, _ := driver.Lookup(Name)
	for _, tc := range []struct {
		sel      driver.Select
		want     string
		wantArgs []any
	}{
		{driver.Select{Schema: "public", Name: "orders"}, `SELECT * FROM "public"."orders" LIMIT 1000`, nil},
		{driver.Select{Name: "orders"}, `SELECT * FROM "orders" LIMIT 1000`, nil},
		{driver.Select{Schema: `we"ird`, Name: "Mixed Case"}, `SELECT * FROM "we""ird"."Mixed Case" LIMIT 1000`, nil},
		{
			driver.Select{Schema: "public", Name: "order_items", OrderBy: []string{"order_id", "Line No"}},
			`SELECT * FROM "public"."order_items" ORDER BY "order_id", "Line No" LIMIT 1000`, nil,
		},
		{
			driver.Select{Name: "t", OrderBy: []string{"id"}, Filters: []driver.Filter{
				{Column: "status", Op: driver.OpEq, Value: "paid' OR true --"},
				{Column: `Total"`, Op: driver.OpGe, Value: "10"},
				{Column: "note", Op: driver.OpContains, Value: "50%"},
				{Column: "shipped_at", Op: driver.OpIsNull, Value: "ignored"},
				{Column: "email", Op: driver.OpNotNull},
			}},
			`SELECT * FROM "t" WHERE "status" = $1 AND "Total""" >= $2 AND strpos(lower("note"::text), lower($3::text)) > 0` +
				` AND "shipped_at" IS NULL AND "email" IS NOT NULL ORDER BY "id" LIMIT 1000`,
			[]any{"paid' OR true --", "10", "50%"},
		},
		{
			driver.Select{Name: "t", Columns: []string{"id", "Total"}, Sort: []driver.SortKey{{Column: "created_at", Desc: true}, {Column: "id"}},
				OrderBy: []string{"id"}},
			`SELECT "id", "Total" FROM "t" ORDER BY "created_at" DESC, "id" LIMIT 1000`, nil,
		},
		{
			driver.Select{Name: "t", Filters: []driver.Filter{
				{Column: "status", Op: driver.OpEq, Value: "paid"},
				{Column: "created_at", Op: driver.OpInLast, Value: "7 days"},
				{Column: "status", Op: driver.OpEq, Value: "refunded", Or: true},
			}},
			`SELECT * FROM "t" WHERE ("status" = $1 AND "created_at" > now() - $2::interval) OR "status" = $3 LIMIT 1000`,
			[]any{"paid", "7 days", "refunded"},
		},
	} {
		tc.sel.Limit = 1000
		got, args, err := d.Dialect().SelectRows(tc.sel)
		if err != nil || got != tc.want || fmt.Sprint(args) != fmt.Sprint(tc.wantArgs) {
			t.Errorf("SelectRows(%+v) =\n  %s %v %v\nwant\n  %s %v", tc.sel, got, args, err, tc.want, tc.wantArgs)
		}
	}
	for _, f := range []driver.Filter{{Column: "a", Op: "; DROP TABLE t"}, {Column: "", Op: driver.OpEq}} {
		if _, _, err := d.Dialect().SelectRows(driver.Select{Name: "t", Limit: 1, Filters: []driver.Filter{f}}); !errors.Is(err, driver.ErrBadFilter) {
			t.Errorf("SelectRows(filter %+v) = %v, want ErrBadFilter", f, err)
		}
	}
}

func TestReferences(t *testing.T) {
	c := open(t)
	schema := "rida_refs_test_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	exec := func(sql string) { collect(t, mustQuery(t, c, sql)) }
	exec(`CREATE SCHEMA ` + schema)
	t.Cleanup(func() { exec(`DROP SCHEMA ` + schema + ` CASCADE`) })
	exec(`CREATE TABLE ` + schema + `.users (id bigint PRIMARY KEY, manager_id bigint REFERENCES ` + schema + `.users (id))`)
	exec(`CREATE TABLE ` + schema + `.orders (id bigint, n int, created_by bigint REFERENCES ` + schema + `.users (id),
		approved_by bigint CONSTRAINT approver_fk REFERENCES ` + schema + `.users (id), PRIMARY KEY (id, n))`)
	exec(`CREATE TABLE ` + schema + `.lines (order_id bigint, order_n int, FOREIGN KEY (order_n, order_id) REFERENCES ` + schema + `.orders (n, id))`)
	exec(`CREATE TABLE ` + schema + `.events (user_id bigint REFERENCES ` + schema + `.users (id), at date) PARTITION BY RANGE (at)`)
	exec(`CREATE TABLE ` + schema + `.events_2026 PARTITION OF ` + schema + `.events FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`)

	objs, err := c.Objects(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	refsOf := func(name string) string {
		t.Helper()
		for _, o := range objs {
			if o.Schema == schema && o.Name == name {
				refs, err := c.References(context.Background(), o)
				if err != nil {
					t.Fatal(err)
				}
				var out []string
				for _, r := range refs {
					if r.Schema != schema {
						t.Errorf("reference from schema %s", r.Schema)
					}
					out = append(out, fmt.Sprintf("%s(%s)->(%s)", r.Table, strings.Join(r.Columns, ","), strings.Join(r.RefColumns, ",")))
				}
				return strings.Join(out, " ")
			}
		}
		t.Fatalf("%s not listed", name)
		return ""
	}
	// Two keys from orders, the self-reference, and the partitioned table
	// once, not once more for its partition.
	if got, want := refsOf("users"), "events(user_id)->(id) orders(approved_by)->(id) orders(created_by)->(id) users(manager_id)->(id)"; got != want {
		t.Errorf("references to users:\n got %s\nwant %s", got, want)
	}
	if got, want := refsOf("orders"), "lines(order_n,order_id)->(n,id)"; got != want {
		t.Errorf("references to orders: got %s, want %s", got, want)
	}
	if got := refsOf("lines"); got != "" {
		t.Errorf("references to lines = %s, want none", got)
	}
}

func TestCountRows(t *testing.T) {
	c := open(t)
	schema := "rida_count_test_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	exec := func(sql string) { collect(t, mustQuery(t, c, sql)) }
	exec(`CREATE SCHEMA ` + schema)
	t.Cleanup(func() { exec(`DROP SCHEMA ` + schema + ` CASCADE`) })
	exec(`CREATE TABLE ` + schema + `.items (order_id bigint, n int)`)
	exec(`INSERT INTO ` + schema + `.items SELECT g % 3, g FROM generate_series(1, 30) g`)
	exec(`CREATE VIEW ` + schema + `.slow AS SELECT 1 AS x FROM pg_sleep(2)`)
	sel := func(name string, filters ...driver.Filter) driver.Select {
		return driver.Select{Schema: schema, Name: name, Filters: filters, OrderBy: []string{"n"}, Limit: 5}
	}
	eq := func(col, v string) driver.Filter { return driver.Filter{Column: col, Op: driver.OpEq, Value: v} }
	start := time.Now()
	got, err := c.CountRows(context.Background(), []driver.Select{
		sel("items", eq("order_id", "1")), // 10 rows; Select's limit is ignored
		sel("items"),                      // 30, above max: max+1
		sel("items", eq("order_id", "7")), // none
		sel("slow"),                       // runs out of time
		sel("items", eq("order_id", "x")), // a bad value
		sel("missing"),                    // no such table
	}, 20)
	if err != nil {
		t.Fatal(err)
	}
	if want := []int64{10, 21, 0, -1, -1, -1}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("counts = %v, want %v", got, want)
	}
	if d := time.Since(start); d > 1900*time.Millisecond {
		t.Errorf("counts took %v; the slow one should stop at about 1s", d)
	}
	// The connection is idle and usable afterwards.
	if rows := collect(t, mustQuery(t, c, "SELECT 1")); len(rows) != 1 {
		t.Errorf("SELECT 1 after counts = %v", rows)
	}
	exec(`BEGIN`)
	if _, err := c.CountRows(context.Background(), []driver.Select{sel("items")}, 5); !errors.Is(err, driver.ErrInTransaction) {
		t.Errorf("CountRows in a transaction = %v, want ErrInTransaction", err)
	}
	exec(`ROLLBACK`)
}

// TestFilters runs filters against real column types: the values are text,
// and the server must read them as the column's type.
func TestFilters(t *testing.T) {
	c := open(t)
	d, _ := driver.Lookup(Name)
	schema := "rida_filters_test_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	exec := func(sql string) { collect(t, mustQuery(t, c, sql)) }
	exec(`CREATE SCHEMA ` + schema)
	t.Cleanup(func() { exec(`DROP SCHEMA ` + schema + ` CASCADE`) })
	exec(`CREATE TABLE ` + schema + `.t (id bigint PRIMARY KEY, total numeric(12,2), paid boolean, at timestamptz, note text, tags text[])`)
	exec(`INSERT INTO ` + schema + `.t VALUES
		(1, 9.50, true, '2026-12-01 10:00+00', 'first 50% off', '{a,b}'),
		(2, 10.00, false, '2026-12-05 10:00+00', 'Second', '{c}'),
		(9, 100.00, NULL, NULL, NULL, NULL),
		(10, 5.00, true, '2026-12-07 10:00+00', 'fifty', '{}')`)
	ids := func(filters ...driver.Filter) string {
		t.Helper()
		sql, args, err := d.Dialect().SelectRows(driver.Select{Schema: schema, Name: "t", Filters: filters, OrderBy: []string{"id"}, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		s, err := c.Query(context.Background(), sql, args...)
		if err != nil {
			t.Fatalf("%+v: %v", filters, err)
		}
		var out []string
		for _, row := range collect(t, s) {
			out = append(out, row[0])
		}
		return strings.Join(out, ",")
	}
	f := func(col string, op driver.FilterOp, v string) driver.Filter {
		return driver.Filter{Column: col, Op: op, Value: v}
	}
	for _, tc := range []struct {
		filters []driver.Filter
		want    string
	}{
		{[]driver.Filter{f("id", driver.OpGt, "2")}, "9,10"}, // numeric, not text, order: "10" > "2"
		{[]driver.Filter{f("id", driver.OpEq, "10")}, "10"},
		{[]driver.Filter{f("total", driver.OpGe, "10")}, "2,9"},
		{[]driver.Filter{f("paid", driver.OpEq, "true")}, "1,10"},
		{[]driver.Filter{f("paid", driver.OpNe, "true")}, "2"}, // NULL is neither
		{[]driver.Filter{f("at", driver.OpLt, "2026-12-06")}, "1,2"},
		{[]driver.Filter{f("note", driver.OpContains, "50%")}, "1"}, // % is literal
		{[]driver.Filter{f("note", driver.OpContains, "SECOND")}, "2"},
		{[]driver.Filter{f("id", driver.OpContains, "1")}, "1,10"}, // any type, as text
		{[]driver.Filter{f("tags", driver.OpEq, "{c}")}, "2"},
		{[]driver.Filter{f("note", driver.OpIsNull, "")}, "9"},
		{[]driver.Filter{f("at", driver.OpInLast, "100 years")}, "1,2,10"},
		{[]driver.Filter{f("id", driver.OpEq, "1"), {Column: "paid", Op: driver.OpEq, Value: "false", Or: true}}, "1,2"},
		{[]driver.Filter{f("paid", driver.OpEq, "true"), f("total", driver.OpLt, "6"), {Column: "id", Op: driver.OpEq, Value: "9", Or: true}}, "9,10"},
		{[]driver.Filter{f("at", driver.OpNotNull, ""), f("total", driver.OpLt, "10")}, "1,10"},
		{[]driver.Filter{f("note", driver.OpEq, "x' OR '1'='1")}, ""}, // a value, never SQL
	} {
		if got := ids(tc.filters...); got != tc.want {
			t.Errorf("filters %+v: ids %q, want %q", tc.filters, got, tc.want)
		}
	}
	// A value the column's type cannot read is the server's error.
	sql, args, _ := d.Dialect().SelectRows(driver.Select{Schema: schema, Name: "t", Filters: []driver.Filter{f("id", driver.OpEq, "abc")}, Limit: 1})
	if s, err := c.Query(context.Background(), sql, args...); err == nil {
		for s.Next() {
		}
		err = s.Err()
		s.Close()
		if err == nil || !strings.Contains(err.Error(), "bigint") {
			t.Errorf("id = 'abc': err = %v, want invalid input for bigint", err)
		}
	} else if !strings.Contains(err.Error(), "bigint") {
		t.Errorf("id = 'abc': err = %v, want invalid input for bigint", err)
	}
}

func TestColumns(t *testing.T) {
	c := open(t)
	schema := "rida_columns_test_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	exec := func(sql string) { collect(t, mustQuery(t, c, sql)) }
	exec(`CREATE SCHEMA ` + schema)
	t.Cleanup(func() { exec(`DROP SCHEMA ` + schema + ` CASCADE`) })
	exec(`CREATE TABLE ` + schema + `.customers (id bigint PRIMARY KEY, email text NOT NULL)`)
	exec(`CREATE TABLE ` + schema + `.orders (
		id bigint PRIMARY KEY,
		gone int,
		customer_id bigint NOT NULL REFERENCES ` + schema + `.customers (id),
		total numeric(12,2),
		tags text[],
		created_at timestamptz)`)
	exec(`ALTER TABLE ` + schema + `.orders DROP COLUMN gone`)
	exec(`CREATE TABLE ` + schema + `.lines (order_id bigint, n int, PRIMARY KEY (order_id, n))`)
	exec(`CREATE TABLE ` + schema + `.notes (order_id bigint, n int, body text,
		FOREIGN KEY (order_id, n) REFERENCES ` + schema + `.lines (order_id, n))`)
	exec(`CREATE VIEW ` + schema + `.v AS SELECT id, total FROM ` + schema + `.orders`)

	objs, err := c.Objects(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	find := func(name string) driver.Object {
		for _, o := range objs {
			if o.Schema == schema && o.Name == name {
				return o
			}
		}
		t.Fatalf("%s not listed", name)
		return driver.Object{}
	}
	cols := func(name string) []driver.TableColumn {
		got, err := c.Columns(context.Background(), find(name))
		if err != nil {
			t.Fatalf("Columns(%s): %v", name, err)
		}
		return got
	}
	ref := func(table, col string) *driver.ColumnRef {
		return &driver.ColumnRef{Schema: schema, Table: table, Column: col}
	}
	check := func(name string, got, want []driver.TableColumn) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: %d columns %+v, want %+v", name, len(got), got, want)
		}
		for i := range want {
			g, w := got[i], want[i]
			if g.Name != w.Name || g.Type != w.Type || g.NotNull != w.NotNull || g.PrimaryKey != w.PrimaryKey ||
				(g.References == nil) != (w.References == nil) || (g.References != nil && *g.References != *w.References) {
				t.Errorf("%s column %d = %+v (ref %+v), want %+v (ref %+v)", name, i, g, g.References, w, w.References)
			}
		}
	}
	check("orders", cols("orders"), []driver.TableColumn{
		{Name: "id", Type: "int8", NotNull: true, PrimaryKey: true},
		{Name: "customer_id", Type: "int8", NotNull: true, References: ref("customers", "id")},
		{Name: "total", Type: "numeric(12,2)"},
		{Name: "tags", Type: "text[]"},
		{Name: "created_at", Type: "timestamptz"},
	})
	check("notes", cols("notes"), []driver.TableColumn{
		{Name: "order_id", Type: "int8", References: ref("lines", "order_id")},
		{Name: "n", Type: "int4", References: ref("lines", "n")},
		{Name: "body", Type: "text"},
	})
	check("v", cols("v"), []driver.TableColumn{{Name: "id", Type: "int8"}, {Name: "total", Type: "numeric(12,2)"}})

	// Rows come back in primary key order.
	exec(`INSERT INTO ` + schema + `.customers VALUES (3, 'c'), (1, 'a'), (2, 'b')`)
	d, _ := driver.Lookup(Name)
	sql, _, _ := d.Dialect().SelectRows(driver.Select{Schema: schema, Name: "customers", OrderBy: []string{"id"}, Limit: 10})
	rows := collect(t, mustQuery(t, c, sql))
	if len(rows) != 3 || rows[0][0] != "1" || rows[2][0] != "3" {
		t.Errorf("ordered rows = %v", rows)
	}
	if _, err := c.Columns(context.Background(), driver.Object{Kind: driver.KindFunction, Ref: "1"}); !errors.Is(err, driver.ErrNoColumns) {
		t.Errorf("Columns(function) = %v, want ErrNoColumns", err)
	}
}

func TestObjects(t *testing.T) {
	c := open(t)
	// A schema of our own, so the test does not depend on what else is in
	// the database.
	schema := "rida_objects_test_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	exec := func(sql string) { collect(t, mustQuery(t, c, sql)) }
	exec(`CREATE SCHEMA ` + schema)
	t.Cleanup(func() { exec(`DROP SCHEMA ` + schema + ` CASCADE`) })
	exec(`CREATE TABLE ` + schema + `.orders (id int)`)
	exec(`INSERT INTO ` + schema + `.orders SELECT generate_series(1, 500)`)
	exec(`ANALYZE ` + schema + `.orders`)
	exec(`CREATE TABLE ` + schema + `.never_analyzed (id int)`)
	exec(`CREATE VIEW ` + schema + `.open_orders AS SELECT * FROM ` + schema + `.orders`)
	exec(`CREATE MATERIALIZED VIEW ` + schema + `.daily AS SELECT 1 AS n`)
	exec(`CREATE TABLE ` + schema + `.events (at date) PARTITION BY RANGE (at)`)
	exec(`CREATE TABLE ` + schema + `.events_2026 PARTITION OF ` + schema + `.events FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`)
	exec(`CREATE FUNCTION ` + schema + `.order_total(id bigint) RETURNS numeric LANGUAGE sql AS 'SELECT 1'`)
	exec(`CREATE FUNCTION ` + schema + `.order_total(id bigint, currency text) RETURNS numeric LANGUAGE sql AS 'SELECT 2'`)
	exec(`CREATE PROCEDURE ` + schema + `.archive(days int) LANGUAGE plpgsql AS $$ BEGIN END $$`)
	exec(`CREATE AGGREGATE ` + schema + `.total_of(numeric) (SFUNC = numeric_add, STYPE = numeric)`)
	// Functions an extension installs are not listed. Skip that part if the
	// extension is missing or already installed elsewhere.
	extension := false
	if s, err := c.Query(context.Background(), `CREATE EXTENSION pg_trgm SCHEMA `+schema); err == nil {
		s.Close()
		extension = s.Err() == nil
	}

	objs, err := c.Objects(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	type key struct{ name, signature string }
	got := map[key]driver.Object{}
	for _, o := range objs {
		if o.Schema == "pg_catalog" || o.Schema == "information_schema" {
			t.Errorf("catalog object listed: %s.%s", o.Schema, o.Name)
		}
		if o.Ref == "" {
			t.Errorf("%s.%s has no Ref", o.Schema, o.Name)
		}
		if o.Schema == schema {
			o.Ref = "" // OIDs differ between runs
			got[key{o.Name, o.Signature}] = o
		}
	}
	obj := func(name string, kind driver.ObjectKind, rows int64, sig, lang string) driver.Object {
		return driver.Object{Schema: schema, Name: name, Kind: kind, RowEstimate: rows, Signature: sig, Language: lang}
	}
	want := []driver.Object{
		obj("daily", driver.KindMaterializedView, -1, "", ""),
		obj("events", driver.KindTable, -1, "", ""),
		obj("open_orders", driver.KindView, -1, "", ""),
		obj("orders", driver.KindTable, 500, "", ""),
		obj("order_total", driver.KindFunction, -1, "bigint", "sql"),
		obj("order_total", driver.KindFunction, -1, "bigint, text", "sql"),
		obj("archive", driver.KindProcedure, -1, "integer", "plpgsql"),
	}
	// never_analyzed has no statistics: -1 on PostgreSQL 14+, 0 before.
	if o, ok := got[key{"never_analyzed", ""}]; !ok || o.RowEstimate > 0 {
		t.Errorf("never_analyzed = %+v, want it listed with no estimate", o)
	}
	delete(got, key{"never_analyzed", ""})
	for _, w := range want {
		if g := got[key{w.Name, w.Signature}]; g != w {
			t.Errorf("%s(%s) = %+v, want %+v", w.Name, w.Signature, g, w)
		}
	}
	if len(got) != len(want) {
		t.Errorf("objects in %s: %+v\nwant only %+v (no partitions, aggregates or extension functions; extension installed: %v)",
			schema, got, want, extension)
	}
	// Sorted by schema, then name.
	for i := 1; i < len(objs); i++ {
		a, b := objs[i-1], objs[i]
		if a.Schema > b.Schema || (a.Schema == b.Schema && a.Name > b.Name) {
			t.Errorf("not sorted: %s.%s before %s.%s", a.Schema, a.Name, b.Schema, b.Name)
		}
	}
}

func TestDefinition(t *testing.T) {
	c := open(t)
	collect(t, mustQuery(t, c, `CREATE FUNCTION pg_temp.answer() RETURNS int LANGUAGE sql AS 'SELECT 42'`))
	// pg_temp objects are not listed, so find the function directly.
	s := mustQuery(t, c, `SELECT 'pg_temp.answer()'::regprocedure::oid::text`)
	ref := collect(t, s)[0][0]
	def, err := c.Definition(context.Background(), driver.Object{Name: "answer", Kind: driver.KindFunction, Ref: ref})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(def, "CREATE OR REPLACE FUNCTION") || !strings.Contains(def, "SELECT 42") {
		t.Errorf("definition = %q", def)
	}
	if _, err := c.Definition(context.Background(), driver.Object{Kind: driver.KindTable, Ref: ref}); !errors.Is(err, driver.ErrNoDefinition) {
		t.Errorf("Definition(table) = %v, want ErrNoDefinition", err)
	}
	if _, err := c.Definition(context.Background(), driver.Object{Kind: driver.KindFunction, Ref: "1"}); err == nil {
		t.Error("Definition of a missing function succeeded")
	}
}

func TestSelectRowsRuns(t *testing.T) {
	c := open(t)
	collect(t, mustQuery(t, c, `CREATE TEMP TABLE "Browse Me" AS SELECT generate_series(1, 10) AS n`))
	d, _ := driver.Lookup(Name)
	sql, _, _ := d.Dialect().SelectRows(driver.Select{Name: "Browse Me", Limit: 3})
	rows := collect(t, mustQuery(t, c, sql))
	if len(rows) != 3 {
		t.Fatalf("got %d rows, want the limit of 3", len(rows))
	}
	// Chosen columns, sorted on the server.
	collect(t, mustQuery(t, c, `ALTER TABLE "Browse Me" ADD COLUMN "Half" int GENERATED ALWAYS AS (n / 2) STORED`))
	sql, _, _ = d.Dialect().SelectRows(driver.Select{Name: "Browse Me", Columns: []string{"Half", "n"},
		Sort: []driver.SortKey{{Column: "Half", Desc: true}}, OrderBy: []string{"n"}, Limit: 3})
	if got := fmt.Sprint(collect(t, mustQuery(t, c, sql))); got != "[[5 10] [4 8] [4 9]]" {
		t.Errorf("sorted = %s", got)
	}
}
