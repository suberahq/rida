package mssql

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// read reads a row of table by id as the grid shows it.
func read(t *testing.T, c *msConn, table, id string) map[string]*string {
	t.Helper()
	st, err := c.Query(context.Background(), "SELECT * FROM "+table+" WHERE id = @p1", id)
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

func table(schema, name string) driver.Object {
	return driver.Object{Schema: schema, Name: name, Kind: driver.KindTable}
}

func TestCheckRows(t *testing.T) {
	c, _ := shop(t)
	ctx := context.Background()
	all(t, c, "CREATE TABLE sales.items (id INT PRIMARY KEY, order_id BIGINT REFERENCES sales.orders (id) ON DELETE CASCADE)")
	all(t, c, "INSERT INTO sales.items VALUES (1, 1), (2, 1)")
	o1, o2 := read(t, c, "sales.orders", "1"), read(t, c, "sales.orders", "2")
	changes := []driver.RowChange{
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "1"}, Values: map[string]*string{"status": ptr("pending"), "total": ptr("-1")}, Original: o1},
		{Kind: driver.RowInsert, Values: map[string]*string{"customer_id": ptr("9"), "total": ptr("5"), "placed_at": ptr("2026-12-01 10:00")}},
		{Kind: driver.RowInsert, Values: map[string]*string{"customer_id": ptr("1"), "placed_at": ptr("2026-12-01")}},
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "2"}, Values: map[string]*string{"total": ptr("lots"), "note": ptr("fine")}, Original: o2},
		{Kind: driver.RowDelete, Key: map[string]string{"id": "1"}, Original: o1},
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "2"}, Values: map[string]*string{"status": ptr("lost")}, Original: o2},
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "2"}, Values: map[string]*string{"with_tax": ptr("1"), "id": ptr("7")}, Original: o2},
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "2"}, Values: map[string]*string{"photo": ptr("abc"), "ratio": ptr("1e999")}, Original: o2},
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "2"}, Values: map[string]*string{"total": ptr("12345678901234")}, Original: o2},
	}
	p, err := c.CheckRows(ctx, table("sales", "orders"), changes)
	if err != nil {
		t.Fatal(err)
	}
	want := map[int]string{
		0: "Breaks the check total_positive.",
		1: "No row in customers has id 9.",
		2: "total needs a value: it cannot be NULL and has no default.",
		3: "Not a valid value for total (decimal(12,2)).",
		5: "status must be one of pending, paid, it's done.",
		6: "id is numbered by the database and cannot be changed.",
		7: `photo holds binary data`,
		8: "Out of range for total (decimal(12,2)).",
	}
	got := map[int]string{}
	for _, pr := range p.Problems {
		if got[pr.Change] == "" {
			got[pr.Change] = pr.Message
		}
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
	if len(p.Triggers) != 1 || p.Triggers[0] != "orders_touch (after update)" {
		t.Errorf("triggers %v", p.Triggers)
	}
	if !strings.Contains(p.Statements[1], "INSERT INTO [sales].[orders] ([customer_id], [total], [placed_at])\nVALUES (9, 5, '2026-12-01 10:00');") {
		t.Errorf("preview %q", p.Statements[1])
	}
	// Nothing was changed, and the session is as it was.
	if rows, _ := all(t, c, "SELECT count(*), @@LOCK_TIMEOUT FROM sales.items"); rows[0][0] != "2" || rows[0][1] != "-1" {
		t.Errorf("after the check: %v", rows)
	}
	if rows, _ := all(t, c, "SELECT count(*) FROM sales.orders"); rows[0][0] != "3" {
		t.Errorf("orders after the check: %v", rows)
	}
	if c.InTransaction() {
		t.Error("left a transaction open")
	}

	// A customer with orders is deleted with them; an email is taken.
	p, err = c.CheckRows(ctx, table("dbo", "customers"), []driver.RowChange{
		{Kind: driver.RowDelete, Key: map[string]string{"id": "1"}, Original: read(t, c, "dbo.customers", "1")},
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "2"}, Values: map[string]*string{"email": ptr("c@example.com")}, Original: read(t, c, "dbo.customers", "2")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Problems) != 1 || p.Problems[0].Column != "email" || p.Problems[0].Message != "Another row already has this email." {
		t.Errorf("customers %+v", p.Problems)
	}
	if len(p.Effects) != 1 || p.Effects[0] != "Also deletes 2 rows in sales.orders (ON DELETE CASCADE)" {
		t.Errorf("customer effects %v", p.Effects)
	}
}

func TestApplyRows(t *testing.T) {
	c, _ := shop(t)
	ctx := context.Background()
	orders := table("sales", "orders")
	o1 := read(t, c, "sales.orders", "1")
	changes := []driver.RowChange{
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "1"}, Values: map[string]*string{"total": ptr("13.5"), "photo": ptr(`\x0a0b`), "flag": ptr("0"),
			"placed_tz": ptr("2026-12-09 08:00:00 +03:00"), "note": ptr("it's ok")}, Original: o1},
		{Kind: driver.RowInsert, Values: map[string]*string{"customer_id": ptr("2"), "total": ptr("8"), "placed_at": ptr("2026-12-01 10:00:00.5"),
			"ref": ptr("6f9619ff-8b86-d011-b42d-00c04fc964ff")}},
		{Kind: driver.RowDelete, Key: map[string]string{"id": "3"}, Original: read(t, c, "sales.orders", "3")},
	}
	res, err := c.ApplyRows(ctx, orders, changes, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	now := read(t, c, "sales.orders", "1")
	if *now["total"] != "13.50" || *now["photo"] != `\x0a0b` || *now["flag"] != "0" || *now["with_tax"] != "16.47" || *now["note"] != "it's ok" {
		t.Errorf("updated %v %v %v %v", *now["total"], *now["photo"], *now["flag"], *now["with_tax"])
	}
	if res.Applied[0].Values["total"] == nil || *res.Applied[0].Values["total"] != "13.50" {
		t.Errorf("applied %+v", res.Applied[0])
	}
	// Trying the insert first took a number, which SQL Server never
	// gives back.
	id := res.Applied[1].Key["id"]
	if id == "" || id == "3" || *read(t, c, "sales.orders", id)["customer_id"] != "2" {
		t.Errorf("inserted key %v", res.Applied[1].Key)
	}
	if len(res.Undo) != 3 || !strings.HasPrefix(res.Undo[0], "SET IDENTITY_INSERT [sales].[orders] ON;\nINSERT INTO") || !strings.HasPrefix(res.Undo[1], "DELETE FROM") {
		t.Fatalf("undo %q", res.Undo)
	}
	// The undo script puts every row back, the deleted one with its number.
	for _, q := range res.Undo {
		all(t, c, q)
	}
	back := read(t, c, "sales.orders", "1")
	for _, col := range []string{"total", "photo", "flag", "note", "placed_at", "placed_tz"} {
		if !sameValue(back[col], o1[col]) {
			t.Errorf("undo %s: %v, want %v", col, back[col], o1[col])
		}
	}
	if rows, _ := all(t, c, "SELECT count(*) FROM sales.orders WHERE id IN (3, @p1)", id); rows[0][0] != "1" {
		t.Errorf("undo of insert and delete: %v", rows)
	}

	// Undo in the app inserts a deleted row back with its number.
	gone := read(t, c, "sales.orders", "2")
	if _, err := c.ApplyRows(ctx, orders, []driver.RowChange{{Kind: driver.RowDelete, Key: map[string]string{"id": "2"}, Original: gone}}, time.Second); err != nil {
		t.Fatal(err)
	}
	put := map[string]*string{}
	for k, v := range gone {
		if k != "with_tax" {
			put[k] = v
		}
	}
	if p, err := c.CheckRows(ctx, orders, []driver.RowChange{{Kind: driver.RowInsert, Values: put}}); err != nil || len(p.Problems) > 0 {
		t.Fatalf("put back: %v %+v", err, p.Problems)
	}
	res, err = c.ApplyRows(ctx, orders, []driver.RowChange{{Kind: driver.RowInsert, Values: put}}, time.Second)
	if err != nil || res.Applied[0].Key["id"] != "2" {
		t.Fatalf("put back: %v %+v", err, res.Applied)
	}
	// Numbering by hand is off again: another insert is numbered.
	res, err = c.ApplyRows(ctx, orders, []driver.RowChange{{Kind: driver.RowInsert,
		Values: map[string]*string{"customer_id": ptr("1"), "total": ptr("1"), "placed_at": ptr("2026-12-01")}}}, time.Second)
	if n := res.Applied[0].Key["id"]; err != nil || n == "" || n == "2" {
		t.Errorf("numbered: %v %+v", err, res.Applied)
	}

	// An update that sets what is there already is no lost row.
	if _, err := c.ApplyRows(ctx, orders, []driver.RowChange{
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "1"}, Values: map[string]*string{"total": back["total"]}, Original: back},
	}, time.Second); err != nil {
		t.Errorf("same value: %v", err)
	}

	// A row someone else changed is not overwritten.
	all(t, c, "UPDATE sales.orders SET total = 1 WHERE id = 2")
	stale := read(t, c, "sales.orders", "2")
	stale["total"] = ptr("99.00")
	_, err = c.ApplyRows(ctx, orders, []driver.RowChange{
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "2"}, Values: map[string]*string{"total": ptr("5")}, Original: stale},
	}, time.Second)
	var re *driver.RowError
	if !errors.As(err, &re) || !errors.Is(err, driver.ErrRowChanged) {
		t.Errorf("stale: %v", err)
	}
	if _, err := c.ApplyRows(ctx, orders, []driver.RowChange{{Kind: driver.RowInsert, Values: map[string]*string{"customer_id": ptr("1")}}}, time.Second); !errors.Is(err, driver.ErrRowProblems) {
		t.Errorf("problems: %v", err)
	}

	// A row another session holds: the commit gives up after lockWait.
	other := otherSession(t, c)
	all(t, other, "BEGIN TRANSACTION")
	all(t, other, "UPDATE sales.orders SET note = 'mine' WHERE id = 2")
	o2 := read(t, c, "sales.orders WITH (READUNCOMMITTED)", "2")
	o2["note"] = nil
	_, err = c.ApplyRows(ctx, orders, []driver.RowChange{
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "2"}, Values: map[string]*string{"total": ptr("5")}, Original: o2},
	}, time.Second)
	if !errors.Is(err, driver.ErrTableBusy) {
		t.Errorf("busy: %v", err)
	}
	all(t, other, "ROLLBACK TRANSACTION")
	if c.InTransaction() {
		t.Error("left a transaction open")
	}
}

func TestRowsNeedAKey(t *testing.T) {
	c, _ := shop(t)
	ctx := context.Background()
	if _, err := c.CheckRows(ctx, table("dbo", "log"), nil); !errors.Is(err, driver.ErrNoPrimaryKey) {
		t.Errorf("no key: %v", err)
	}
	if _, err := c.CheckRows(ctx, driver.Object{Schema: "sales", Name: "paid", Kind: driver.KindView}, nil); err == nil {
		t.Error("a view")
	}
	all(t, c, "BEGIN TRANSACTION")
	if _, err := c.CheckRows(ctx, table("sales", "orders"), nil); !errors.Is(err, driver.ErrInTransaction) {
		t.Errorf("in a transaction: %v", err)
	}
	all(t, c, "ROLLBACK TRANSACTION")
}

// otherSession opens another session on c's database.
func otherSession(t *testing.T, c *msConn) *msConn {
	t.Helper()
	cfg := testConfig(t)
	cfg.Database = c.database
	o, err := msDriver{}.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = o.Close(context.Background()) })
	return o.(*msConn)
}
