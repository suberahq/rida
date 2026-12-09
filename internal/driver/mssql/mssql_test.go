package mssql

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// Integration tests run against a real server when RIDA_TEST_MSSQL=1, for
// example the compose one: `make db-mssql-up`. The RIDA_TEST_MSSQL_*
// variables override its defaults. Each test makes a database of its own
// and drops it after.
func testConfig(t *testing.T) driver.ConnConfig {
	t.Helper()
	if os.Getenv("RIDA_TEST_MSSQL") != "1" {
		t.Skip("set RIDA_TEST_MSSQL=1 to run against SQL Server")
	}
	env := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return def
	}
	port, _ := strconv.Atoi(env("RIDA_TEST_MSSQL_PORT", "1433"))
	return driver.ConnConfig{
		Host:     env("RIDA_TEST_MSSQL_HOST", "127.0.0.1"),
		Port:     port,
		User:     env("RIDA_TEST_MSSQL_USER", "rida"),
		Password: env("RIDA_TEST_MSSQL_PASSWORD", "rida"),
		TLS:      driver.TLSPrefer,
	}
}

// shop makes a database with a small shop in it and opens a session on it.
func shop(t *testing.T) (*msConn, string) {
	t.Helper()
	cfg := testConfig(t)
	ctx := context.Background()
	admin, err := msDriver{}.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	db := fmt.Sprintf("rida_test_%d", time.Now().UnixNano())
	a := admin.(*msConn)
	if err := a.exec(ctx, "CREATE DATABASE "+db); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = a.exec(context.Background(), "ALTER DATABASE "+db+" SET SINGLE_USER WITH ROLLBACK IMMEDIATE")
		_ = a.exec(context.Background(), "DROP DATABASE "+db)
		_ = a.Close(context.Background())
	})
	cfg.Database = db
	c, err := msDriver{}.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	mc := c.(*msConn)
	for _, q := range []string{
		`CREATE SCHEMA sales`,
		`CREATE TABLE dbo.customers (id INT IDENTITY PRIMARY KEY, email NVARCHAR(255) NOT NULL CONSTRAINT customers_email UNIQUE, name NVARCHAR(100))`,
		`CREATE TABLE sales.orders (
			id BIGINT IDENTITY PRIMARY KEY,
			customer_id INT NOT NULL CONSTRAINT orders_customer REFERENCES dbo.customers (id) ON DELETE CASCADE,
			status VARCHAR(10) NOT NULL CONSTRAINT orders_status_default DEFAULT 'pending'
				CONSTRAINT orders_status CHECK (status IN ('pending', 'paid', 'it''s done')),
			total DECIMAL(12, 2) NOT NULL CONSTRAINT total_positive CHECK (total >= 0),
			note NVARCHAR(MAX),
			photo VARBINARY(MAX),
			flag BIT,
			ref UNIQUEIDENTIFIER,
			placed_at DATETIME2(3) NOT NULL,
			placed_tz DATETIMEOFFSET(0),
			ratio REAL,
			with_tax AS CAST(total * 1.22 AS DECIMAL(12, 2)))`,
		`CREATE INDEX orders_status_idx ON sales.orders (status DESC) INCLUDE (total) WHERE status <> 'paid'`,
		`CREATE VIEW sales.paid AS SELECT id, total FROM sales.orders WHERE status = 'paid'`,
		`CREATE TABLE dbo.log (msg NVARCHAR(100))`,
		`CREATE FUNCTION dbo.twice (@n INT) RETURNS INT WITH SCHEMABINDING AS BEGIN RETURN @n * 2 END`,
		`CREATE FUNCTION sales.of_customer (@c INT) RETURNS TABLE AS RETURN (SELECT id, total FROM sales.orders WHERE customer_id = @c)`,
		`CREATE PROCEDURE dbo.touch AS INSERT INTO dbo.log VALUES ('touched')`,
		`CREATE TRIGGER sales.orders_touch ON sales.orders AFTER UPDATE AS SET NOCOUNT ON`,
		`INSERT INTO dbo.customers (email, name) VALUES ('a@example.com', 'Ann'), ('b@example.com', NULL), ('c@example.com', N'50% off')`,
		`INSERT INTO sales.orders (customer_id, status, total, note, photo, flag, ref, placed_at, placed_tz, ratio) VALUES
			(1, 'paid', 12.50, N'{"gift": true}', 0x00ff, 1, '6F9619FF-8B86-D011-B42D-00C04FC964FF', '2026-12-08 10:00:00.250', '2026-12-08 10:00:00 +02:00', 0.1),
			(1, 'pending', 99, NULL, NULL, 0, NULL, '2026-12-06 09:00:00', NULL, NULL),
			(2, 'paid', 7, NULL, NULL, NULL, NULL, '2026-10-30 08:00:00', NULL, NULL)`,
	} {
		if err := mc.exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return mc, db
}

// all reads every row of a query as text, NULL as "NULL".
func all(t *testing.T, c *msConn, q string, args ...any) ([][]string, driver.Result) {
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
	if v := c.ServerVersion(); !strings.Contains(v, "(") || c.ProcessID() == 0 {
		t.Errorf("version %q spid %d", v, c.ProcessID())
	}
	rows, _ := all(t, c, "SELECT total, note, photo, flag, ref, placed_at, placed_tz, ratio, with_tax, customer_id FROM sales.orders ORDER BY id")
	want := []string{"12.50", `{"gift": true}`, `\x00ff`, "1", "6F9619FF-8B86-D011-B42D-00C04FC964FF", "2026-12-08 10:00:00.25",
		"2026-12-08 10:00:00 +02:00", "0.1", "15.25", "1"}
	if !slices.Equal(rows[0], want) {
		t.Errorf("values\n got %q\nwant %q", rows[0], want)
	}
	if rows[1][3] != "0" || rows[2][3] != "NULL" {
		t.Errorf("bits %v %v", rows[1][3], rows[2][3])
	}
	// Bound values, and the counts of what a batch changed.
	_, res := all(t, c, "UPDATE sales.orders SET total = total + 1 WHERE customer_id = @p1", 1)
	if res.RowsAffected != 2 || res.Tag != "UPDATE 2" {
		t.Errorf("update %+v", res)
	}
	_, res = all(t, c, "INSERT INTO dbo.log VALUES ('a'); INSERT INTO dbo.log VALUES ('b'), ('c')")
	if res.RowsAffected != 3 {
		t.Errorf("batch %+v", res)
	}
	// The first result set of a batch, after statements without rows.
	rows, _ = all(t, c, "DECLARE @x INT = 5; PRINT 'hello'; SELECT @x AS x; SELECT 2")
	if len(rows) != 1 || rows[0][0] != "5" {
		t.Errorf("batch rows %v", rows)
	}
	// An error is the statement's.
	if _, err := c.Query(context.Background(), "SELECT * FROM nowhere"); err == nil || !strings.HasPrefix(err.Error(), "Invalid object name") {
		t.Errorf("error %v", err)
	}
	// An error after rows have begun ends the stream with it.
	st, err := c.Query(context.Background(), "SELECT 1 UNION ALL SELECT 1/0")
	if err == nil {
		for st.Next() {
		}
		err = st.Err()
		st.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "Divide by zero") {
		t.Errorf("late error %v", err)
	}
	if rows, _ := all(t, c, "SELECT 1"); rows[0][0] != "1" {
		t.Error("the session did not survive")
	}
}

func TestTransactionsAndCancel(t *testing.T) {
	c, _ := shop(t)
	all(t, c, "BEGIN TRANSACTION")
	if !c.InTransaction() {
		t.Fatal("not in a transaction")
	}
	all(t, c, "INSERT INTO dbo.log VALUES ('mine')")
	// A long statement, cancelled, stops on the server and keeps the
	// session and its transaction.
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	st, err := c.Query(ctx, "WAITFOR DELAY '00:00:10'; SELECT 1")
	if err == nil {
		for st.Next() {
		}
		err = st.Err()
		st.Close()
	}
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Errorf("cancel: %v after %v", err, time.Since(start))
	}
	if !c.InTransaction() {
		t.Error("the cancel ended the transaction")
	}
	rows, _ := all(t, c, "SELECT count(*) FROM dbo.log")
	if rows[0][0] != "1" {
		t.Errorf("the row is gone: %v", rows)
	}
	all(t, c, "ROLLBACK")
	if c.InTransaction() {
		t.Error("still in a transaction")
	}
	// Closing a stream early stops the rest of the batch.
	st, err = c.Query(context.Background(), "SELECT TOP 5 1 FROM sys.all_objects a CROSS JOIN sys.all_objects b; INSERT INTO dbo.log VALUES ('later')")
	if err != nil {
		t.Fatal(err)
	}
	st.Next()
	st.Close()
	if rows, _ := all(t, c, "SELECT 2"); rows[0][0] != "2" {
		t.Error("the session did not survive closing early")
	}
}

func TestReadOnly(t *testing.T) {
	c, _ := shop(t)
	ctx := context.Background()
	cols, rows, truncated, err := c.QueryReadOnly(ctx, "SELECT id FROM sales.orders ORDER BY id", nil, 2, time.Second)
	if err != nil || len(cols) != 1 || len(rows) != 2 || !truncated {
		t.Errorf("read: %v %v %v %v", cols, rows, truncated, err)
	}
	for _, q := range []string{
		"DELETE FROM dbo.log",
		"SELECT * INTO dbo.copy FROM dbo.log",
		"SELECT 1; DROP TABLE dbo.log",
		"WITH x AS (SELECT 1 AS a) INSERT INTO dbo.log SELECT 'x' FROM x",
		"EXEC dbo.touch",
		"SELECT 1 /* */ ; EXECUTE dbo.touch",
	} {
		if _, _, _, err := c.QueryReadOnly(ctx, q, nil, 10, time.Second); err == nil {
			t.Errorf("ran %q", q)
		}
	}
	// Names that look like writes, quoted, are names.
	if _, _, _, err := c.QueryReadOnly(ctx, "SELECT 'DELETE' AS [update], N'it''s INTO' AS x", nil, 10, time.Second); err != nil {
		t.Errorf("quoted words: %v", err)
	}
	// A read-only session refuses writes and rolls back the rest.
	if err := c.SetReadOnly(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Query(ctx, "INSERT INTO dbo.log VALUES ('x')"); err == nil {
		t.Error("a read-only session wrote")
	}
	if rows, _ := all(t, c, "SELECT count(*) FROM dbo.log"); rows[0][0] != "0" || c.InTransaction() {
		t.Errorf("read-only read: %v, in a transaction %v", rows, c.InTransaction())
	}
	_ = c.SetReadOnly(ctx, false)
	all(t, c, "INSERT INTO dbo.log VALUES ('x')")

	// Guarded writes: rolled back, then kept.
	g, err := c.Guard(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	all(t, c, "DELETE FROM dbo.log")
	if err := g.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if rows, _ := all(t, c, "SELECT count(*) FROM dbo.log"); rows[0][0] != "1" || c.InTransaction() {
		t.Errorf("rolled back: %v", rows)
	}
	// Inside the user's own transaction, a guard is a savepoint.
	all(t, c, "BEGIN TRANSACTION")
	all(t, c, "INSERT INTO dbo.log VALUES ('mine')")
	g, err = c.Guard(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	all(t, c, "DELETE FROM dbo.log")
	_ = g.Rollback(ctx)
	if rows, _ := all(t, c, "SELECT count(*) FROM dbo.log"); rows[0][0] != "2" || !c.InTransaction() {
		t.Errorf("savepoint: %v", rows)
	}
	all(t, c, "COMMIT")
	// A guard's time limit stops the write.
	g, err = c.Guard(ctx, 300*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	st, err := c.Query(ctx, "WAITFOR DELAY '00:00:05'")
	if err == nil {
		st.Close()
		err = st.Err()
	}
	if err == nil {
		t.Error("the time limit did not stop the write")
	}
	_ = g.Rollback(ctx)
	if c.InTransaction() {
		t.Error("left a transaction open")
	}
}

func TestSelectRows(t *testing.T) {
	c, db := shop(t)
	run := func(sel driver.Select) [][]string {
		t.Helper()
		sel.Schema, sel.Name = "sales", "orders"
		if sel.Limit == 0 {
			sel.Limit = 100
		}
		q, args, err := dialect{}.SelectRows(sel)
		if err != nil {
			t.Fatal(err)
		}
		rows, _ := all(t, c, q, args...)
		return rows
	}
	got := run(driver.Select{Columns: []string{"id"}, Filters: []driver.Filter{{Column: "status", Op: driver.OpEq, Value: "paid"}}, OrderBy: []string{"id"}})
	if len(got) != 2 {
		t.Errorf("eq %v", got)
	}
	got = run(driver.Select{Columns: []string{"id"}, Filters: []driver.Filter{{Column: "note", Op: driver.OpContains, Value: "GIFT"}}})
	if len(got) != 1 {
		t.Errorf("contains %v", got)
	}
	got = run(driver.Select{Columns: []string{"id"}, Filters: []driver.Filter{{Column: "placed_at", Op: driver.OpInLast, Value: "100000 days"}}})
	if len(got) != 3 {
		t.Errorf("in the last %v", got)
	}
	got = run(driver.Select{Columns: []string{"id"}, Sort: []driver.SortKey{{Column: "total", Desc: true}}, Limit: 1})
	if len(got) != 1 || got[0][0] != "2" {
		t.Errorf("sort %v", got)
	}
	n, err := c.CountRows(context.Background(), []driver.Select{{Schema: "sales", Name: "orders"},
		{Schema: "sales", Name: "orders", Filters: []driver.Filter{{Column: "flag", Op: driver.OpIsNull}}}}, 2)
	if err != nil || n[0] != 3 || n[1] != 1 {
		t.Errorf("counts %v %v", n, err)
	}
	_ = db
}

func TestCatalog(t *testing.T) {
	c, _ := shop(t)
	ctx := context.Background()
	objs, err := c.Objects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]driver.Object{}
	for _, o := range objs {
		got[o.Schema+"."+o.Name] = o
	}
	for name, kind := range map[string]driver.ObjectKind{"dbo.customers": driver.KindTable, "sales.orders": driver.KindTable,
		"sales.paid": driver.KindView, "dbo.twice": driver.KindFunction, "sales.of_customer": driver.KindFunction, "dbo.touch": driver.KindProcedure} {
		if got[name].Kind != kind {
			t.Errorf("%s: %q", name, got[name].Kind)
		}
	}
	if got["sales.orders"].RowEstimate != 3 || got["dbo.twice"].Signature != "int" {
		t.Errorf("orders %+v twice %+v", got["sales.orders"], got["dbo.twice"])
	}
	def, err := c.Definition(ctx, got["dbo.twice"])
	if err != nil || !strings.HasPrefix(def, "CREATE FUNCTION dbo.twice") {
		t.Errorf("definition %q %v", def, err)
	}
	cols, err := c.Columns(ctx, got["sales.orders"])
	if err != nil {
		t.Fatal(err)
	}
	if cols[0].Name != "id" || !cols[0].PrimaryKey || cols[1].References == nil || cols[1].References.Table != "customers" ||
		cols[3].Type != "decimal(12,2)" || cols[4].Type != "nvarchar(max)" || cols[8].Type != "datetime2(3)" {
		t.Errorf("columns %+v", cols)
	}
	refs, err := c.References(ctx, got["dbo.customers"])
	if err != nil || len(refs) != 1 || refs[0].Schema != "sales" || refs[0].Table != "orders" {
		t.Errorf("references %+v %v", refs, err)
	}
	info, err := c.Schema(ctx, "sales")
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Tables) != 1 || len(info.ForeignKeys) != 1 || info.Tables[0].Size.TotalBytes == 0 || len(info.Tables[0].Indexes) != 2 {
		t.Fatalf("schema %+v", info)
	}
	if ddl := info.Tables[0].DDL; !strings.HasPrefix(ddl, "CREATE TABLE [sales].[orders] (") ||
		!strings.Contains(ddl, "IDENTITY(1,1) NOT NULL") || !strings.Contains(ddl, "ON DELETE CASCADE") ||
		!strings.Contains(ddl, "CREATE NONCLUSTERED INDEX [orders_status_idx] ON [sales].[orders] (status DESC) INCLUDE (total) WHERE ([status]<>'paid');") {
		t.Errorf("ddl\n%s", ddl)
	}
}

func TestStructure(t *testing.T) {
	c, _ := shop(t)
	st, err := c.Structure(context.Background(), driver.Object{Schema: "sales", Name: "orders", Kind: driver.KindTable})
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]driver.StructColumn{}
	for _, col := range st.Columns {
		by[col.Name] = col
	}
	if by["id"].Identity != "identity(1,1)" || !slices.Contains(by["id"].Keys, "pk") {
		t.Errorf("id %+v", by["id"])
	}
	if by["status"].Default != "('pending')" || !slices.Equal(by["status"].Choices, []string{"pending", "paid", "it's done"}) {
		t.Errorf("status %+v", by["status"])
	}
	if by["with_tax"].Generated == "" || !slices.Contains(by["total"].Views, "paid") || !slices.Contains(by["total"].Checks, "total_positive") {
		t.Errorf("with_tax %+v total %+v", by["with_tax"], by["total"])
	}
	if len(st.Triggers) != 1 || st.RowEstimate != 3 || len(st.Views) != 1 {
		t.Errorf("triggers %+v rows %d views %v", st.Triggers, st.RowEstimate, st.Views)
	}
	kinds := map[string]bool{}
	for _, k := range st.Constraints {
		kinds[k.Kind] = true
	}
	if !kinds["primary key"] || !kinds["foreign key"] || !kinds["check"] {
		t.Errorf("constraints %+v", st.Constraints)
	}
}

func TestRoutines(t *testing.T) {
	c, _ := shop(t)
	ctx := context.Background()
	twice := driver.Object{Schema: "dbo", Name: "twice", Kind: driver.KindFunction}
	info, err := c.Routine(ctx, twice)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Callable || info.Returns != "int" || len(info.Args) != 1 || info.Args[0].Name != "@n" || info.Volatility != "immutable" {
		t.Errorf("twice %+v", info)
	}
	res, err := c.TryRoutine(ctx, twice, []*string{ptr("21")}, 10)
	if err != nil || res.Rows[0][0] == nil || *res.Rows[0][0] != "42" {
		t.Errorf("try %+v %v", res, err)
	}
	of := driver.Object{Schema: "sales", Name: "of_customer", Kind: driver.KindFunction}
	info, err = c.Routine(ctx, of)
	if err != nil || info.Returns != "TABLE" || len(info.DependsOn) != 1 || info.DependsOn[0].Name != "orders" {
		t.Errorf("of_customer %+v %v", info, err)
	}
	res, err = c.TryRoutine(ctx, of, []*string{ptr("1")}, 10)
	if err != nil || len(res.Rows) != 2 {
		t.Errorf("try table %+v %v", res, err)
	}
	if _, err := c.TryRoutine(ctx, driver.Object{Schema: "dbo", Name: "touch", Kind: driver.KindProcedure}, nil, 10); !errors.Is(err, driver.ErrNotCallable) {
		t.Errorf("procedure: %v", err)
	}
	info, err = c.Routine(ctx, driver.Object{Schema: "dbo", Name: "touch", Kind: driver.KindProcedure})
	if err != nil || len(info.DependsOn) != 1 || info.DependsOn[0].Name != "log" {
		t.Errorf("touch %+v %v", info, err)
	}
}

func ptr(s string) *string { return &s }

func TestProbe(t *testing.T) {
	cfg := testConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	nc, err := net.Dial("tcp", net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	cs, err := msDriver{}.StartTLS(ctx, nc, cfg)
	if err != nil || !cs.HandshakeComplete {
		t.Errorf("tls: %v", err)
	}
	bad := cfg
	bad.Password = "nope"
	_, err = msDriver{}.Open(ctx, bad)
	if a, ok := (msDriver{}).ExplainLogin(err, bad); !ok || !strings.HasPrefix(a.Title, "Wrong password") {
		t.Errorf("wrong password: %v %+v", err, a)
	}
	bad = cfg
	bad.Database = "nowhere"
	_, err = msDriver{}.Open(ctx, bad)
	if a, ok := (msDriver{}).ExplainLogin(err, bad); !ok || !strings.Contains(a.Title, "cannot open the database") {
		t.Errorf("no database: %v %+v", err, a)
	}
	// Each TLS mode connects to a server with its own certificate, but
	// checking it.
	for _, mode := range []driver.TLSMode{driver.TLSOff, driver.TLSRequire, driver.TLSPrefer} {
		m := cfg
		m.TLS = mode
		c, err := msDriver{}.Open(ctx, m)
		if err != nil {
			t.Errorf("%q: %v", mode, err)
			continue
		}
		c.Close(ctx)
	}
	m := cfg
	m.TLS = driver.TLSVerify
	if _, err := (msDriver{}).Open(ctx, m); err == nil {
		t.Error("verified a certificate no one signed")
	}
}
