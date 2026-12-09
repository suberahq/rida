package mysql

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// analyzedTree is EXPLAIN ANALYZE's output from MySQL 8.4.
const analyzedTree = "-> Sort: `count(*)` DESC  (actual time=12.1..12.1 rows=3 loops=1)\n" +
	"    -> Table scan on <temporary>  (actual time=11.2..11.2 rows=3 loops=1)\n" +
	"        -> Aggregate using temporary table  (actual time=11.2..11.2 rows=3 loops=1)\n" +
	"            -> Nested loop inner join  (cost=1.77 rows=2.33) (actual time=3.25..9.18 rows=2480 loops=1)\n" +
	"                -> Filter: ((o.`status` = 'paid') and (o.total > 5.00))  (cost=0.95 rows=2.33) (actual time=2.25..7.15 rows=2480 loops=1)\n" +
	"                    -> Table scan on o  (cost=0.95 rows=7) (actual time=1.68..6.23 rows=10000 loops=1)\n" +
	"                -> Single-row index lookup on c using PRIMARY (id=o.customer_id)  (cost=0.293 rows=1) (actual time=422e-6..438e-6 rows=1 loops=2480)\n"

const query = "SELECT c.name, count(*) FROM orders o JOIN customers AS c ON c.id = o.customer_id WHERE o.status = 'paid' GROUP BY c.name ORDER BY 2 DESC"

func TestTreePlan(t *testing.T) {
	p, err := treePlan(analyzedTree, query, true)
	if err != nil {
		t.Fatal(err)
	}
	if p.Root.Op != "Sort" || p.Root.TotalMs != 12.1 || p.ExecutionMs != 12.1 {
		t.Errorf("root %+v", p.Root)
	}
	join := p.Root.Children[0].Children[0].Children[0]
	if join.Op != "Nested loop inner join" || len(join.Children) != 2 {
		t.Fatalf("join %+v", join)
	}
	filter, lookup := join.Children[0], join.Children[1]
	scan := filter.Children[0]
	if filter.Op != "Filter" || filter.Removed != 10000-2480 || !strings.Contains(filter.Cond, "status") {
		t.Errorf("filter %+v", filter)
	}
	if scan.Op != "Table scan" || scan.Relation != "orders" || scan.Rows != 10000 {
		t.Errorf("scan %+v", scan)
	}
	if lookup.Relation != "customers" || lookup.Index != "PRIMARY" || lookup.Loops != 2480 || lookup.Cond != "(id=o.customer_id)" {
		t.Errorf("lookup %+v", lookup)
	}
	var sum float64
	walk(&p.Root, func(n *driver.PlanNode) { sum += n.Share })
	if sum < 0.99 || sum > 1.01 || p.Slowest == "" {
		t.Errorf("shares add to %f, slowest %q", sum, p.Slowest)
	}
	// 7 rows expected, 10,000 read: the statistics are stale.
	if len(p.Findings) != 1 || p.Findings[0].SQL != "ANALYZE TABLE `orders`;" {
		t.Errorf("findings %+v", p.Findings)
	}
	if p.RowsRead != 10000+3+2480 {
		t.Errorf("rows read %v", p.RowsRead)
	}
}

func TestJSONPlan(t *testing.T) {
	raw := `{"query_block": {"select_id": 1, "table": {"update": true, "table_name": "orders", "access_type": "ALL",
		"rows_examined_per_scan": 10000, "filtered": "33.33", "attached_condition": "(rida.orders.total > 100.00)"}}}`
	p, err := jsonPlan(raw, "UPDATE orders SET total = 0 WHERE total > 100")
	if err != nil {
		t.Fatal(err)
	}
	if p.Root.Op != "Update" || p.TotalCost != 10000 || len(p.Root.Children) != 1 || p.Root.Children[0].Op != "Table scan" {
		t.Errorf("plan %+v", p)
	}
	if got := p.Root.Children[0].EstRows; got < 3332 || got > 3334 {
		t.Errorf("rows changed %v", got)
	}
}

func TestIndexColumns(t *testing.T) {
	got := indexColumns("((o.`status` = 'paid') and (o.total > 5.00) and (o.`customer_id` = 3))")
	if strings.Join(got, ",") != "status,customer_id,total" {
		t.Errorf("%v", got)
	}
}

func TestExplain(t *testing.T) {
	c, db := shop(t)
	ctx := context.Background()
	all(t, c, "CREATE TABLE big (id INT PRIMARY KEY, kind VARCHAR(10), n INT)")
	all(t, c, "SET SESSION cte_max_recursion_depth = 20000")
	all(t, c, "INSERT INTO big WITH RECURSIVE s (i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM s WHERE i < 20000) SELECT i, IF(i % 100 = 0, 'rare', 'common'), i % 7 FROM s")
	all(t, c, "ANALYZE TABLE big")

	p, err := c.Explain(ctx, "SELECT * FROM big WHERE kind = 'rare'", nil, false, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if p.Analyzed || p.TotalCost <= 0 || p.Root.Op != "Filter" || p.Root.Children[0].Relation != "big" {
		t.Errorf("estimate %+v", p)
	}
	p, err = c.Explain(ctx, "SELECT * FROM big WHERE kind = ?", []any{"rare"}, true, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Analyzed || p.Root.Rows != 200 || p.ExecutionMs <= 0 {
		t.Errorf("analyzed %+v", p.Root)
	}
	if len(p.Findings) == 0 || p.Findings[0].Title != "Full table scan on big" || p.Findings[0].SQL != "CREATE INDEX `big_kind` ON `big` (`kind`);" {
		t.Errorf("findings %+v", p.Findings)
	}
	// A write is planned, never run, even when running is asked for.
	p, err = c.Explain(ctx, "UPDATE big SET n = 0 WHERE n = 3", nil, true, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if p.Analyzed || p.NotRun == "" || p.Root.Op != "Update" || p.TotalCost < 10000 {
		t.Errorf("write %+v", p)
	}
	got, _ := all(t, c, "SELECT count(*) FROM big WHERE n = 0")
	if got[0][0] == "0" {
		t.Error("the write's plan ran it")
	}
	p, err = c.Explain(ctx, "DELETE FROM big WHERE id = 5", nil, false, 5*time.Second)
	if err != nil || p.Root.Op != "Delete" || changed(p) != 1 {
		t.Errorf("delete %+v %v", p, err)
	}
	if _, err := c.Explain(ctx, "EXPLAIN SELECT 1", nil, false, time.Second); err == nil {
		t.Error("explained an EXPLAIN")
	}
	all(t, c, "BEGIN")
	if _, err := c.Explain(ctx, "SELECT 1", nil, false, time.Second); !errors.Is(err, driver.ErrInTransaction) {
		t.Errorf("in a transaction: %v", err)
	}
	all(t, c, "ROLLBACK")
	_ = db
}

// changed is the rows a write's plan expects to change, as the core reads it.
func changed(p driver.Plan) float64 {
	if len(p.Root.Children) > 0 {
		return p.Root.Children[0].EstRows
	}
	return p.Root.EstRows
}
