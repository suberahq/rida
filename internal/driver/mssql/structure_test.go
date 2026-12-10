package mssql

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func columnsOf(t *testing.T, c *msConn, o driver.Object) string {
	t.Helper()
	st, err := c.Structure(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, col := range st.Columns {
		s := col.Name + " " + col.Type
		if col.NotNull {
			s += " not null"
		}
		if col.Default != "" {
			s += " " + col.Default
		}
		out = append(out, s)
	}
	return strings.Join(out, ", ")
}

func TestEditStructure(t *testing.T) {
	c, _ := shop(t)
	ctx := context.Background()
	all(t, c, "ALTER TABLE dbo.customers ALTER COLUMN name NVARCHAR(100) COLLATE Latin1_General_BIN NULL")
	customers := driver.Object{Schema: "dbo", Name: "customers", Kind: driver.KindTable}
	logs := driver.Object{Schema: "dbo", Name: "log", Kind: driver.KindTable}
	orders := driver.Object{Schema: "sales", Name: "orders", Kind: driver.KindTable}

	// A rename, a default and a new column, in one transaction.
	changes := []driver.ColumnChange{
		{Name: "name", NewName: "full name", Type: "nvarchar(100)", Default: "N'someone'"},
		{NewName: "plan", Type: "varchar(20)", NotNull: true, Default: "'free'"},
	}
	p, err := c.PlanStructure(ctx, customers, changes)
	if err != nil {
		t.Fatal(err)
	}
	if p.Rewrites || p.Scans || p.Lock != "Brief, metadata only" || p.Summary != "1 column added, 1 column changed" || len(p.Statements) != 3 {
		t.Errorf("plan %+v", p)
	}
	if _, err := c.ApplyStructure(ctx, customers, changes, time.Second); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(p.Statements, "\n"))
	}
	if got := columnsOf(t, c, customers); got != "id int not null, email nvarchar(255) not null, full name nvarchar(100) (N'someone'), plan varchar(20) not null ('free')" {
		t.Errorf("columns %s", got)
	}

	// NOT NULL reads the table, and keeps the collation.
	all(t, c, "UPDATE dbo.customers SET [full name] = N'Bee' WHERE [full name] IS NULL")
	changes = []driver.ColumnChange{{Name: "full name", Type: "nvarchar(100)", NotNull: true, Default: "(N'someone')"}}
	p, err = c.PlanStructure(ctx, customers, changes)
	if err != nil || !p.Scans || !strings.Contains(strings.Join(p.Statements, "\n"), "COLLATE Latin1_General_BIN NOT NULL") {
		t.Fatalf("not null %+v %v", p, err)
	}
	if _, err := c.ApplyStructure(ctx, customers, changes, time.Second); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(p.Statements, "\n"))
	}
	if rows, _ := all(t, c, "SELECT collation_name FROM sys.columns WHERE object_id = OBJECT_ID('dbo.customers') AND name = 'full name'"); rows[0][0] != "Latin1_General_BIN" {
		t.Errorf("collation %v", rows)
	}

	// A new type rewrites, its default put back; a longer varchar does not.
	all(t, c, "ALTER TABLE dbo.log ADD n INT NULL CONSTRAINT log_n_df DEFAULT 0")
	all(t, c, "INSERT INTO dbo.log (msg, n) VALUES (N'hi', 5)")
	changes = []driver.ColumnChange{{Name: "n", Type: "bigint", Default: "((0))"}, {Name: "msg", Type: "nvarchar(200)"}}
	p, err = c.PlanStructure(ctx, logs, changes)
	if err != nil || !p.Rewrites {
		t.Fatalf("type %+v %v", p, err)
	}
	if _, err := c.ApplyStructure(ctx, logs, changes, time.Second); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(p.Statements, "\n"))
	}
	if got := columnsOf(t, c, logs); got != "msg nvarchar(200), n bigint ((0))" {
		t.Errorf("log %s", got)
	}
	if p, err := c.PlanStructure(ctx, logs, []driver.ColumnChange{{Name: "msg", Type: "nvarchar(300)"}}); err != nil || p.Rewrites {
		t.Errorf("widen %+v %v", p, err)
	}
	// Dropping a column drops its default first.
	if _, err := c.ApplyStructure(ctx, logs, []driver.ColumnChange{{Name: "n", Drop: true}}, time.Second); err != nil {
		t.Fatal(err)
	}

	// What stands in the way is said before, and a failure changes nothing.
	changes = []driver.ColumnChange{{Name: "status", Type: "varchar(20)", NotNull: true, Default: "('pending')"},
		{Name: "total", NewName: "amount", Type: "decimal(12,2)", NotNull: true}}
	p, err = c.PlanStructure(ctx, orders, changes)
	if err != nil {
		t.Fatal(err)
	}
	if w := strings.Join(p.Warnings, "\n"); !strings.Contains(w, "status is used by orders_status_idx, orders_status") ||
		!strings.Contains(w, "paid reads total by its old name") {
		t.Errorf("warnings %q", p.Warnings)
	}
	before := columnsOf(t, c, orders)
	if _, err := c.ApplyStructure(ctx, orders, changes, time.Second); err == nil {
		t.Error("a change an index holds worked")
	}
	if after := columnsOf(t, c, orders); after != before {
		t.Errorf("half done: %s", after)
	}

	// Mistakes.
	if _, err := c.PlanStructure(ctx, customers, []driver.ColumnChange{{Name: "plan", NewName: "email", Type: "varchar(20)",
		NotNull: true, Default: "('free')"}}); err == nil || !strings.Contains(err.Error(), "already has") {
		t.Errorf("clash: %v", err)
	}
	if _, err := c.PlanStructure(ctx, customers, []driver.ColumnChange{{NewName: "x", Type: "int; DROP TABLE dbo.customers"}}); err == nil {
		t.Error("a bad type was taken")
	}
	if _, err := c.PlanStructure(ctx, customers, []driver.ColumnChange{{Name: "email", Type: "nvarchar(255)", NotNull: true}}); !errors.Is(err, driver.ErrNoChanges) {
		t.Errorf("no changes: %v", err)
	}
	if _, err := c.PlanStructure(ctx, orders, []driver.ColumnChange{{Name: "with_tax", Type: "decimal(14,2)"}}); err == nil {
		t.Error("a computed column's type changed")
	}
}
