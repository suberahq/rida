package clickhouse

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func TestTidy(t *testing.T) {
	got := tidy(`and(equals(__table1.kind, \'order\'_String), greater(__table2.amount, 3_UInt8))`)
	if got != "and(equals(kind, 'order'), greater(amount, 3))" {
		t.Error(got)
	}
}

func TestExplain(t *testing.T) {
	c, db := shop(t)
	ctx := context.Background()
	all(t, c, `CREATE TABLE big (id UInt64, customer_id UInt32, kind String, amount Float64, at DateTime)
		ENGINE = MergeTree PARTITION BY toYYYYMM(at) ORDER BY (customer_id, at)`)
	all(t, c, `INSERT INTO big SELECT number, number % 1000, if(number % 7 = 0, 'order', 'view'), number / 10,
		toDateTime('2026-01-01 00:00:00') + number * 10 FROM numbers(2000000)`)

	find := func(n driver.PlanNode, op string) *driver.PlanNode {
		var walk func(n *driver.PlanNode) *driver.PlanNode
		walk = func(n *driver.PlanNode) *driver.PlanNode {
			if n.Op == op {
				return n
			}
			for i := range n.Children {
				if f := walk(&n.Children[i]); f != nil {
					return f
				}
			}
			return nil
		}
		return walk(&n)
	}

	// The primary key narrows a filter on its first column.
	p, err := c.Explain(ctx, "SELECT kind, count() FROM big WHERE customer_id = ? GROUP BY kind ORDER BY kind", []any{5}, false, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	r := find(p.Root, "ReadFromMergeTree")
	if !p.NoShares || p.Analyzed || r == nil || r.Relation != "big" || r.Schema != db || !strings.HasPrefix(r.Index, "primary key") ||
		r.EstRows <= 0 || r.EstRows >= 2000000 || !strings.Contains(r.Cond, "equals(customer_id, 5)") || len(p.Findings) != 0 ||
		!strings.Contains(p.Raw, "PrimaryKey") || find(p.Root, "Expression") != nil {
		t.Errorf("narrowed %+v %+v", p, r)
	}
	if a := find(p.Root, "Aggregating"); a == nil || a.Label != "Aggregate" || a.Detail != "by kind" {
		t.Errorf("aggregate %+v", a)
	}

	// A filter the keys do not narrow reads the table whole.
	p, err = c.Explain(ctx, "SELECT id FROM big WHERE kind = 'order' AND amount > 3", nil, true, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	r = find(p.Root, "ReadFromMergeTree")
	if !p.Analyzed || p.ExecutionMs <= 0 || p.RowsRead != 2000000 || p.Root.Rows < 280000 || r == nil ||
		!strings.HasPrefix(r.Detail, "all ") || len(p.Findings) != 1 {
		t.Fatalf("whole %+v", p)
	}
	f := p.Findings[0]
	if f.Title != "Reads all of big" || !strings.Contains(f.Detail, "primary key (customer_id, at)") ||
		!strings.Contains(f.SQL, "ADD INDEX `big_kind_idx` `kind` TYPE bloom_filter GRANULARITY 4;") ||
		!strings.Contains(f.SQL, "MATERIALIZE INDEX `big_kind_idx`;") {
		t.Errorf("finding %+v", f)
	}

	// ClickHouse plans only SELECT.
	p, err = c.Explain(ctx, "INSERT INTO big SELECT * FROM big LIMIT 1", nil, true, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if p.Analyzed || !strings.Contains(p.NotRun, "only SELECT") || p.Root.Op != "INSERT" || !p.NoShares {
		t.Errorf("write %+v", p)
	}
	if rows, _ := all(t, c, "SELECT count() FROM big"); rows[0][0] != "2000000" {
		t.Errorf("the write ran: %v", rows)
	}
}
