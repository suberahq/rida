package mysql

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

// Integration tests run against a real server when RIDA_TEST_MYSQL=1, for
// example the compose one: `make db-mysql-up`. The RIDA_TEST_MYSQL_*
// variables override its defaults. Each test makes a database of its own
// and drops it after.
func testConfig(t *testing.T) driver.ConnConfig {
	t.Helper()
	if os.Getenv("RIDA_TEST_MYSQL") != "1" {
		t.Skip("set RIDA_TEST_MYSQL=1 to run against MySQL")
	}
	env := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return def
	}
	port, _ := strconv.Atoi(env("RIDA_TEST_MYSQL_PORT", "3306"))
	return driver.ConnConfig{
		Host:     env("RIDA_TEST_MYSQL_HOST", "127.0.0.1"),
		Port:     port,
		User:     env("RIDA_TEST_MYSQL_USER", "rida"),
		Password: env("RIDA_TEST_MYSQL_PASSWORD", "rida"),
		TLS:      driver.TLSPrefer,
	}
}

// shop makes a database with a small shop in it and opens a session on it.
func shop(t *testing.T) (*mysqlConn, string) {
	t.Helper()
	cfg := testConfig(t)
	ctx := context.Background()
	admin, err := mysqlDriver{}.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	db := fmt.Sprintf("rida_test_%d", time.Now().UnixNano())
	a := admin.(*mysqlConn)
	if err := a.exec(ctx, "CREATE DATABASE "+db); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = a.exec(context.Background(), "DROP DATABASE "+db)
		_ = a.Close(context.Background())
	})
	cfg.Database = db
	c, err := mysqlDriver{}.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	mc := c.(*mysqlConn)
	for _, q := range []string{
		`CREATE TABLE customers (id INT AUTO_INCREMENT PRIMARY KEY, email VARCHAR(255) NOT NULL UNIQUE, name VARCHAR(100))`,
		`CREATE TABLE orders (
			id BIGINT AUTO_INCREMENT PRIMARY KEY,
			customer_id INT NOT NULL,
			status ENUM('pending', 'paid', 'it''s done') NOT NULL DEFAULT 'pending',
			total DECIMAL(12, 2) NOT NULL,
			note JSON,
			photo BLOB,
			flag BIT(4),
			placed_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			CONSTRAINT orders_customer FOREIGN KEY (customer_id) REFERENCES customers (id),
			CONSTRAINT total_positive CHECK (total >= 0),
			INDEX orders_status (status))`,
		`CREATE VIEW paid AS SELECT id, total FROM orders WHERE status = 'paid'`,
		`CREATE TABLE log (msg TEXT)`,
		`CREATE FUNCTION twice(n INT) RETURNS INT DETERMINISTIC RETURN n * 2`,
		`CREATE FUNCTION noisy() RETURNS INT DETERMINISTIC MODIFIES SQL DATA BEGIN INSERT INTO log VALUES ('called'); RETURN 1; END`,
		`CREATE PROCEDURE touch() BEGIN INSERT INTO log VALUES ('touched'); END`,
		`INSERT INTO customers (email, name) VALUES ('a@example.com', 'Ann'), ('b@example.com', NULL), ('c@example.com', '50% off')`,
		`INSERT INTO orders (customer_id, status, total, note, photo, flag, placed_at) VALUES
			(1, 'paid', 12.50, '{"gift": true}', x'00ff', b'1010', NOW() - INTERVAL 1 DAY),
			(1, 'pending', 99, NULL, NULL, NULL, NOW() - INTERVAL 3 DAY),
			(2, 'paid', 7, NULL, NULL, NULL, NOW() - INTERVAL 40 DAY)`,
	} {
		if err := mc.exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return mc, db
}

// all reads every row of a query as text, NULL as "NULL".
func all(t *testing.T, c *mysqlConn, q string, args ...any) ([][]string, driver.Result) {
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
	if v := c.ServerVersion(); v == "" || c.ProcessID() == 0 {
		t.Errorf("version %q pid %d", v, c.ProcessID())
	}
	got, _ := all(t, c, "SELECT orders.id, status, total, note, photo, flag, name FROM orders JOIN customers ON customers.id = customer_id ORDER BY orders.id")
	want := []string{"1", "paid", "12.50", `{"gift": true}`, `\x00ff`, "10", "Ann"}
	if !slices.Equal(got[0], want) || got[1][4] != "NULL" || got[2][6] != "NULL" {
		t.Errorf("rows %q", got)
	}
	// Bound values take the binary protocol; they read the same.
	got, _ = all(t, c, "SELECT id, total, photo FROM orders WHERE id = ?", 1)
	if !slices.Equal(got[0], []string{"1", "12.50", `\x00ff`}) {
		t.Errorf("bound %q", got)
	}
	_, res := all(t, c, "UPDATE orders SET total = total + 1 WHERE customer_id = 1")
	if res.Tag != "UPDATE 2" || res.RowsAffected != 2 {
		t.Errorf("result %+v", res)
	}
}

func TestCancelKeepsTheSession(t *testing.T) {
	c, _ := shop(t)
	ctx := context.Background()
	all(t, c, "START TRANSACTION")
	all(t, c, "INSERT INTO log VALUES ('mine')")
	if !c.InTransaction() {
		t.Fatal("not in a transaction after START TRANSACTION")
	}
	cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	st, err := c.Query(cctx, "SELECT SLEEP(20)")
	if err == nil {
		for st.Next() {
		}
		err = st.Err()
		st.Close()
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("cancelling took %s", took)
	}
	// SLEEP returns 1 when killed rather than failing; either way the
	// session and its transaction are still there.
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("cancelled: %v", err)
	}
	if c.IsClosed() || !c.InTransaction() {
		t.Fatal("cancelling lost the session")
	}
	got, _ := all(t, c, "SELECT count(*) FROM log")
	all(t, c, "ROLLBACK")
	if got[0][0] != "1" || c.InTransaction() {
		t.Errorf("transaction lost: %v", got)
	}
	got, _ = all(t, c, "SELECT count(*) FROM log")
	if got[0][0] != "0" {
		t.Errorf("rollback kept %v", got)
	}

	// A statement that fails when stopped reports the context's error.
	cctx2, cancel2 := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel2()
	_, err = c.Query(cctx2, "SELECT count(*) FROM information_schema.COLUMNS a, information_schema.COLUMNS b, information_schema.COLUMNS c")
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("long query: %v", err)
	}
	if c.IsClosed() {
		t.Error("the session was lost")
	}
}

func TestTransactionTracking(t *testing.T) {
	c, _ := shop(t)
	steps := []struct {
		q    string
		inTx bool
	}{
		{"BEGIN", true},
		{"INSERT INTO log VALUES ('x')", true},
		{"SAVEPOINT a", true},
		{"ROLLBACK TO SAVEPOINT a", true},
		{"COMMIT", false},
		{"START TRANSACTION READ WRITE", true},
		{"CREATE TABLE t2 (a INT)", false},
		{"SET autocommit = 0", true},
		{"SET autocommit = 1", false},
	}
	for _, s := range steps {
		all(t, c, s.q)
		if c.InTransaction() != s.inTx {
			t.Errorf("after %s: in transaction %v", s.q, c.InTransaction())
		}
	}
}

func TestQueryReadOnly(t *testing.T) {
	c, _ := shop(t)
	ctx := context.Background()
	cols, rows, truncated, err := c.QueryReadOnly(ctx, "SELECT id FROM orders ORDER BY id", nil, 2, time.Second)
	if err != nil || len(cols) != 1 || len(rows) != 2 || !truncated {
		t.Fatalf("read: %v %v %v %v", cols, rows, truncated, err)
	}
	for _, q := range []string{
		"INSERT INTO log VALUES ('x')",
		"DELETE FROM log",
		"CREATE TABLE sneaky (a INT)",
		"SELECT noisy()",
		"CALL touch()",
		"SELECT * FROM orders INTO OUTFILE '/tmp/x'",
		"SET GLOBAL max_connections = 1",
	} {
		if _, _, _, err := c.QueryReadOnly(ctx, q, nil, 10, time.Second); err == nil {
			t.Errorf("%s ran read-only", q)
		}
	}
	got, _ := all(t, c, "SELECT count(*) FROM log")
	if got[0][0] != "0" {
		t.Errorf("a read-only query wrote: %v", got)
	}
	var n int
	if err := c.queryRow(ctx, "SELECT count(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'sneaky'", nil, &n); err != nil || n != 0 {
		t.Errorf("a read-only query made a table: %d %v", n, err)
	}
	// Writes work again after.
	all(t, c, "INSERT INTO log VALUES ('after')")
	all(t, c, "BEGIN")
	if _, _, _, err := c.QueryReadOnly(ctx, "SELECT 1", nil, 1, time.Second); !errors.Is(err, driver.ErrInTransaction) {
		t.Errorf("inside a transaction: %v", err)
	}
	all(t, c, "ROLLBACK")
}

func TestGuard(t *testing.T) {
	c, _ := shop(t)
	ctx := context.Background()
	g, err := c.Guard(ctx, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	all(t, c, "INSERT INTO log VALUES ('a')")
	if err := g.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	g, _ = c.Guard(ctx, time.Second)
	all(t, c, "INSERT INTO log VALUES ('b')")
	if err := g.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// Inside the user's transaction a guard is a savepoint.
	all(t, c, "BEGIN")
	all(t, c, "INSERT INTO log VALUES ('c')")
	g, _ = c.Guard(ctx, time.Second)
	all(t, c, "INSERT INTO log VALUES ('d')")
	_ = g.Rollback(ctx)
	if !c.InTransaction() {
		t.Error("a guard's rollback ended the user's transaction")
	}
	all(t, c, "COMMIT")
	got, _ := all(t, c, "SELECT msg FROM log ORDER BY msg")
	if len(got) != 2 || got[0][0] != "b" || got[1][0] != "c" {
		t.Errorf("log %v", got)
	}
	// A guard's timeout stops a statement that runs too long.
	g, _ = c.Guard(ctx, 300*time.Millisecond)
	start := time.Now()
	st, err := c.Query(ctx, "SELECT SLEEP(20)")
	if err == nil {
		for st.Next() {
		}
		st.Close()
	}
	_ = g.Rollback(ctx)
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the guard's timeout did not stop the statement: %s", took)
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
			if o.Name == "twice" && o.Signature != "int" {
				t.Errorf("signature %q", o.Signature)
			}
		}
		if o.Schema == "mysql" || o.Schema == "sys" {
			t.Errorf("listed the server's own %s.%s", o.Schema, o.Name)
		}
	}
	if kinds["orders"] != driver.KindTable || kinds["paid"] != driver.KindView || kinds["twice"] != driver.KindFunction || kinds["touch"] != driver.KindProcedure {
		t.Errorf("kinds %v", kinds)
	}
	orders := driver.Object{Schema: db, Name: "orders", Kind: driver.KindTable}
	cols, err := c.Columns(ctx, orders)
	if err != nil {
		t.Fatal(err)
	}
	if !cols[0].PrimaryKey || cols[1].References == nil || cols[1].References.Table != "customers" || !cols[3].NotNull {
		t.Errorf("columns %+v", cols)
	}
	refs, err := c.References(ctx, driver.Object{Schema: db, Name: "customers"})
	if err != nil || len(refs) != 1 || refs[0].Name != "orders_customer" || refs[0].Columns[0] != "customer_id" {
		t.Errorf("references %+v %v", refs, err)
	}
	info, err := c.Schema(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Tables) != 3 || len(info.ForeignKeys) != 1 {
		t.Errorf("schema %d tables, %d keys", len(info.Tables), len(info.ForeignKeys))
	}
	for _, ti := range info.Tables {
		if ti.Object.Name == "orders" && (!strings.HasPrefix(ti.DDL, "CREATE TABLE `orders`") || len(ti.Indexes) < 2 || !ti.Indexes[0].Primary) {
			t.Errorf("orders %+v", ti)
		}
	}
	if def, err := c.Definition(ctx, driver.Object{Schema: db, Name: "twice", Kind: driver.KindFunction}); err != nil || !strings.Contains(def, "RETURN n * 2") {
		t.Errorf("definition %q %v", def, err)
	}

	// Filters bind their values; % in a search is literal.
	q, args, err := dialect{}.SelectRows(driver.Select{Schema: db, Name: "customers", Limit: 10,
		Filters: []driver.Filter{{Column: "name", Op: driver.OpContains, Value: "50%"}}})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := all(t, c, q, args...)
	if len(got) != 1 || got[0][2] != "50% off" {
		t.Errorf("contains: %v", got)
	}
	counts, err := c.CountRows(ctx, []driver.Select{
		{Schema: db, Name: "orders", Filters: []driver.Filter{{Column: "status", Op: driver.OpEq, Value: "paid"}}},
		{Schema: db, Name: "orders", Filters: []driver.Filter{{Column: "placed_at", Op: driver.OpInLast, Value: "7 days"}}},
	}, 1000)
	if err != nil || !slices.Equal(counts, []int64{2, 2}) {
		t.Errorf("counts %v %v", counts, err)
	}
}

func TestStructure(t *testing.T) {
	c, db := shop(t)
	st, err := c.Structure(context.Background(), driver.Object{Schema: db, Name: "orders", Kind: driver.KindTable})
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]driver.StructColumn{}
	for _, col := range st.Columns {
		byName[col.Name] = col
	}
	if byName["id"].Identity != "auto increment" || !slices.Contains(byName["id"].Keys, "pk") {
		t.Errorf("id %+v", byName["id"])
	}
	if s := byName["status"]; s.Default != "'pending'" || !slices.Equal(s.Choices, []string{"pending", "paid", "it's done"}) {
		t.Errorf("status %+v", s)
	}
	if d := byName["placed_at"].Default; d != "CURRENT_TIMESTAMP" {
		t.Errorf("placed_at default %q", d)
	}
	if !slices.Equal(st.Views, []string{"paid"}) || !slices.Equal(byName["total"].Views, []string{"paid"}) {
		t.Errorf("views %v %v", st.Views, byName["total"].Views)
	}
	var kinds []string
	for _, k := range st.Constraints {
		kinds = append(kinds, k.Kind)
	}
	if !slices.Contains(kinds, "check") || !slices.Contains(kinds, "foreign key") || !slices.Contains(kinds, "primary key") {
		t.Errorf("constraints %+v", st.Constraints)
	}
}

func TestRoutines(t *testing.T) {
	c, db := shop(t)
	ctx := context.Background()
	twice := driver.Object{Schema: db, Name: "twice", Kind: driver.KindFunction}
	info, err := c.Routine(ctx, twice)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Callable || info.Returns != "int" || len(info.Args) != 1 || info.Args[0].Name != "n" || info.Volatility != "immutable" {
		t.Errorf("routine %+v", info)
	}
	v := "21"
	res, err := c.TryRoutine(ctx, twice, []*string{&v}, 10)
	if err != nil || len(res.Rows) != 1 || *res.Rows[0][0] != "42" {
		t.Errorf("try %+v %v", res, err)
	}
	if _, err := c.TryRoutine(ctx, driver.Object{Schema: db, Name: "noisy", Kind: driver.KindFunction}, nil, 10); err == nil {
		t.Error("tried a function that writes")
	}
	if _, err := c.TryRoutine(ctx, driver.Object{Schema: db, Name: "touch", Kind: driver.KindProcedure}, nil, 10); !errors.Is(err, driver.ErrNotCallable) {
		t.Errorf("procedure: %v", err)
	}
}

func TestProbe(t *testing.T) {
	cfg := testConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	nc, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	state, err := mysqlDriver{}.StartTLS(ctx, nc, cfg)
	if err != nil {
		t.Fatalf("TLS: %v", err)
	}
	if state.Version == 0 || !state.HandshakeComplete {
		t.Errorf("state %+v", state)
	}

	bad := cfg
	bad.Password = "wrong"
	_, err = mysqlDriver{}.Open(ctx, bad)
	if a, ok := (mysqlDriver{}).ExplainLogin(err, bad); !ok || !strings.HasPrefix(a.Title, "Wrong password") {
		t.Errorf("wrong password: %v → %+v", err, a)
	}
	bad = cfg
	bad.Database = "no_such_db"
	_, err = mysqlDriver{}.Open(ctx, bad)
	if a, ok := (mysqlDriver{}).ExplainLogin(err, bad); !ok || a.Title != "There is no database no_such_db" {
		t.Errorf("no database: %v → %+v", err, a)
	}

	// The whole test, as the connect form runs it.
	steps, err := driver.Lookup(Name)
	if err != nil || steps.Info().DefaultPort != 3306 {
		t.Errorf("registered: %v", err)
	}
}

func TestFreshEstimates(t *testing.T) {
	c, db := shop(t)
	ctx := context.Background()
	// Read the estimate once so the server caches it, then grow the table.
	if _, err := c.Objects(ctx); err != nil {
		t.Fatal(err)
	}
	all(t, c, "INSERT INTO log (msg) WITH RECURSIVE n (i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 500) SELECT 'x' FROM n")
	all(t, c, "ANALYZE TABLE log")
	objs, err := c.Objects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objs {
		if o.Schema == db && o.Name == "log" && o.RowEstimate < 250 {
			t.Errorf("log's estimate is %d, stale", o.RowEstimate)
		}
	}
}
