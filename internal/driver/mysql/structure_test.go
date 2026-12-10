package mysql

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func TestEditStructure(t *testing.T) {
	c, db := shop(t)
	ctx := context.Background()
	all(t, c, "ALTER TABLE customers MODIFY name VARCHAR(100) COLLATE utf8mb4_bin COMMENT 'shown name'")
	customers := driver.Object{Schema: db, Name: "customers", Kind: driver.KindTable}
	orders := driver.Object{Schema: db, Name: "orders", Kind: driver.KindTable}

	// A rename, a default and a new column: metadata only, one statement.
	changes := []driver.ColumnChange{
		{Name: "name", NewName: "full_name", Type: "varchar(100)", Default: "'someone'"},
		{NewName: "plan", Type: "varchar(20)", NotNull: true, Default: "'free'"},
	}
	p, err := c.PlanStructure(ctx, customers, changes)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Statements) != 1 || p.Rewrites || p.Lock != "Brief, metadata only" || p.Summary != "1 column added, 1 column changed" {
		t.Errorf("plan %+v", p)
	}
	if _, err := c.ApplyStructure(ctx, customers, changes, time.Second); err != nil {
		t.Fatalf("%v\n%s", err, p.Statements[0])
	}
	st, err := c.Structure(ctx, customers)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, col := range st.Columns {
		names = append(names, col.Name+" "+col.Default)
	}
	if strings.Join(names, ", ") != "id , email , full_name 'someone', plan 'free'" {
		t.Errorf("columns %v", names)
	}

	// Widening a VARCHAR is metadata only; NOT NULL restates the column,
	// keeping its collation and comment, and rebuilds the table.
	p, err = c.PlanStructure(ctx, customers, []driver.ColumnChange{{Name: "full_name", Type: "varchar(200)", Default: "'someone'"}})
	if err != nil || p.Lock != "Brief, metadata only" || !strings.Contains(p.Statements[0], "COLLATE utf8mb4_bin") ||
		!strings.Contains(p.Statements[0], "COMMENT 'shown name'") {
		t.Errorf("widen %+v %v", p, err)
	}
	notNull := []driver.ColumnChange{{Name: "full_name", Type: "varchar(100)", Default: "'someone'", NotNull: true}}
	p, err = c.PlanStructure(ctx, customers, notNull)
	if err != nil || p.Rewrites || !strings.HasPrefix(p.Lock, "Brief at the start") || len(p.Warnings) != 2 {
		t.Errorf("not null %+v %v", p, err)
	}
	// Row b has no name, so it fails, and nothing changes.
	if _, err := c.ApplyStructure(ctx, customers, notNull, time.Second); err == nil {
		t.Error("NOT NULL over a NULL worked")
	}
	all(t, c, "UPDATE customers SET full_name = 'Bee' WHERE full_name IS NULL")
	if _, err := c.ApplyStructure(ctx, customers, notNull, time.Second); err != nil {
		t.Fatal(err)
	}
	rows, _ := all(t, c, "SHOW CREATE TABLE customers")
	if !strings.Contains(rows[0][1], "`full_name` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL DEFAULT 'someone' COMMENT 'shown name'") {
		t.Errorf("kept: %s", rows[0][1])
	}

	// A new type copies the table; a value added to an enum's end does not.
	p, err = c.PlanStructure(ctx, orders, []driver.ColumnChange{
		{Name: "status", Type: "enum('pending','paid','it''s done','refunded')", Default: "'pending'", NotNull: true}})
	if err != nil || p.Lock != "Brief, metadata only" {
		t.Errorf("enum %+v %v", p, err)
	}
	changes = []driver.ColumnChange{{Name: "total", Type: "decimal(14,2)", NotNull: true}}
	p, err = c.PlanStructure(ctx, orders, changes)
	if err != nil || !p.Rewrites || len(p.Warnings) != 1 {
		t.Errorf("type %+v %v", p, err)
	}
	if _, err := c.ApplyStructure(ctx, orders, changes, time.Second); err != nil {
		t.Fatal(err)
	}
	// placed_at keeps its default when another column changes.
	rows, _ = all(t, c, "SHOW CREATE TABLE orders")
	if !strings.Contains(rows[0][1], "`total` decimal(14,2) NOT NULL") || !strings.Contains(rows[0][1], "DEFAULT CURRENT_TIMESTAMP") {
		t.Errorf("orders: %s", rows[0][1])
	}

	// Dropping a column a view reads, and one in a foreign key.
	p, err = c.PlanStructure(ctx, orders, []driver.ColumnChange{{Name: "total", Drop: true}, {Name: "customer_id", Drop: true}})
	if err != nil || p.Summary != "2 columns dropped" || len(p.Warnings) != 2 {
		t.Errorf("drop %+v %v", p, err)
	}
	// Mistakes.
	if _, err := c.PlanStructure(ctx, customers, []driver.ColumnChange{{Name: "full_name", NewName: "email", Type: "varchar(100)",
		Default: "'someone'", NotNull: true}}); err == nil || !strings.Contains(err.Error(), "already has") {
		t.Errorf("clash: %v", err)
	}
	if _, err := c.PlanStructure(ctx, customers, []driver.ColumnChange{{NewName: "x", Type: "int; DROP TABLE customers"}}); err == nil {
		t.Error("a bad type was taken")
	}
	if _, err := c.PlanStructure(ctx, customers, []driver.ColumnChange{{Name: "email", Type: "varchar(255)", NotNull: true}}); !errors.Is(err, driver.ErrNoChanges) {
		t.Errorf("no changes: %v", err)
	}
}
