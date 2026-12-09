package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func TestBind(t *testing.T) {
	q, err := bind("SELECT ?, '?', `a?`, \"b?\" -- ?\n, ? /* ? */, ?", []any{"it's \\ fine", nil, 3.5})
	if err != nil {
		t.Fatal(err)
	}
	want := "SELECT 'it\\'s \\\\ fine', '?', `a?`, \"b?\" -- ?\n, NULL /* ? */, 3.5"
	if q != want {
		t.Errorf("got  %q\nwant %q", q, want)
	}
	if _, err := bind("SELECT ?", []any{1, 2}); err == nil {
		t.Error("two values for one mark")
	}
	if _, err := bind("SELECT ?, ?", []any{1}); err == nil {
		t.Error("one value for two marks")
	}
	if _, err := bind("SELECT ?", []any{struct{}{}}); err == nil {
		t.Error("bound a struct")
	}
}

func TestUnescapeAndErrors(t *testing.T) {
	if got := string(unescape([]byte(`a\tb\nc\\d\'e`))); got != "a\tb\nc\\d'e" {
		t.Errorf("unescape %q", got)
	}
	err := parseError([]byte("Code: 62. DB::Exception: Syntax error: failed at position 1 (SELEC). (SYNTAX_ERROR) (version 25.8.1.1 (official build))\n"))
	var e *Error
	if !errors.As(err, &e) || e.Code != 62 || e.Name != "SYNTAX_ERROR" || e.Message != "Syntax error: failed at position 1 (SELEC)" {
		t.Errorf("%#v", err)
	}
	if got := enumValues("Enum8('a' = 1, 'it\\'s' = 2, 'b,c' = -3)"); !slices.Equal(got, []string{"a", "it's", "b,c"}) {
		t.Errorf("enum %q", got)
	}
	if got := keyColumns("customer_id, toDate(at, 'UTC'), id"); len(got) != 3 || got[1] != "toDate(at, 'UTC')" {
		t.Errorf("key %q", got)
	}
	if !reads("SELECT id FROM rida.events WHERE x", "rida", "events") || reads("SELECT id FROM rida.events_old", "rida", "events") ||
		reads("SELECT count() AS events FROM rida.other", "rida", "events") || reads("SELECT 1 FROM other.events", "rida", "events") {
		t.Error("reads")
	}
}

// fake is a server that answers as ClickHouse does, enough to open.
func fake(t *testing.T, tlsOn bool) (*httptest.Server, driver.ConnConfig) {
	t.Helper()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-ClickHouse-Key") != "secret" {
			w.Header().Set("X-ClickHouse-Exception-Code", "516")
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, "Code: 516. DB::Exception: rida: Authentication failed: password is incorrect, or there is no user with such name. (AUTHENTICATION_FAILED) (version 25.8.1.1)\n")
			return
		}
		w.Header().Set("X-ClickHouse-Query-Id", r.URL.Query().Get("query_id"))
		w.Header().Set("X-ClickHouse-Format", tsv)
		fmt.Fprint(w, "version()\tcurrentDatabase()\nString\tString\n25.8.1.1\tdefault\n")
	})
	var srv *httptest.Server
	if tlsOn {
		srv = httptest.NewTLSServer(h)
	} else {
		srv = httptest.NewServer(h)
	}
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	return srv, driver.ConnConfig{Host: u.Hostname(), Port: port, User: "rida", Password: "secret"}
}

func TestOpenTLS(t *testing.T) {
	ctx := context.Background()
	_, cfg := fake(t, true)
	c, err := chDriver{}.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if cc := c.(*chConn); cc.scheme != "https" || cc.ServerVersion() != "25.8.1.1" || cc.database != "default" {
		t.Errorf("%s %s %s", cc.scheme, cc.ServerVersion(), cc.database)
	}
	c.Close(ctx)

	// A plain port is used plainly when TLS is only preferred.
	_, plain := fake(t, false)
	c, err = chDriver{}.Open(ctx, plain)
	if err != nil {
		t.Fatal(err)
	}
	if c.(*chConn).scheme != "http" {
		t.Error("did not fall back to plain HTTP")
	}
	c.Close(ctx)
	plain.TLS = driver.TLSRequire
	if _, err := (chDriver{}).Open(ctx, plain); err == nil {
		t.Error("TLS required, and a plain port accepted")
	}

	// The probe's TLS step.
	nc, err := net.Dial("tcp", net.JoinHostPort(plain.Host, strconv.Itoa(plain.Port)))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	if _, err := (chDriver{}).StartTLS(ctx, nc, plain); !errors.Is(err, driver.ErrTLSNotOffered) {
		t.Errorf("plain port: %v", err)
	}

	bad := cfg
	bad.Password = "wrong"
	_, err = chDriver{}.Open(ctx, bad)
	if a, ok := (chDriver{}).ExplainLogin(err, bad); !ok || a.Title != "Wrong password for rida" {
		t.Errorf("wrong password: %v → %+v", err, a)
	}
	native := cfg
	native.Port = 9000
	_, err = chDriver{}.Open(ctx, native)
	if a, ok := (chDriver{}).ExplainLogin(err, native); !ok || a.Title != "This is ClickHouse's native port" {
		t.Errorf("native port: %v → %+v", err, a)
	}
}

// Integration tests run against a real server when RIDA_TEST_CLICKHOUSE=1,
// for example the compose one: `make db-clickhouse-up`. Each test makes a
// database of its own and drops it after.
func testConfig(t *testing.T) driver.ConnConfig {
	t.Helper()
	if os.Getenv("RIDA_TEST_CLICKHOUSE") != "1" {
		t.Skip("set RIDA_TEST_CLICKHOUSE=1 to run against ClickHouse")
	}
	env := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return def
	}
	port, _ := strconv.Atoi(env("RIDA_TEST_CLICKHOUSE_PORT", "8123"))
	return driver.ConnConfig{
		Host:     env("RIDA_TEST_CLICKHOUSE_HOST", "127.0.0.1"),
		Port:     port,
		User:     env("RIDA_TEST_CLICKHOUSE_USER", "rida"),
		Password: env("RIDA_TEST_CLICKHOUSE_PASSWORD", "rida"),
	}
}

func shop(t *testing.T) (*chConn, string) {
	t.Helper()
	cfg := testConfig(t)
	ctx := context.Background()
	admin, err := chDriver{}.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	a := admin.(*chConn)
	db := fmt.Sprintf("rida_test_%d", time.Now().UnixNano())
	all(t, a, "CREATE DATABASE "+db)
	t.Cleanup(func() {
		st, err := a.Query(context.Background(), "DROP DATABASE "+db+" SYNC")
		if err == nil {
			st.Close()
		}
		_ = a.Close(context.Background())
	})
	cfg.Database = db
	c, err := chDriver{}.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	cc := c.(*chConn)
	for _, q := range []string{
		`CREATE TABLE customers (id UInt32, name Nullable(String), plan Enum8('free' = 1, 'it''s pro' = 2) DEFAULT 'free')
			ENGINE = MergeTree ORDER BY id`,
		`CREATE TABLE events (
			id UInt64, customer_id UInt32, kind LowCardinality(String), amount Decimal(12, 2),
			tags Array(String), at DateTime DEFAULT now(), day Date MATERIALIZED toDate(at),
			INDEX kind_set kind TYPE set(8) GRANULARITY 1,
			CONSTRAINT positive CHECK amount >= 0)
			ENGINE = MergeTree ORDER BY (customer_id, at)`,
		`CREATE TABLE totals (customer_id UInt32, amount Decimal(18, 2)) ENGINE = SummingMergeTree ORDER BY customer_id`,
		`CREATE MATERIALIZED VIEW totals_mv TO totals AS SELECT customer_id, sum(amount) AS amount FROM events GROUP BY customer_id`,
		`CREATE VIEW orders AS SELECT id, amount FROM events WHERE kind = 'order'`,
		`INSERT INTO customers (id, name) VALUES (1, 'Ann'), (2, NULL), (3, '50% off\ttab')`,
		`INSERT INTO events (id, customer_id, kind, amount, tags, at) VALUES
			(1, 1, 'order', 12.5, ['a', 'b'], now() - INTERVAL 1 DAY),
			(2, 1, 'view', 0, [], now() - INTERVAL 3 DAY),
			(3, 2, 'order', 7, ['c'], now() - INTERVAL 40 DAY)`,
	} {
		all(t, cc, q)
	}
	return cc, db
}

func all(t *testing.T, c *chConn, q string, args ...any) ([][]string, driver.Result) {
	t.Helper()
	st, err := c.Query(context.Background(), q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer st.Close()
	var out [][]string
	for st.Next() {
		var row []string
		for _, v := range st.Row() {
			if v == nil {
				row = append(row, "NULL")
			} else {
				row = append(row, string(v))
			}
		}
		out = append(out, row)
	}
	if err := st.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return out, st.Result()
}

func TestQueryValues(t *testing.T) {
	c, _ := shop(t)
	got, _ := all(t, c, "SELECT id, name, plan FROM customers ORDER BY id")
	if !slices.Equal(got[0], []string{"1", "Ann", "free"}) || got[1][1] != "NULL" || got[2][1] != "50% off\ttab" {
		t.Errorf("rows %q", got)
	}
	got, _ = all(t, c, "SELECT tags, amount FROM events WHERE id = ?", 1)
	if !slices.Equal(got[0], []string{"['a','b']", "12.50"}) {
		t.Errorf("bound %q", got)
	}
	st, err := c.Query(context.Background(), "SELECT id FROM events ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	if cols := st.Columns(); cols[0].Name != "id" || cols[0].Type != "UInt64" {
		t.Errorf("columns %+v", cols)
	}
	st.Close()
	_, res := all(t, c, "INSERT INTO customers (id, name) SELECT number + 10, 'x' FROM numbers(4)")
	if res.Tag != "INSERT 4" || res.RowsAffected != 4 {
		t.Errorf("insert %+v", res)
	}
	// A statement's own FORMAT comes back as lines.
	got, _ = all(t, c, "SELECT id FROM customers WHERE id < 3 ORDER BY id FORMAT JSONEachRow")
	if len(got) != 2 || got[0][0] != `{"id":1}` {
		t.Errorf("format %q", got)
	}
	// An error after rows have begun is the statement's error.
	st, err = c.Query(context.Background(), "SELECT number, throwIf(number = 3, 'boom') FROM numbers(10) SETTINGS max_block_size = 1")
	if err == nil {
		for st.Next() {
		}
		err = st.Err()
		st.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("error mid-stream: %v", err)
	}
	if _, err := c.Query(context.Background(), "SELEC 1"); codeOf(err) != 62 {
		t.Errorf("syntax error: %v", err)
	}
}

func TestSessionAndCancel(t *testing.T) {
	c, _ := shop(t)
	ctx := context.Background()
	all(t, c, "SET max_threads = 3")
	cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	st, err := c.Query(cctx, "SELECT sleepEachRow(1) FROM numbers(20) SETTINGS max_block_size = 1, function_sleep_max_microseconds_per_block = 0")
	if err == nil {
		for st.Next() {
		}
		err = st.Err()
		st.Close()
	}
	if took := time.Since(start); took > 6*time.Second {
		t.Fatalf("cancelling took %s", took)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("cancelled: %v", err)
	}
	// The session, and what it set, stay.
	got, _ := all(t, c, "SELECT getSetting('max_threads')")
	if c.IsClosed() || got[0][0] != "3" {
		t.Errorf("session lost: %v", got)
	}
	// Closing a stream early stops the statement, and the session goes on.
	st, err = c.Query(ctx, "SELECT number FROM numbers(100000000)")
	if err != nil {
		t.Fatal(err)
	}
	st.Next()
	start = time.Now()
	st.Close()
	got, _ = all(t, c, "SELECT 1")
	if got[0][0] != "1" || time.Since(start) > 6*time.Second {
		t.Errorf("after closing early: %v in %s", got, time.Since(start))
	}
}

func TestReadOnly(t *testing.T) {
	c, _ := shop(t)
	ctx := context.Background()
	cols, rows, truncated, err := c.QueryReadOnly(ctx, "SELECT id FROM customers ORDER BY id", nil, 2, time.Second)
	if err != nil || len(cols) != 1 || len(rows) != 2 || !truncated {
		t.Fatalf("read: %v %v %v %v", cols, rows, truncated, err)
	}
	for _, q := range []string{
		"INSERT INTO customers (id) VALUES (99)",
		"CREATE TABLE sneaky (a UInt8) ENGINE = Memory",
		"SELECT 1 SETTINGS readonly = 0",
		"SELECT * FROM customers SETTINGS readonly = 0",
		"ALTER TABLE customers DELETE WHERE 1",
	} {
		if _, _, _, err := c.QueryReadOnly(ctx, q, nil, 10, time.Second); err == nil {
			t.Errorf("%s ran read-only", q)
		}
	}
	// A session set read-only refuses writes, even one that tries to turn
	// it off, until it is set back.
	_ = c.SetReadOnly(ctx, true)
	for _, q := range []string{"INSERT INTO customers (id) VALUES (98)", "INSERT INTO customers (id) SETTINGS readonly = 0 VALUES (97)", "SET readonly = 0"} {
		if st, err := c.Query(ctx, q); err == nil {
			for st.Next() {
			}
			err = st.Err()
			st.Close()
			if err == nil {
				t.Errorf("%s ran in a read-only session", q)
			}
		}
	}
	all(t, c, "SET max_threads = 2")
	_ = c.SetReadOnly(ctx, false)
	all(t, c, "INSERT INTO customers (id) VALUES (96)")
	got, _ := all(t, c, "SELECT count() FROM customers WHERE id IN (96, 97, 98, 99)")
	if got[0][0] != "1" {
		t.Errorf("read-only wrote: %v", got)
	}
}

func TestCatalog(t *testing.T) {
	c, db := shop(t)
	ctx := context.Background()
	objs, err := c.Objects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]driver.ObjectKind{}
	for _, o := range objs {
		if o.Schema == db {
			kinds[o.Name] = o.Kind
		}
		if o.Schema == "system" {
			t.Errorf("listed the server's own %s", o.Name)
		}
	}
	if kinds["events"] != driver.KindTable || kinds["orders"] != driver.KindView || kinds["totals_mv"] != driver.KindMaterializedView {
		t.Errorf("kinds %v", kinds)
	}
	cols, err := c.Columns(ctx, driver.Object{Schema: db, Name: "customers"})
	if err != nil || !cols[0].PrimaryKey || !cols[0].NotNull || cols[1].NotNull {
		t.Errorf("columns %+v %v", cols, err)
	}
	info, err := c.Schema(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Tables) != 3 {
		t.Errorf("schema has %d tables", len(info.Tables))
	}
	for _, ti := range info.Tables {
		if ti.Object.Name == "events" {
			if !strings.Contains(ti.DDL, "CREATE TABLE") || len(ti.Indexes) != 2 || !ti.Indexes[0].Primary || ti.Stats.LiveRows != 3 {
				t.Errorf("events %+v", ti)
			}
		}
	}
	q, args, err := dialect{}.SelectRows(driver.Select{Schema: db, Name: "customers", Limit: 10,
		Filters: []driver.Filter{{Column: "name", Op: driver.OpContains, Value: "50%"}}})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := all(t, c, q, args...)
	if len(got) != 1 || got[0][0] != "3" {
		t.Errorf("contains: %v", got)
	}
	counts, err := c.CountRows(ctx, []driver.Select{
		{Schema: db, Name: "events", Filters: []driver.Filter{{Column: "kind", Op: driver.OpEq, Value: "order"}}},
		{Schema: db, Name: "events", Filters: []driver.Filter{{Column: "at", Op: driver.OpInLast, Value: "7 days"}}},
		{Schema: db, Name: "events", Filters: []driver.Filter{{Column: "id", Op: driver.OpGe, Value: "2"}}},
	}, 1000)
	if err != nil || !slices.Equal(counts, []int64{2, 2, 2}) {
		t.Errorf("counts %v %v", counts, err)
	}
}

func TestStructure(t *testing.T) {
	c, db := shop(t)
	st, err := c.Structure(context.Background(), driver.Object{Schema: db, Name: "events", Kind: driver.KindTable})
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]driver.StructColumn{}
	for _, col := range st.Columns {
		by[col.Name] = col
	}
	if !slices.Contains(by["customer_id"].Keys, "pk") || by["at"].Default != "now()" || by["day"].Generated != "materialized toDate(at)" {
		t.Errorf("columns %+v", st.Columns)
	}
	if !slices.Equal(st.Views, []string{"orders", "totals_mv"}) || len(st.Triggers) != 1 || st.Triggers[0].Name != "totals_mv" {
		t.Errorf("views %v triggers %+v", st.Views, st.Triggers)
	}
	if !slices.Contains(by["amount"].Views, "orders") || slices.Contains(by["tags"].Views, "orders") {
		t.Errorf("column views %v %v", by["amount"].Views, by["tags"].Views)
	}
	if len(st.Indexes) != 2 || st.Indexes[1].Name != "kind_set" || len(st.Constraints) != 1 || st.Constraints[0].Name != "positive" {
		t.Errorf("indexes %+v constraints %+v", st.Indexes, st.Constraints)
	}
	cs, _ := c.Structure(context.Background(), driver.Object{Schema: db, Name: "customers", Kind: driver.KindTable})
	if !slices.Equal(cs.Columns[2].Choices, []string{"free", "it's pro"}) || cs.Columns[2].Default != "'free'" {
		t.Errorf("enum %+v", cs.Columns[2])
	}
}

func TestFunctions(t *testing.T) {
	c, db := shop(t)
	ctx := context.Background()
	name := "rida_test_twice_" + strings.TrimPrefix(db, "rida_test_")
	all(t, c, "CREATE FUNCTION "+name+" AS (n) -> n * 2")
	t.Cleanup(func() {
		st, err := c.Query(context.Background(), "DROP FUNCTION IF EXISTS "+name)
		if err == nil {
			st.Close()
		}
	})
	objs, err := c.Objects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(objs, func(o driver.Object) bool { return o.Name == name })
	if i < 0 || objs[i].Kind != driver.KindFunction || objs[i].Signature != "n" || objs[i].Schema != db {
		t.Fatalf("function not listed: %+v", objs)
	}
	if def, err := c.Definition(ctx, objs[i]); err != nil || !strings.Contains(def, "n * 2") {
		t.Errorf("definition %q %v", def, err)
	}
	info, err := c.Routine(ctx, objs[i])
	if err != nil || !info.Callable || len(info.Args) != 1 {
		t.Errorf("routine %+v %v", info, err)
	}
	v := "21"
	res, err := c.TryRoutine(ctx, objs[i], []*string{&v}, 10)
	if err != nil || len(res.Rows) != 1 || *res.Rows[0][0] != "42" {
		t.Errorf("try %+v %v", res, err)
	}
}

func TestLiveProbe(t *testing.T) {
	cfg := testConfig(t)
	ctx := context.Background()
	bad := cfg
	bad.Password = "wrong"
	_, err := chDriver{}.Open(ctx, bad)
	if a, ok := (chDriver{}).ExplainLogin(err, bad); !ok || !strings.HasPrefix(a.Title, "Wrong password") {
		t.Errorf("wrong password: %v → %+v", err, a)
	}
	bad = cfg
	bad.Database = "no_such_db"
	_, err = chDriver{}.Open(ctx, bad)
	if a, ok := (chDriver{}).ExplainLogin(err, bad); !ok || a.Title != "There is no database no_such_db" {
		t.Errorf("no database: %v → %+v", err, a)
	}
}

// TestNarrowUser reads the catalog as a user allowed only to read one
// database, who may not read every system table.
func TestNarrowUser(t *testing.T) {
	c, db := shop(t)
	ctx := context.Background()
	user := "rida_narrow_" + strings.TrimPrefix(db, "rida_test_")
	all(t, c, "CREATE USER "+user+" IDENTIFIED WITH no_password")
	t.Cleanup(func() {
		if st, err := c.Query(context.Background(), "DROP USER IF EXISTS "+user); err == nil {
			st.Close()
		}
	})
	all(t, c, "GRANT SELECT ON "+db+".* TO "+user)
	cfg := testConfig(t)
	cfg.User, cfg.Password, cfg.Database = user, "", db
	nc, err := chDriver{}.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close(ctx)
	n := nc.(*chConn)
	o := driver.Object{Schema: db, Name: "events", Kind: driver.KindTable}
	if st, err := n.Structure(ctx, o); err != nil || len(st.Columns) != 7 {
		t.Errorf("structure: %v", err)
	}
	if _, err := n.Schema(ctx, db); err != nil {
		t.Errorf("schema: %v", err)
	}
	if _, err := n.Objects(ctx); err != nil {
		t.Errorf("objects: %v", err)
	}
}
