package mysql

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func ptr(s string) *string { return &s }

// read reads a row of table by id as the grid shows it.
func read(t *testing.T, c *mysqlConn, table, id string) map[string]*string {
	t.Helper()
	st, err := c.Query(context.Background(), "SELECT * FROM "+table+" WHERE id = ?", id)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if !st.Next() {
		t.Fatalf("no row %s in %s", id, table)
	}
	row := map[string]*string{}
	for i, col := range st.Columns() {
		if v := st.Row()[i]; v != nil {
			row[col.Name] = ptr(string(v))
		} else {
			row[col.Name] = nil
		}
	}
	return row
}

func table(db, name string) driver.Object {
	return driver.Object{Schema: db, Name: name, Kind: driver.KindTable}
}

func TestCheckRows(t *testing.T) {
	c, db := shop(t)
	ctx := context.Background()
	all(t, c, "CREATE TRIGGER orders_touch BEFORE UPDATE ON orders FOR EACH ROW SET NEW.total = NEW.total")
	all(t, c, "CREATE TABLE items (id INT PRIMARY KEY, order_id BIGINT, FOREIGN KEY (order_id) REFERENCES orders (id) ON DELETE CASCADE)")
	all(t, c, "INSERT INTO items VALUES (1, 1), (2, 1)")
	o1, o2 := read(t, c, "orders", "1"), read(t, c, "orders", "2")
	changes := []driver.RowChange{
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "1"}, Values: map[string]*string{"status": ptr("pending"), "total": ptr("-1")}, Original: o1},
		{Kind: driver.RowInsert, Values: map[string]*string{"customer_id": ptr("9"), "total": ptr("5")}},
		{Kind: driver.RowInsert, Values: map[string]*string{"customer_id": ptr("1")}},
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "2"}, Values: map[string]*string{"total": ptr("lots"), "note": ptr("{oops")}, Original: o2},
		{Kind: driver.RowDelete, Key: map[string]string{"id": "1"}, Original: o1},
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "2"}, Values: map[string]*string{"status": ptr("lost")}, Original: o2},
	}
	p, err := c.CheckRows(ctx, table(db, "orders"), changes)
	if err != nil {
		t.Fatal(err)
	}
	want := map[int]string{
		0: "Breaks the check total_positive.",
		1: "No row in customers has id 9.",
		2: "total needs a value: it cannot be NULL and has no default.",
		3: "Not a valid value for total (decimal(12,2)).",
		5: "status must be one of pending, paid, it's done.",
	}
	got := map[int]string{}
	for _, pr := range p.Problems {
		got[pr.Change] = pr.Message
	}
	for i, w := range want {
		if !strings.HasPrefix(got[i], w) {
			t.Errorf("change %d: got %q, want %q", i, got[i], w)
		}
	}
	if _, ok := got[4]; ok {
		t.Errorf("delete: %q", got[4])
	}
	if len(p.Effects) != 1 || p.Effects[0] != "Also deletes 2 rows in items (ON DELETE CASCADE)" {
		t.Errorf("effects %v", p.Effects)
	}
	if len(p.Triggers) != 1 || p.Triggers[0] != "orders_touch (before update)" {
		t.Errorf("triggers %v", p.Triggers)
	}
	if !strings.Contains(p.Statements[1], "INSERT INTO `"+db+"`.`orders` (`customer_id`, `total`)\nVALUES (9, 5);") {
		t.Errorf("preview %q", p.Statements[1])
	}
	// Nothing was changed, and the session is as it was.
	if rows, _ := all(t, c, "SELECT count(*), @@SESSION.innodb_lock_wait_timeout FROM items"); rows[0][0] != "2" || rows[0][1] != "50" {
		t.Errorf("after the check: %v", rows)
	}
	if c.InTransaction() {
		t.Error("left a transaction open")
	}

	// A customer with orders cannot be deleted.
	cust := read(t, c, "customers", "1")
	p, err = c.CheckRows(ctx, table(db, "customers"), []driver.RowChange{
		{Kind: driver.RowDelete, Key: map[string]string{"id": "1"}, Original: cust},
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "2"}, Values: map[string]*string{"email": ptr("a@example.com")}, Original: read(t, c, "customers", "2")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Problems) != 2 || !strings.HasPrefix(p.Problems[0].Message, "2 rows in orders still point at this row") ||
		p.Problems[1].Column != "email" || p.Problems[1].Message != "Another row already has this email." {
		t.Errorf("customers %+v", p.Problems)
	}
}

func TestApplyRows(t *testing.T) {
	c, db := shop(t)
	ctx := context.Background()
	o1 := read(t, c, "orders", "1")
	changes := []driver.RowChange{
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "1"}, Values: map[string]*string{"total": ptr("13.5"), "photo": ptr(`\x0a0b`), "flag": ptr("3")}, Original: o1},
		{Kind: driver.RowInsert, Values: map[string]*string{"customer_id": ptr("2"), "total": ptr("8"), "note": ptr(`{"it's": "a \\ path"}`)}},
		{Kind: driver.RowDelete, Key: map[string]string{"id": "3"}, Original: read(t, c, "orders", "3")},
	}
	res, err := c.ApplyRows(ctx, table(db, "orders"), changes, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	now := read(t, c, "orders", "1")
	if *now["total"] != "13.50" || *now["photo"] != `\x0a0b` || *now["flag"] != "3" {
		t.Errorf("updated %v %v %v", *now["total"], *now["photo"], *now["flag"])
	}
	if res.Applied[0].Values["total"] == nil || *res.Applied[0].Values["total"] != "13.50" {
		t.Errorf("applied %+v", res.Applied[0])
	}
	// Trying the insert first took a number, which InnoDB never gives back.
	id := res.Applied[1].Key["id"]
	if id == "" || *read(t, c, "orders", id)["customer_id"] != "2" {
		t.Errorf("inserted key %v", res.Applied[1].Key)
	}
	if len(res.Undo) != 3 || !strings.HasPrefix(res.Undo[0], "INSERT INTO") || !strings.HasPrefix(res.Undo[1], "DELETE FROM") {
		t.Fatalf("undo %q", res.Undo)
	}
	// The undo script puts every row back.
	for _, q := range res.Undo {
		all(t, c, q)
	}
	back := read(t, c, "orders", "1")
	for _, col := range []string{"total", "photo", "flag", "note", "placed_at"} {
		if !sameValue(back[col], o1[col]) {
			t.Errorf("undo %s: %v, want %v", col, back[col], o1[col])
		}
	}
	if rows, _ := all(t, c, "SELECT count(*) FROM orders WHERE id IN (3, ?)", id); rows[0][0] != "1" {
		t.Errorf("undo of insert and delete: %v", rows)
	}

	// An update that sets what is there already is no lost row.
	if _, err := c.ApplyRows(ctx, table(db, "orders"), []driver.RowChange{
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "1"}, Values: map[string]*string{"total": back["total"]}, Original: back},
	}, time.Second); err != nil {
		t.Errorf("same value: %v", err)
	}

	// A row someone else changed is not overwritten.
	all(t, c, "UPDATE orders SET total = 1 WHERE id = 2")
	stale := read(t, c, "orders", "2")
	stale["total"] = ptr("99.00")
	_, err = c.ApplyRows(ctx, table(db, "orders"), []driver.RowChange{
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "2"}, Values: map[string]*string{"total": ptr("5")}, Original: stale},
	}, time.Second)
	var re *driver.RowError
	if !errors.As(err, &re) || !errors.Is(err, driver.ErrRowChanged) {
		t.Errorf("stale: %v", err)
	}
	if _, err := c.ApplyRows(ctx, table(db, "orders"), []driver.RowChange{{Kind: driver.RowInsert, Values: map[string]*string{"customer_id": ptr("1")}}}, time.Second); !errors.Is(err, driver.ErrRowProblems) {
		t.Errorf("problems: %v", err)
	}

	// A row another session holds: the commit gives up after lockWait.
	other, _ := shopConn(t, db)
	all(t, other, "BEGIN")
	all(t, other, "SELECT * FROM orders WHERE id = 2 FOR UPDATE")
	o2 := read(t, c, "orders", "2")
	_, err = c.ApplyRows(ctx, table(db, "orders"), []driver.RowChange{
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "2"}, Values: map[string]*string{"total": ptr("5")}, Original: o2},
	}, time.Second)
	if !errors.Is(err, driver.ErrTableBusy) {
		t.Errorf("busy: %v", err)
	}
	all(t, other, "ROLLBACK")
	if c.InTransaction() {
		t.Error("left a transaction open")
	}
}

func TestRowsNeedAKeyAndTransactions(t *testing.T) {
	c, db := shop(t)
	ctx := context.Background()
	if _, err := c.CheckRows(ctx, table(db, "log"), nil); !errors.Is(err, driver.ErrNoPrimaryKey) {
		t.Errorf("no key: %v", err)
	}
	all(t, c, "CREATE TABLE old (id INT PRIMARY KEY) ENGINE = MyISAM")
	if _, err := c.CheckRows(ctx, table(db, "old"), nil); err == nil || !strings.Contains(err.Error(), "MyISAM") {
		t.Errorf("MyISAM: %v", err)
	}
	all(t, c, "BEGIN")
	if _, err := c.CheckRows(ctx, table(db, "orders"), nil); !errors.Is(err, driver.ErrInTransaction) {
		t.Errorf("in a transaction: %v", err)
	}
	all(t, c, "ROLLBACK")
}

// shopConn opens another session on the shop database db.
func shopConn(t *testing.T, db string) (*mysqlConn, error) {
	t.Helper()
	cfg := testConfig(t)
	cfg.Database = db
	c, err := mysqlDriver{}.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c.(*mysqlConn), nil
}
