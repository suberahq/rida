package mssql

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func TestTidy(t *testing.T) {
	for in, want := range map[string]string{
		"[rida].[sales].[orders].[note] as [o].[note] IS NULL": "note IS NULL",
		"[rida].[sales].[orders].[status]=[@p1]":               "status=@p1",
		"[rida].[sales].[orders].[total]>(5.00)":               "total>(5.00)",
		"[db].[dbo].[odd table].[a b]=N'x'":                    "[a b]=N'x'",
	} {
		if got := tidy(in); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
	if got := declare([]any{"x", int64(1), []byte{1}, nil}); got != "DECLARE @p1 nvarchar(4000), @p2 bigint, @p3 varbinary(max), @p4 nvarchar(4000);" {
		t.Errorf("declare %q", got)
	}
}

// labels lists a plan's steps by label.
func labels(n driver.PlanNode) []string {
	out := []string{n.Label}
	for _, c := range n.Children {
		out = append(out, labels(c)...)
	}
	return out
}

func find(n driver.PlanNode, f func(driver.PlanNode) bool) *driver.PlanNode {
	if f(n) {
		return &n
	}
	for _, c := range n.Children {
		if got := find(c, f); got != nil {
			return got
		}
	}
	return nil
}

func TestExplain(t *testing.T) {
	c, _ := shop(t)
	ctx := context.Background()

	// Planned only, with a parameter.
	p, err := c.Explain(ctx, "SELECT o.id, c.email FROM sales.orders o JOIN dbo.customers c ON c.id = o.customer_id WHERE o.status = @p1 ORDER BY o.total",
		[]any{"paid"}, false, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if p.Analyzed || p.TotalCost <= 0 || p.NoShares || p.Slowest == "" || !strings.Contains(p.Raw, "ShowPlanXML") {
		t.Errorf("plan %+v", p)
	}
	all := strings.Join(labels(p.Root), " | ")
	if !strings.Contains(all, "on sales.orders") || !strings.Contains(all, "on customers") {
		t.Errorf("steps %s", all)
	}
	if s := find(p.Root, func(n driver.PlanNode) bool { return n.Relation == "orders" && reads(n.Op) }); s == nil || !strings.Contains(s.Cond, "status") {
		t.Errorf("orders step %+v", s)
	}
	// The session is as it was: statements run again.
	if rows, _ := all2(t, c, "SELECT count(*) FROM sales.orders"); rows[0][0] != "3" {
		t.Errorf("after planning: %v", rows)
	}

	// A write is planned, never run, even when measuring is asked for.
	p, err = c.Explain(ctx, "UPDATE sales.orders SET total = total + 1 WHERE status = @p1", []any{"paid"}, true, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if p.Analyzed || p.NotRun == "" || find(p.Root, func(n driver.PlanNode) bool { return n.Op == "Update" }) == nil {
		t.Errorf("update %+v", p)
	}
	if rows, _ := all2(t, c, "SELECT sum(total) FROM sales.orders"); rows[0][0] != "118.50" {
		t.Errorf("the update ran: %v", rows)
	}

	// Measured: rows and loops of each step.
	p, err = c.Explain(ctx, "SELECT o.id, c.email FROM sales.orders o JOIN dbo.customers c ON c.id = o.customer_id WHERE o.status = @p1",
		[]any{"paid"}, true, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Analyzed || p.NotRun != "" || p.Root.Rows*p.Root.Loops != 2 || p.RowsRead == 0 {
		t.Errorf("measured %+v", p)
	}
	if c.InTransaction() {
		t.Error("left a transaction open")
	}
	all2(t, c, "BEGIN TRANSACTION")
	if _, err := c.Explain(ctx, "SELECT 1", nil, false, time.Second); err != driver.ErrInTransaction {
		t.Errorf("in a transaction: %v", err)
	}
	all2(t, c, "ROLLBACK TRANSACTION")
}

func TestExplainFindings(t *testing.T) {
	c, _ := shop(t)
	ctx := context.Background()
	all2(t, c, "CREATE TABLE dbo.events (id INT IDENTITY PRIMARY KEY, kind VARCHAR(20) NOT NULL, n INT NOT NULL)")
	all2(t, c, `WITH x AS (SELECT TOP (50000) ROW_NUMBER() OVER (ORDER BY (SELECT NULL)) AS i FROM sys.all_objects a CROSS JOIN sys.all_objects b)
		INSERT INTO dbo.events (kind, n) SELECT CASE WHEN i % 1000 = 0 THEN 'rare' ELSE 'common' END, i FROM x`)
	// A plain filter gets a trivial plan, for which SQL Server suggests
	// no index: the scan's filter does.
	p, err := c.Explain(ctx, "SELECT id, n FROM dbo.events WHERE kind = 'rare'", nil, true, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Findings) == 0 || p.Findings[0].Title != "Full scan on dbo.events" || p.Findings[0].SQL != "CREATE INDEX [events_kind] ON [dbo].[events] ([kind]);" {
		t.Errorf("findings %+v", p.Findings)
	}
	if p.RowsRead < 50000 || p.Root.Rows*p.Root.Loops != 50 {
		t.Errorf("read %v, kept %v", p.RowsRead, p.Root.Rows*p.Root.Loops)
	}
	// A fully optimized one: SQL Server says which index it misses.
	p, err = c.Explain(ctx, "SELECT e.n, c.email FROM dbo.events e JOIN dbo.customers c ON c.id = e.n WHERE e.kind = 'rare'", nil, false, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var index string
	for _, f := range p.Findings {
		if strings.HasPrefix(f.Title, "Missing index on dbo.events") {
			index = f.SQL
		}
	}
	if index != "CREATE INDEX [events_kind] ON [dbo].[events] ([kind]) INCLUDE ([n]);" {
		t.Errorf("missing index %q in %+v", index, p.Findings)
	}
}

// all2 runs a statement on c, failing the test on an error.
func all2(t *testing.T, c *msConn, q string) ([][]string, driver.Result) {
	t.Helper()
	return all(t, c, q)
}
