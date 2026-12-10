package clickhouse

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/suberahq/rida/internal/driver"
)

func sp(v string) *string { return &v }

func TestImport(t *testing.T) {
	c, db := shop(t)
	ctx := context.Background()
	events := driver.Object{Schema: db, Name: "events", Kind: driver.KindTable}
	in := driver.ImportRows{Columns: []string{"id", "customer_id", "kind", "amount", "tags", "at"}, Rows: [][]*string{
		{sp("10"), sp("1"), sp("order"), sp("5.5"), sp("['x']"), sp("2026-01-02 03:04:05")},
		{sp("11"), sp("1"), sp("order"), sp("-1"), sp("[]"), sp("2026-01-02")},
		{sp("12"), sp("x"), sp("order"), sp("1"), sp("[]"), sp("2026-01-02")},
		{sp("13"), sp("1"), sp("order"), sp("1"), sp("not an array"), sp("2026-01-02")},
		{sp("14"), sp("1"), sp("order"), sp("1"), sp("[]"), nil},
		{sp("15"), sp("5000000000"), sp("order"), sp("1"), sp("[]"), sp("2026-01-02")},
		{sp("16"), sp("2"), sp("view\twith a tab"), sp("2.25"), sp("['a','b']"), sp("2026-02-03")},
	}}
	p, err := c.CheckImport(ctx, events, in)
	if err != nil {
		t.Fatal(err)
	}
	var probs []string
	for _, pr := range p.Problems {
		probs = append(probs, fmt.Sprintf("%d:%s", pr.Change, pr.Column))
	}
	if strings.Join(probs, " ") != "1:amount 2:customer_id 3:tags 4:at 5:customer_id" {
		t.Errorf("problems %v %+v", probs, p.Problems)
	}
	if p.Problems[0].Message != "Breaks the check positive: amount >= 0." || p.Problems[4].Message != "Out of range for customer_id (UInt32)." {
		t.Errorf("messages %+v", p.Problems)
	}
	if len(p.Match) != 0 || len(p.Missing) != 0 || p.NoUndo == "" || fmt.Sprint(p.Triggers) != "["+db+".totals_mv (materialized view)]" {
		t.Errorf("check %+v", p)
	}
	if len(p.Preview) != 2 || *p.Preview[0][3] != "5.50" || *p.Preview[1][2] != "view\twith a tab" || *p.Preview[1][4] != "['a','b']" {
		for _, r := range p.Preview {
			for _, v := range r {
				t.Logf("preview %q", str(v))
			}
		}
		t.Error("preview")
	}
	if got, _ := all(t, c, "SELECT count() FROM events"); got[0][0] != "3" {
		t.Errorf("the check wrote: %v", got)
	}

	res, err := c.ApplyImport(ctx, events, in, driver.ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(res.Added) != "[0 6]" || len(res.Undo) != 0 || !strings.HasPrefix(res.Statement, "INSERT INTO") {
		t.Errorf("result %+v", res)
	}
	if got, _ := all(t, c, "SELECT id, amount, tags FROM events WHERE id >= 10 ORDER BY id"); fmt.Sprint(got) != "[[10 5.50 ['x']] [16 2.25 ['a','b']]]" {
		t.Errorf("rows %v", got)
	}
	if got, _ := all(t, c, "SELECT sum(amount) FROM totals WHERE customer_id = 2"); got[0][0] != "9.25" {
		t.Errorf("the view got %v", got)
	}

	// An enum value the type does not have, and many rows in batches.
	customers := driver.Object{Schema: db, Name: "customers", Kind: driver.KindTable}
	rows := [][]*string{{sp("4"), sp("Dee"), sp("nope")}}
	for i := 0; i < 12000; i++ {
		rows = append(rows, []*string{sp(fmt.Sprint(100 + i)), nil, sp("it's pro")})
	}
	res, err = c.ApplyImport(ctx, customers, driver.ImportRows{Columns: []string{"id", "name", "plan"}, Rows: rows}, driver.ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Added) != 12000 || len(res.Check.Problems) != 1 || res.Check.Problems[0].Column != "plan" {
		t.Errorf("many: %d added, %+v", len(res.Added), res.Check.Problems)
	}
	if got, _ := all(t, c, "SELECT count() FROM customers WHERE plan = 'it''s pro'"); got[0][0] != "12000" {
		t.Errorf("count %v", got)
	}
	// A view is not a table to write to.
	if _, err := c.CheckImport(ctx, driver.Object{Schema: db, Name: "orders", Kind: driver.KindView},
		driver.ImportRows{Columns: []string{"id"}, Rows: [][]*string{{sp("1")}}}); err == nil {
		t.Error("imported into a view")
	}
}
