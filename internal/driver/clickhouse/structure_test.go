package clickhouse

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func columnsOf(t *testing.T, c *chConn, o driver.Object) string {
	t.Helper()
	st, err := c.Structure(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, col := range st.Columns {
		s := col.Name + " " + col.Type
		if col.Default != "" {
			s += " = " + col.Default
		}
		out = append(out, s)
	}
	return strings.Join(out, ", ")
}

func TestEditStructure(t *testing.T) {
	c, db := shop(t)
	ctx := context.Background()
	customers := driver.Object{Schema: db, Name: "customers", Kind: driver.KindTable}
	events := driver.Object{Schema: db, Name: "events", Kind: driver.KindTable}

	// A rename and a new column, in the server's spelling of the type.
	changes := []driver.ColumnChange{
		{Name: "name", NewName: "full_name", Type: "Nullable(String)"},
		{NewName: "score", Type: "UInt16", NotNull: true, Default: "0"},
	}
	p, err := c.PlanStructure(ctx, customers, changes)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Statements) != 2 || p.Rewrites || p.Runs == "" || p.Summary != "1 column added, 1 column changed" ||
		!strings.Contains(p.Statements[1], "ADD COLUMN `score` UInt16 DEFAULT 0") {
		t.Errorf("plan %+v", p)
	}
	if _, err := c.ApplyStructure(ctx, customers, changes, time.Second); err != nil {
		t.Fatal(err)
	}
	if got := columnsOf(t, c, customers); got != "id UInt32, full_name Nullable(String), plan Enum8('free' = 1, 'it\\'s pro' = 2) = 'free', score UInt16 = 0" {
		t.Errorf("columns %s", got)
	}

	// NOT NULL over a row without a value is refused before anything runs.
	before := columnsOf(t, c, customers)
	_, err = c.ApplyStructure(ctx, customers, []driver.ColumnChange{{Name: "full_name", NewName: "who", Type: "Nullable(String)", NotNull: true}}, time.Second)
	if err == nil || !strings.Contains(err.Error(), "1 row has no value in who") {
		t.Errorf("not null: %v", err)
	}
	if after := columnsOf(t, c, customers); after != before {
		t.Errorf("half done: %s", after)
	}
	all(t, c, "SELECT * FROM customers")

	// An enum given another value keeps its default.
	enum := "Enum8('free' = 1, 'it''s pro' = 2, 'team' = 3)"
	if _, err := c.ApplyStructure(ctx, customers, []driver.ColumnChange{{Name: "plan", Type: enum, NotNull: true, Default: "'free'"}}, time.Second); err != nil {
		t.Fatal(err)
	}
	if got := columnsOf(t, c, customers); !strings.Contains(got, "'team' = 3) = 'free'") {
		t.Errorf("enum %s", got)
	}

	// A new type is rewritten in the background; values that do not
	// convert stop it before it starts.
	p, err = c.PlanStructure(ctx, events, []driver.ColumnChange{{Name: "kind", Type: "String", NotNull: true}})
	if err != nil || !p.Rewrites || !strings.Contains(p.Lock, "background") || !strings.Contains(strings.Join(p.Warnings, " "), "kind is in the index kind_set") {
		t.Errorf("type %+v %v", p, err)
	}
	if _, err := c.ApplyStructure(ctx, events, []driver.ColumnChange{{Name: "id", Type: "String", NotNull: true}}, time.Second); err != nil {
		t.Fatal(err)
	}
	if rows, _ := all(t, c, "SELECT toTypeName(id), count() FROM events GROUP BY 1"); rows[0][0] != "String" || rows[0][1] != "3" {
		t.Errorf("id %v", rows)
	}
	_, err = c.ApplyStructure(ctx, events, []driver.ColumnChange{{Name: "tags", Type: "Array(UInt8)", NotNull: true}}, time.Second)
	if err == nil || !strings.HasPrefix(err.Error(), "tags does not convert to Array(UInt8): Cannot parse string 'a' as UInt8") {
		t.Errorf("array: %v", err)
	}
	// CAST would cut 12.50 to 12; the check refuses what loses data.
	_, err = c.ApplyStructure(ctx, events, []driver.ColumnChange{{Name: "amount", Type: "UInt8", NotNull: true}}, time.Second)
	if err == nil || err.Error() != "1 value of amount would change as UInt8, such as 12.5 becoming 12; nothing was changed" {
		t.Errorf("decimal: %v", err)
	}
	all(t, c, "SELECT * FROM events")
	if rows, _ := all(t, c, "SELECT count() FROM system.mutations WHERE database = ? AND NOT is_done", db); rows[0][0] != "0" {
		t.Errorf("mutations left: %v", rows)
	}

	// Dropping what views read; the sorting key; mistakes.
	p, err = c.PlanStructure(ctx, events, []driver.ColumnChange{{Name: "amount", Drop: true}})
	if w := strings.Join(p.Warnings, "\n"); err != nil || !strings.Contains(w, "materialized view totals_mv reads amount, so inserts into events fail") ||
		!strings.Contains(w, "orders reads amount") {
		t.Errorf("drop %q %v", p.Warnings, err)
	}
	for _, ch := range []driver.ColumnChange{{Name: "customer_id", Drop: true}, {Name: "customer_id", NewName: "cid", Type: "UInt32", NotNull: true},
		{NewName: "x", Type: "Nope"}, {NewName: "x", Type: "UInt8; DROP TABLE events"}, {Name: "day", Type: "String", NotNull: true}} {
		if _, err := c.PlanStructure(ctx, events, []driver.ColumnChange{ch}); err == nil {
			t.Errorf("%+v was taken", ch)
		}
	}
	if _, err := c.PlanStructure(ctx, events, []driver.ColumnChange{{NewName: "x", Type: "uint16"}}); err == nil ||
		err.Error() != "uint16 is not a ClickHouse type: Unknown data type family: uint16. Maybe you meant: ['UInt16','Int16']" {
		t.Errorf("case: %v", err)
	}
	if _, err := c.PlanStructure(ctx, customers, []driver.ColumnChange{{Name: "id", Type: "UInt32", NotNull: true}}); !errors.Is(err, driver.ErrNoChanges) {
		t.Errorf("no changes: %v", err)
	}
}
