package mysql

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// mariaAnalyzed is ANALYZE FORMAT=JSON from MariaDB 11.4 for a join with
// stale statistics: 35 orders expected, 10,000 read.
const mariaAnalyzed = `{
  "query_optimization": {"r_total_time_ms": 0.557608862},
  "query_block": {
    "select_id": 1, "cost": 0.037837128, "r_loops": 1, "r_total_time_ms": 3.472296963,
    "filesort": {
      "sort_key": "count(0) desc", "r_loops": 1, "r_total_time_ms": 0.191930132, "r_output_rows": 3,
      "temporary_table": {
        "nested_loop": [
          {"table": {"table_name": "c", "access_type": "ALL", "possible_keys": ["PRIMARY"], "loops": 1, "r_loops": 1,
            "rows": 3, "r_rows": 3, "cost": 0.0113438, "r_table_time_ms": 0.005558952, "r_other_time_ms": 0.009320649,
            "filtered": 100, "r_filtered": 100}},
          {"block-nl-join": {
            "table": {"table_name": "o", "access_type": "ALL", "possible_keys": ["orders_customer", "orders_status"],
              "loops": 3, "r_loops": 1, "rows": 35, "r_rows": 10000, "cost": 0.026493328,
              "r_table_time_ms": 1.82141361, "r_other_time_ms": 0.684837808, "filtered": 31.4285717, "r_filtered": 20,
              "attached_condition": "o.` + "`status`" + ` = 'paid' and o.total > 100"},
            "buffer_type": "flat", "join_type": "BNL", "attached_condition": "o.customer_id = c.` + "`id`" + `",
            "r_loops": 3, "r_filtered": 33.33333333
          }}
        ]
      }
    }
  }
}`

func TestMariaPlan(t *testing.T) {
	sql := "SELECT c.name, count(*) FROM orders o JOIN customers c ON c.id = o.customer_id WHERE o.status = 'paid' AND o.total > 100 GROUP BY c.name ORDER BY 2 DESC"
	p, err := mariaPlan(mariaAnalyzed, sql, true)
	if err != nil {
		t.Fatal(err)
	}
	var labels []string
	walk(&p.Root, func(n *driver.PlanNode) { labels = append(labels, n.Label) })
	want := "Sort: count(0) desc|Temporary table|Nested loop join|Table scan on c|Join buffer (BNL): o.customer_id = c.`id`|" +
		"Filter: o.`status` = 'paid' and o.total > 100|Table scan on o"
	if strings.Join(labels, "|") != want {
		t.Fatalf("steps:\n%s", strings.Join(labels, "\n"))
	}
	scan := p.Root.Children[0].Children[0].Children[1].Children[0].Children[0]
	filter := p.Root.Children[0].Children[0].Children[1].Children[0]
	if scan.Relation != "orders" || scan.Rows != 10000 || scan.EstRows != 35 || filter.Rows != 2000 || filter.Removed != 8000 {
		t.Errorf("scan %+v\nfilter %+v", scan, filter)
	}
	if p.ExecutionMs < 3.4 || p.PlanningMs < 0.5 || p.RowsRead != 10003 || p.Slowest == "" {
		t.Errorf("plan %+v", p)
	}
	var titles []string
	for _, f := range p.Findings {
		titles = append(titles, f.Title+" "+f.SQL)
	}
	if got := strings.Join(titles, "|"); !strings.Contains(got, "Row estimate off on orders ANALYZE TABLE `orders`;") {
		t.Errorf("findings %s", got)
	}

	// Estimates only: no times, rows as the optimizer guessed.
	p, err = mariaPlan(`{"query_block": {"select_id": 1, "cost": 1.5, "table": {"table_name": "orders", "access_type": "ref",
		"key": "orders_status", "rows": 2500, "filtered": 100, "cost": 1.5}}}`, "SELECT * FROM orders WHERE status = 'paid'", false)
	if err != nil || p.Root.Label != "Index lookup on orders using orders_status" || p.Root.Detail != "about 2,500 rows · index orders_status" || p.TotalCost != 1.5 {
		t.Errorf("%+v %v", p.Root, err)
	}
	p, err = mariaPlan(`{"query_block": {"select_id": 1, "table": {"delete": 1, "table_name": "orders", "access_type": "ALL",
		"rows": 10000, "attached_condition": "orders.total < 1"}}}`, "DELETE FROM orders WHERE total < 1", false)
	if err != nil || p.Root.Label != "Delete orders" || p.Root.Children[0].Op != "Filter" {
		t.Errorf("%+v %v", p.Root, err)
	}
	p, err = mariaPlan(`{"query_block": {"select_id": 1, "nested_loop": [{"table": {"table_name": "o", "access_type": "ALL", "rows": 10, "r_loops": 1, "r_rows": 10}}],
		"subqueries": [{"subquery_cache": {"r_loops": 10, "r_hit_ratio": 70, "query_block": {"select_id": 2, "nested_loop": [{"table": {"table_name": "c",
		"access_type": "eq_ref", "key": "PRIMARY", "rows": 1, "r_loops": 3, "r_rows": 1}}]}}}]}}`, "SELECT o.id, (SELECT name FROM customers c WHERE c.id = o.customer_id) FROM orders o", true)
	if err != nil || len(p.Root.Children) != 2 || len(p.Root.Children[1].Children) != 1 ||
		p.Root.Children[1].Children[0].Label != "Single-row index lookup on c using PRIMARY" || p.Root.Children[1].Children[0].Notes[0] != "70% of runs answered from the cache" {
		t.Errorf("subquery %+v %v", p.Root, err)
	}
	if _, err := mariaPlan(`{"query_block": {"select_id": 1, "table": {"message": "Impossible WHERE"}}}`, "SELECT 1 FROM orders WHERE 1 = 0", false); err != nil {
		t.Error(err)
	}
}

// TestMariaExplain explains against the local MariaDB of make
// db-mariadb-up when RIDA_TEST_MARIADB=1.
func TestMariaExplain(t *testing.T) {
	if os.Getenv("RIDA_TEST_MARIADB") != "1" {
		t.Skip("set RIDA_TEST_MARIADB=1 to run against MariaDB (make db-mariadb-up)")
	}
	ctx := context.Background()
	conn, err := mysqlDriver{}.Open(ctx, driver.ConnConfig{Host: "127.0.0.1", Port: 3307, User: "rida", Password: "rida", Database: "rida", TLS: driver.TLSPrefer})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	c := conn.(*mysqlConn)
	if !c.mariadb {
		t.Fatalf("%s is not MariaDB", c.ServerVersion())
	}
	for _, sql := range []string{
		"SELECT c.name, count(*) FROM orders o JOIN customers c ON c.id = o.customer_id WHERE o.status = 'paid' GROUP BY c.name ORDER BY 2 DESC",
		"SELECT * FROM orders WHERE id IN (SELECT id FROM orders WHERE total > 400) UNION SELECT * FROM orders WHERE id = 1",
		"SELECT * FROM (SELECT customer_id, sum(total) AS s FROM orders GROUP BY customer_id) t WHERE s > 10",
		"SELECT * FROM paid_orders LIMIT 5",
		"SELECT id, row_number() OVER (PARTITION BY customer_id ORDER BY total) FROM orders",
	} {
		for _, analyze := range []bool{false, true} {
			p, err := c.Explain(ctx, sql, nil, analyze, 10*time.Second)
			if err != nil {
				t.Fatalf("%s: %v", sql, err)
			}
			if p.Analyzed != analyze || p.Root.Label == "" || (analyze && p.ExecutionMs <= 0) {
				t.Errorf("%s (analyze %v): %+v", sql, analyze, p)
			}
			reads := 0
			walk(&p.Root, func(n *driver.PlanNode) {
				if n.Label == "" {
					t.Errorf("a step without a label in %s", sql)
				}
				if strings.Contains(n.Label, " on ") {
					reads++
				}
			})
			if reads == 0 {
				t.Errorf("%s: no table read in %s", sql, p.Raw)
			}
		}
	}
	p, err := c.Explain(ctx, "DELETE FROM orders WHERE total < 0", nil, true, 10*time.Second)
	if err != nil || p.Analyzed || p.NotRun == "" || p.Root.Op != "Delete" {
		t.Errorf("delete: %+v %v", p.Root, err)
	}
	var n int
	if err := c.queryRow(ctx, "SELECT count(*) FROM orders", nil, &n); err != nil || n != 10000 {
		t.Errorf("orders %d %v", n, err)
	}
}
