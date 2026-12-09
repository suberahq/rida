package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// shop makes a small database file: customers, orders that point at them,
// a view and an index, analyzed so tables have row estimates.
func shop(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "shop.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE customers (id INTEGER PRIMARY KEY, email TEXT NOT NULL UNIQUE, name TEXT)`,
		`CREATE TABLE orders (
			id INTEGER PRIMARY KEY,
			customer_id INTEGER NOT NULL REFERENCES customers,
			status TEXT NOT NULL DEFAULT 'pending',
			total NUMERIC NOT NULL,
			note BLOB,
			placed DATE,
			created_at TEXT NOT NULL)`,
		`CREATE INDEX orders_status_idx ON orders (status)`,
		`CREATE VIEW open_orders AS SELECT id, total FROM orders WHERE status = 'pending'`,
		`INSERT INTO customers (email, name) VALUES ('a@example.com', 'Ann'), ('b@example.com', NULL), ('c@example.com', '50% off')`,
		`INSERT INTO orders (customer_id, status, total, note, placed, created_at) VALUES
			(1, 'paid', 12.5, x'00ff', '2026-12-01', datetime('now', '-1 day')),
			(1, 'pending', 99, 'gift', '2026-12-02', datetime('now', '-3 days')),
			(2, 'paid', 7, NULL, NULL, datetime('now', '-40 days')),
			(3, 'refunded', 100, NULL, NULL, datetime('now', '-2 hours'))`,
		`ANALYZE`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return path
}

func open(t *testing.T, path string, opts map[string]string) *sqliteConn {
	t.Helper()
	c, err := sqliteDriver{}.Open(context.Background(), driver.ConnConfig{Database: path, Options: opts})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(context.Background()) })
	return c.(*sqliteConn)
}

// rows runs q and returns its rows as text, NULL as "NULL", and its result.
func rows(t *testing.T, c *sqliteConn, q string, args ...any) ([][]string, driver.Result) {
	t.Helper()
	st, err := c.Query(context.Background(), q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer st.Close()
	var out [][]string
	for st.Next() {
		row := make([]string, len(st.Row()))
		for i, v := range st.Row() {
			row[i] = "NULL"
			if v != nil {
				row[i] = string(v)
			}
		}
		out = append(out, row)
	}
	if err := st.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return out, st.Result()
}

func TestOpen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	notDB := filepath.Join(dir, "notes.txt")
	_ = os.WriteFile(notDB, []byte(strings.Repeat("not a database at all\n", 20)), 0o644)
	for _, c := range []struct{ path, want string }{
		{"", "choose the database file"},
		{filepath.Join(dir, "missing.db"), "there is no file at"},
		{dir, "is a folder"},
		{notDB, "notes.txt is not an SQLite database"},
	} {
		_, err := sqliteDriver{}.Open(ctx, driver.ConnConfig{Database: c.path})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Open(%q) = %v, want %q", c.path, err, c.want)
		}
	}
	// Opening never makes a file.
	if _, err := os.Stat(filepath.Join(dir, "missing.db")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a missing file was made: %v", err)
	}

	home, _ := os.UserHomeDir()
	if p, _ := Path("~/data/x.db"); p != filepath.Join(home, "data", "x.db") {
		t.Errorf("Path(~) = %s", p)
	}

	c := open(t, shop(t), nil)
	if !strings.HasPrefix(c.ServerVersion(), "3.") {
		t.Errorf("version %q", c.ServerVersion())
	}
}

func TestCatalog(t *testing.T) {
	ctx := context.Background()
	c := open(t, shop(t), nil)

	objs, err := c.Objects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, o := range objs {
		names = append(names, o.Name+":"+string(o.Kind))
		if o.Schema != Main {
			t.Errorf("%s is in %q", o.Name, o.Schema)
		}
	}
	if want := []string{"customers:table", "open_orders:view", "orders:table"}; !slices.Equal(names, want) {
		t.Fatalf("objects %v, want %v", names, want)
	}
	if objs[2].RowEstimate != 4 || objs[1].RowEstimate != -1 {
		t.Errorf("estimates: orders %d, view %d", objs[2].RowEstimate, objs[1].RowEstimate)
	}

	cols, err := c.Columns(ctx, driver.Object{Schema: Main, Name: "orders"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cols) != 7 || !cols[0].PrimaryKey || cols[1].Name != "customer_id" || !cols[1].NotNull || cols[3].Type != "numeric" {
		t.Fatalf("columns %+v", cols)
	}
	if r := cols[1].References; r == nil || r.Table != "customers" || r.Column != "id" {
		t.Errorf("customer_id references %+v; a key without columns points at the primary key", r)
	}
	if _, err := c.Columns(ctx, driver.Object{Name: "nope"}); !errors.Is(err, driver.ErrNoColumns) {
		t.Errorf("columns of a missing table: %v", err)
	}

	refs, err := c.References(ctx, driver.Object{Schema: Main, Name: "customers"})
	if err != nil || len(refs) != 1 || refs[0].Table != "orders" || refs[0].Name != "orders_customer_id_fkey" {
		t.Fatalf("references %+v %v", refs, err)
	}

	info, err := c.Schema(ctx, Main)
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Tables) != 2 || len(info.ForeignKeys) != 1 {
		t.Fatalf("schema: %d tables, %d keys", len(info.Tables), len(info.ForeignKeys))
	}
	orders := info.Tables[1]
	if !strings.Contains(orders.DDL, "CREATE TABLE orders") || !strings.Contains(orders.DDL, "CREATE INDEX orders_status_idx") {
		t.Errorf("DDL %s", orders.DDL)
	}
	var idx []string
	for _, i := range orders.Indexes {
		idx = append(idx, i.Name)
	}
	if !slices.Equal(idx, []string{"orders_pkey", "orders_status_idx"}) {
		t.Errorf("indexes %v", idx)
	}

	st, err := c.Structure(ctx, driver.Object{Schema: Main, Name: "orders"})
	if err != nil {
		t.Fatal(err)
	}
	if st.Columns[2].Default != "'pending'" || !slices.Contains(st.Columns[1].Keys, "fk → customers.id") {
		t.Errorf("structure %+v", st.Columns[:3])
	}
}

func TestSelectRows(t *testing.T) {
	c := open(t, shop(t), nil)
	run := func(sel driver.Select) [][]string {
		t.Helper()
		sel.Name = "orders"
		if sel.Limit == 0 {
			sel.Limit = 100
		}
		q, args, err := dialect{}.SelectRows(sel)
		if err != nil {
			t.Fatal(err)
		}
		out, _ := rows(t, c, q, args...)
		return out
	}
	ids := func(rs [][]string) []string {
		var out []string
		for _, r := range rs {
			out = append(out, r[0])
		}
		return out
	}
	for _, x := range []struct {
		name string
		sel  driver.Select
		want []string
	}{
		{"a number", driver.Select{Filters: []driver.Filter{{Column: "total", Op: driver.OpGt, Value: "50"}}, OrderBy: []string{"id"}}, []string{"2", "4"}},
		{"text", driver.Select{Filters: []driver.Filter{{Column: "status", Op: driver.OpEq, Value: "paid"}}, OrderBy: []string{"id"}}, []string{"1", "3"}},
		{"null", driver.Select{Filters: []driver.Filter{{Column: "note", Op: driver.OpIsNull}}, OrderBy: []string{"id"}}, []string{"3", "4"}},
		{"contains, any case", driver.Select{Filters: []driver.Filter{{Column: "status", Op: driver.OpContains, Value: "PEND"}}}, []string{"2"}},
		{"in the last week", driver.Select{Filters: []driver.Filter{{Column: "created_at", Op: driver.OpInLast, Value: "1 week"}}, OrderBy: []string{"id"}}, []string{"1", "2", "4"}},
		{"or", driver.Select{Filters: []driver.Filter{{Column: "status", Op: driver.OpEq, Value: "refunded"}, {Column: "id", Op: driver.OpEq, Value: "1", Or: true}}, OrderBy: []string{"id"}}, []string{"1", "4"}},
		{"sorted, limited", driver.Select{Sort: []driver.SortKey{{Column: "total", Desc: true}}, OrderBy: []string{"id"}, Limit: 2}, []string{"4", "2"}},
	} {
		if got := ids(run(x.sel)); !slices.Equal(got, x.want) {
			t.Errorf("%s: %v, want %v", x.name, got, x.want)
		}
	}
	// % in a contains filter is a literal, not a wildcard.
	q, args, _ := dialect{}.SelectRows(driver.Select{Name: "customers", Filters: []driver.Filter{{Column: "name", Op: driver.OpContains, Value: "%"}}, Limit: 10})
	if got, _ := rows(t, c, q, args...); len(got) != 1 || got[0][2] != "50% off" {
		t.Errorf("contains %%: %v", got)
	}
	if _, _, err := (dialect{}).SelectRows(driver.Select{Name: "orders", Filters: []driver.Filter{{Column: "created_at", Op: driver.OpInLast, Value: "3 fortnights"}}}); !errors.Is(err, driver.ErrBadFilter) {
		t.Errorf("a bad interval: %v", err)
	}

	n, err := c.CountRows(context.Background(), []driver.Select{
		{Name: "orders", Filters: []driver.Filter{{Column: "status", Op: driver.OpEq, Value: "paid"}}},
		{Name: "orders"},
	}, 3)
	if err != nil || !slices.Equal(n, []int64{2, 4}) {
		t.Errorf("counts %v %v; the second stops at max+1", n, err)
	}
}

func TestValuesAndResults(t *testing.T) {
	c := open(t, shop(t), nil)
	got, _ := rows(t, c, "SELECT id, total, note, placed FROM orders ORDER BY id")
	if got[0][2] != `\x00ff` || got[1][2] != "gift" || got[2][2] != "NULL" {
		t.Errorf("blobs and text: %v", got)
	}
	if got[0][3] != "2026-12-01" || got[0][1] != "12.5" || got[1][1] != "99" {
		t.Errorf("dates and numbers: %v", got[:2])
	}

	_, res := rows(t, c, "INSERT INTO customers (email) VALUES ('d@example.com'), ('e@example.com')")
	if res.Tag != "INSERT 2" || res.RowsAffected != 2 {
		t.Errorf("insert %+v", res)
	}
	_, res = rows(t, c, "-- a comment first\nUPDATE orders SET status = 'paid' WHERE status = 'pending'")
	if res.Tag != "UPDATE 1" {
		t.Errorf("update %+v", res)
	}
	_, res = rows(t, c, "SELECT 1")
	if res.Tag != "SELECT" || res.RowsAffected != -1 {
		t.Errorf("select %+v", res)
	}
	// Foreign keys are enforced.
	st, err := c.Query(context.Background(), "INSERT INTO orders (customer_id, total, created_at) VALUES (999, 1, 'now')")
	if err == nil {
		for st.Next() {
		}
		err = st.Err()
		st.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Errorf("an order for no customer: %v", err)
	}
}

func TestReadOnlyAndGuards(t *testing.T) {
	ctx := context.Background()
	path := shop(t)
	c := open(t, path, nil)

	_, rs, _, err := c.QueryReadOnly(ctx, "SELECT count(*) FROM orders", nil, 10, time.Second)
	if err != nil || *rs[0][0] != "4" {
		t.Fatalf("read %v %v", rs, err)
	}
	if _, _, _, err := c.QueryReadOnly(ctx, "DELETE FROM orders", nil, 10, time.Second); err == nil {
		t.Fatal("a read-only query deleted")
	}
	// Writes work again afterwards, and nothing was deleted.
	if got, _ := rows(t, c, "SELECT count(*) FROM orders"); got[0][0] != "4" {
		t.Fatalf("orders after the refused delete: %v", got)
	}
	if _, res := rows(t, c, "UPDATE orders SET note = 'x' WHERE id = 3"); res.RowsAffected != 1 {
		t.Fatalf("a write after the read-only query: %+v", res)
	}
	_, rs, truncated, err := c.QueryReadOnly(ctx, "SELECT id FROM orders", nil, 2, time.Second)
	if err != nil || len(rs) != 2 || !truncated {
		t.Errorf("max rows: %d %v %v", len(rs), truncated, err)
	}

	// A guard rolls back, or commits.
	g, err := c.Guard(ctx, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	rows(t, c, "DELETE FROM orders WHERE id = 4")
	if !c.InTransaction() {
		t.Error("not in a transaction inside a guard")
	}
	if err := g.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := rows(t, c, "SELECT count(*) FROM orders"); got[0][0] != "4" {
		t.Errorf("rolled back, yet %v orders", got)
	}
	if c.InTransaction() {
		t.Error("still in a transaction after the rollback")
	}

	// Inside the user's own transaction, a guard is a savepoint: rolling
	// it back keeps what the user did before.
	rows(t, c, "BEGIN")
	rows(t, c, "DELETE FROM orders WHERE id = 1")
	g, err = c.Guard(ctx, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	rows(t, c, "DELETE FROM orders WHERE id = 2")
	if err := g.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if !c.InTransaction() {
		t.Fatal("the guard ended the user's transaction")
	}
	if got, _ := rows(t, c, "SELECT group_concat(id) FROM (SELECT id FROM orders ORDER BY id)"); got[0][0] != "2,3,4" {
		t.Errorf("after the savepoint rollback: %v", got)
	}
	if _, _, _, err := c.QueryReadOnly(ctx, "SELECT 1", nil, 1, time.Second); !errors.Is(err, driver.ErrInTransaction) {
		t.Errorf("a read-only query in a transaction: %v", err)
	}
	rows(t, c, "ROLLBACK")

	// A connection opened read-only refuses writes.
	ro := open(t, path, map[string]string{"mode": "ro"})
	st, err := ro.Query(ctx, "DELETE FROM orders")
	if err == nil {
		for st.Next() {
		}
		err = st.Err()
		st.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "readonly") {
		t.Errorf("a delete on a read-only file: %v", err)
	}
}

func TestCancel(t *testing.T) {
	c := open(t, shop(t), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	st, err := c.Query(ctx, "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n) SELECT count(*) FROM n")
	if err == nil {
		for st.Next() {
		}
		err = st.Err()
		st.Close()
	}
	if err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("an endless query: %v after %v", err, time.Since(start))
	}
	// The connection is still usable.
	if got, _ := rows(t, c, "SELECT 2"); got[0][0] != "2" {
		t.Errorf("after the cancel: %v", got)
	}
}
