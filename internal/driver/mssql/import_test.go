package mssql

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func sp(v string) *string { return &v }

func TestCheckImport(t *testing.T) {
	c, _ := shop(t)
	ctx := context.Background()
	customers := driver.Object{Schema: "dbo", Name: "customers", Kind: driver.KindTable}
	p, err := c.CheckImport(ctx, customers, driver.ImportRows{Columns: []string{"email", "name"}, Rows: [][]*string{
		{sp("new@example.com"), sp("New")},
		{sp("a@example.com"), sp("Ann again")},
		{sp("new@example.com"), sp("Twice")},
		{nil, sp("No email")},
		{sp("long@example.com"), sp(strings.Repeat("x", 101))},
	}, OnMatch: driver.ImportSkip})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(p.Match, ",") != "email" || p.Existing[1] != "id 1" || p.Duplicates[2] != 0 || len(p.Missing) != 0 {
		t.Errorf("match %+v", p)
	}
	if len(p.Problems) != 2 || p.Problems[0].Change != 3 || p.Problems[0].Column != "email" ||
		p.Problems[1].Change != 4 || p.Problems[1].Column != "name" {
		t.Errorf("problems %+v", p.Problems)
	}
	if len(p.Preview) != 2 || *p.Preview[0][0] != "new@example.com" {
		t.Errorf("preview %+v", p.Preview)
	}

	orders := driver.Object{Schema: "sales", Name: "orders", Kind: driver.KindTable}
	p, err = c.CheckImport(ctx, orders, driver.ImportRows{Columns: []string{"customer_id", "total", "placed_at"}, Rows: [][]*string{
		{sp("1"), sp("5"), sp("2026-01-02 03:04:05")},
		{sp("99"), sp("5"), sp("2026-01-02")},
		{sp("1"), sp("-1"), sp("2026-01-02")},
		{sp("1"), sp("5"), sp("not a date")},
		{sp("2"), sp("7.5"), sp("2026-02-03")},
		{sp("1"), sp("99999999999999"), sp("2026-02-03")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var probs []string
	for _, pr := range p.Problems {
		probs = append(probs, fmt.Sprintf("%d:%s", pr.Change, pr.Column))
	}
	if strings.Join(probs, " ") != "1:customer_id 2:total 3:placed_at 5:total" {
		t.Errorf("problems %v %+v", probs, p.Problems)
	}
	if len(p.Preview) != 2 || *p.Preview[0][2] != "2026-01-02 03:04:05" || *p.Preview[1][1] != "7.50" {
		t.Errorf("preview %v %v", *p.Preview[0][2], *p.Preview[1][1])
	}
	if rows, _ := all(t, c, "SELECT COUNT(*) FROM sales.orders"); rows[0][0] != "3" {
		t.Errorf("the check wrote: %v", rows)
	}
	p, err = c.CheckImport(ctx, orders, driver.ImportRows{Columns: []string{"total"}, Rows: [][]*string{{sp("1")}}})
	if err != nil || strings.Join(p.Missing, ",") != "customer_id,placed_at" || len(p.Problems) != 0 {
		t.Errorf("missing %+v %v", p, err)
	}
}

func TestApplyImport(t *testing.T) {
	c, _ := shop(t)
	ctx := context.Background()
	customers := driver.Object{Schema: "dbo", Name: "customers", Kind: driver.KindTable}
	opts := driver.ImportOptions{LockWait: time.Second}
	rows := [][]*string{{sp("a@example.com"), sp("Ann Updated")}, {sp("d@example.com"), sp("Dee")}, {nil, sp("bad")}}
	in := driver.ImportRows{Columns: []string{"email", "name"}, Rows: rows, OnMatch: driver.ImportStop}
	if _, err := c.ApplyImport(ctx, customers, in, opts); !errors.Is(err, driver.ErrImportMatches) {
		t.Fatalf("stop: %v", err)
	}
	in.OnMatch = driver.ImportUpdate
	res, err := c.ApplyImport(ctx, customers, in, opts)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(res.Added, res.Updated, res.Conflicts) != "[1] [0] []" || len(res.Undo) != 2 || !strings.HasPrefix(res.Statement, "INSERT INTO") {
		t.Fatalf("result %+v", res)
	}
	if got, _ := all(t, c, "SELECT email, name FROM dbo.customers ORDER BY id"); fmt.Sprint(got) !=
		"[[a@example.com Ann Updated] [b@example.com NULL] [c@example.com 50% off] [d@example.com Dee]]" {
		t.Errorf("rows %v", got)
	}
	for _, u := range res.Undo {
		all(t, c, u)
	}
	if got, _ := all(t, c, "SELECT email, name FROM dbo.customers ORDER BY id"); fmt.Sprint(got) !=
		"[[a@example.com Ann] [b@example.com NULL] [c@example.com 50% off]]" {
		t.Errorf("after undo %v", got)
	}

	var many [][]*string
	for i := 0; i < 1234; i++ {
		many = append(many, []*string{sp(fmt.Sprintf("u%d@example.com", i)), sp(fmt.Sprint("user ", i))})
	}
	res, err = c.ApplyImport(ctx, customers, driver.ImportRows{Columns: []string{"email", "name"}, Rows: many, OnMatch: driver.ImportSkip},
		driver.ImportOptions{LockWait: time.Second, OneTransaction: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Added) != 1234 || len(res.Undo) != 3 {
		t.Fatalf("many: %d added, %d undo", len(res.Added), len(res.Undo))
	}
	if got, _ := all(t, c, "SELECT COUNT(*) FROM dbo.customers WHERE email LIKE 'u%'"); got[0][0] != "1234" {
		t.Errorf("count %v", got)
	}
	for _, u := range res.Undo {
		all(t, c, u)
	}
	if got, _ := all(t, c, "SELECT COUNT(*) FROM dbo.customers"); got[0][0] != "3" {
		t.Errorf("after undo %v", got)
	}

	// Numbers given by hand, with the identity column imported.
	res, err = c.ApplyImport(ctx, customers, driver.ImportRows{Columns: []string{"id", "email"},
		Rows: [][]*string{{sp("500"), sp("five@example.com")}, {nil, sp("none@example.com")}}, OnMatch: driver.ImportSkip}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(res.Added) != "[0]" || len(res.Check.Problems) != 1 || res.Check.Problems[0].Change != 1 {
		t.Errorf("identity %+v", res)
	}
	if got, _ := all(t, c, "SELECT email FROM dbo.customers WHERE id = 500"); len(got) != 1 {
		t.Errorf("identity row %v", got)
	}
}
