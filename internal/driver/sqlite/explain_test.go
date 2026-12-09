package sqlite

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestExplain(t *testing.T) {
	c := open(t, shop(t), nil)
	ctx := context.Background()

	// A join on a column without an index, between tables SQLite has no
	// numbers for: it builds an index each time.
	for _, q := range []string{"CREATE TABLE shipments (id INTEGER PRIMARY KEY, order_ref INTEGER)", "CREATE TABLE refunds (id INTEGER PRIMARY KEY, ref INTEGER)"} {
		if _, err := c.conn.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	p, err := c.Explain(ctx, `SELECT r.id FROM refunds r JOIN shipments s ON s.order_ref = r.ref`, nil, false, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !p.NoShares || p.Analyzed || !strings.Contains(p.Raw, "SCAN r") || p.Root.Label != "The statement" || len(p.Root.Children) < 2 {
		t.Fatalf("plan %+v", p)
	}
	if p.Root.Children[0].Relation != "refunds" || p.Root.Children[0].Label != "SCAN r (refunds)" {
		t.Errorf("first step %+v", p.Root.Children[0])
	}
	var auto bool
	for _, f := range p.Findings {
		if strings.HasPrefix(f.Title, "Builds a temporary index on shipments") && f.SQL == `CREATE INDEX "shipments_order_ref_idx" ON "shipments" ("order_ref");` {
			auto = true
		}
	}
	if !auto {
		t.Errorf("findings %+v\n%s", p.Findings, p.Raw)
	}

	// A table read whole inside a join.
	p, err = c.Explain(ctx, `SELECT c.name, o.total FROM customers c JOIN orders o ON o.note = c.name`, nil, false, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Findings) != 1 || p.Findings[0].Title != "Reads all of orders for each row before it" || !strings.Contains(p.Findings[0].Detail, "reads all 4 of its rows") {
		t.Errorf("inner scan %+v\n%s", p.Findings, p.Raw)
	}

	// Analyzed, a read runs and is counted; a write is only planned.
	p, err = c.Explain(ctx, `SELECT * FROM orders WHERE status = ?1`, []any{"paid"}, true, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Analyzed || p.Root.Rows != 2 || p.ExecutionMs <= 0 || len(p.Findings) != 0 {
		t.Errorf("analyzed %+v", p)
	}
	p, err = c.Explain(ctx, `DELETE FROM orders WHERE id = 1`, nil, true, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if p.Analyzed || p.NotRun == "" {
		t.Errorf("write %+v", p)
	}
	var n int
	if err := c.conn.QueryRowContext(ctx, "SELECT count(*) FROM orders").Scan(&n); err != nil || n != 4 {
		t.Errorf("explaining a write changed data: %d %v", n, err)
	}
	if _, err := c.Explain(ctx, "EXPLAIN SELECT 1", nil, false, time.Second); err == nil {
		t.Error("explained an EXPLAIN")
	}
}

func TestTableAliases(t *testing.T) {
	got := tableAliases(`SELECT * FROM orders o JOIN "order items" AS i ON i.id = o.id LEFT JOIN customers WHERE x`)
	if got["o"] != "orders" || got["i"] != "order items" || got["customers"] != "customers" || got["WHERE"] != "" {
		t.Errorf("%v", got)
	}
}
