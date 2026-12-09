package sqlite

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func ptr(s string) *string { return &s }

var ordersTable = driver.Object{Schema: Main, Name: "orders", Kind: driver.KindTable}
var customersTable = driver.Object{Schema: Main, Name: "customers", Kind: driver.KindTable}

// read is a row as the grid shows it.
func read(t *testing.T, c *sqliteConn, table, id string) map[string]*string {
	t.Helper()
	tb, err := c.rowTable(context.Background(), driver.Object{Schema: Main, Name: table, Kind: driver.KindTable})
	if err != nil {
		t.Fatal(err)
	}
	row, err := c.readRow(context.Background(), tb, "id = ?1", []any{id})
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func TestCheckRows(t *testing.T) {
	c := open(t, shop(t), nil)
	ctx := context.Background()
	if _, err := c.conn.ExecContext(ctx, "CREATE TRIGGER orders_touch AFTER UPDATE OF status ON orders BEGIN SELECT 1; END"); err != nil {
		t.Fatal(err)
	}
	o1 := read(t, c, "orders", "1")
	changes := []driver.RowChange{
		// Fine.
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "1"}, Values: map[string]*string{"status": ptr("shipped")}, Original: o1},
		// NULL where it cannot be.
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "2"}, Values: map[string]*string{"total": nil}},
		// A customer that does not exist.
		{Kind: driver.RowInsert, Values: map[string]*string{"customer_id": ptr("99"), "total": ptr("5"), "created_at": ptr("now")}},
		// Missing a required column.
		{Kind: driver.RowInsert, Values: map[string]*string{"customer_id": ptr("1")}},
	}
	p, err := c.CheckRows(ctx, ordersTable, changes)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Statements) != 4 || !strings.Contains(p.Statements[0], `SET "status" = 'shipped'`) || !strings.Contains(p.Statements[0], `WHERE "id" = 1`) {
		t.Errorf("statements %q", p.Statements)
	}
	want := map[int]string{1: "total cannot be NULL.", 2: "No row in customers has id 99.", 3: "total needs a value"}
	got := map[int]string{}
	for _, pr := range p.Problems {
		got[pr.Change] += pr.Message
	}
	for i, w := range want {
		if !strings.Contains(got[i], w) {
			t.Errorf("change %d: %q, want %q", i, got[i], w)
		}
	}
	if got[0] != "" {
		t.Errorf("a good change has problems: %q", got[0])
	}
	if !slices.Equal(p.Triggers, []string{"orders_touch (after update)"}) {
		t.Errorf("triggers %q", p.Triggers)
	}
	// Nothing was changed.
	if v := read(t, c, "orders", "1")["status"]; *v != "paid" {
		t.Errorf("check changed the row: %s", *v)
	}

	// A unique column, and a customer orders still point at.
	p, err = c.CheckRows(ctx, customersTable, []driver.RowChange{
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "2"}, Values: map[string]*string{"email": ptr("a@example.com")}},
		{Kind: driver.RowDelete, Key: map[string]string{"id": "1"}, Original: read(t, c, "customers", "1")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Problems) != 2 || p.Problems[0].Column != "email" || !strings.Contains(p.Problems[0].Message, "Another row already has this email") ||
		!strings.Contains(p.Problems[1].Message, "2 rows in orders still point at this row") {
		t.Errorf("problems %+v", p.Problems)
	}
}

func TestApplyRows(t *testing.T) {
	c := open(t, shop(t), nil)
	ctx := context.Background()
	o1 := read(t, c, "orders", "1")
	changes := []driver.RowChange{
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "1"}, Values: map[string]*string{"total": ptr("13.50"), "note": ptr(`\x00aa`)}, Original: o1},
		{Kind: driver.RowInsert, Values: map[string]*string{"customer_id": ptr("2"), "total": ptr("8"), "created_at": ptr("2026-12-09 10:00:00")}},
		{Kind: driver.RowDelete, Key: map[string]string{"id": "4"}, Original: read(t, c, "orders", "4")},
	}
	res, err := c.ApplyRows(ctx, ordersTable, changes, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	row := read(t, c, "orders", "1")
	if *row["total"] != "13.5" || *row["note"] != `\x00aa` {
		t.Errorf("updated %s %s", *row["total"], *row["note"])
	}
	if read(t, c, "orders", "4") != nil {
		t.Error("the delete did not happen")
	}
	ins := res.Applied[1]
	if ins.Key["id"] != "5" || *ins.Values["total"] != "8" || *read(t, c, "orders", "5")["status"] != "pending" {
		t.Errorf("insert applied as %+v", ins)
	}
	if *res.Applied[0].Values["total"] != "13.5" {
		t.Errorf("stored value %s", *res.Applied[0].Values["total"])
	}
	// Undo, newest change first, puts everything back.
	if len(res.Undo) != 3 || !strings.HasPrefix(res.Undo[0], "INSERT INTO") || !strings.HasPrefix(res.Undo[1], `DELETE FROM "orders"`) {
		t.Fatalf("undo %q", res.Undo)
	}
	for _, q := range res.Undo {
		if _, err := c.conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if row := read(t, c, "orders", "1"); *row["total"] != "12.5" || *row["note"] != `\x00ff` {
		t.Errorf("undo left %s %s", *row["total"], *row["note"])
	}
	if read(t, c, "orders", "4") == nil || read(t, c, "orders", "5") != nil {
		t.Error("undo did not put the rows back")
	}

	// A row someone else changed since it was read is left alone, and
	// nothing else is saved.
	stale := read(t, c, "orders", "2")
	if _, err := c.conn.ExecContext(ctx, "UPDATE orders SET status = 'paid' WHERE id = 2"); err != nil {
		t.Fatal(err)
	}
	_, err = c.ApplyRows(ctx, ordersTable, []driver.RowChange{
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "3"}, Values: map[string]*string{"total": ptr("1")}, Original: read(t, c, "orders", "3")},
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "2"}, Values: map[string]*string{"status": ptr("shipped")}, Original: stale},
	}, time.Second)
	var re *driver.RowError
	if !errors.As(err, &re) || re.Change != 1 || !errors.Is(err, driver.ErrRowChanged) {
		t.Fatalf("stale row: %v", err)
	}
	if *read(t, c, "orders", "3")["total"] != "7" {
		t.Error("a change was kept after another failed")
	}

	// Problems refuse the commit; inside a transaction, nothing is tried.
	if _, err := c.ApplyRows(ctx, ordersTable, []driver.RowChange{{Kind: driver.RowUpdate, Key: map[string]string{"id": "3"}, Values: map[string]*string{"total": nil}}}, time.Second); !errors.Is(err, driver.ErrRowProblems) {
		t.Errorf("with problems: %v", err)
	}
	if _, err := c.conn.ExecContext(ctx, "BEGIN"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CheckRows(ctx, ordersTable, nil); !errors.Is(err, driver.ErrInTransaction) {
		t.Errorf("in a transaction: %v", err)
	}
	_, _ = c.conn.ExecContext(ctx, "ROLLBACK")
}

func TestRowsNeedAKey(t *testing.T) {
	c := open(t, shop(t), nil)
	ctx := context.Background()
	if _, err := c.conn.ExecContext(ctx, "CREATE TABLE notes (body TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CheckRows(ctx, driver.Object{Schema: Main, Name: "notes", Kind: driver.KindTable}, nil); !errors.Is(err, driver.ErrNoPrimaryKey) {
		t.Errorf("no key: %v", err)
	}
}
