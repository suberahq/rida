package mysql

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func s(v string) *string { return &v }

func TestCheckImport(t *testing.T) {
	c, db := shop(t)
	ctx := context.Background()
	customers := driver.Object{Schema: db, Name: "customers", Kind: driver.KindTable}
	p, err := c.CheckImport(ctx, customers, driver.ImportRows{Columns: []string{"email", "name"}, Rows: [][]*string{
		{s("new@example.com"), s("New")},
		{s("a@example.com"), s("Ann again")},
		{s("new@example.com"), s("Twice")},
		{nil, s("No email")},
		{s("long@example.com"), s(strings.Repeat("x", 101))},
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
	// Rows that update the table's are shown too.
	if len(p.Preview) != 2 || *p.Preview[0][0] != "new@example.com" || *p.Preview[1][1] != "Ann again" {
		t.Errorf("preview %+v", p.Preview)
	}

	// Values the server checks: a foreign key, a CHECK, a date.
	orders := driver.Object{Schema: db, Name: "orders", Kind: driver.KindTable}
	p, err = c.CheckImport(ctx, orders, driver.ImportRows{Columns: []string{"customer_id", "total", "placed_at"}, Rows: [][]*string{
		{s("1"), s("5"), s("2026-01-02 03:04:05")},
		{s("99"), s("5"), s("2026-01-02")},
		{s("1"), s("-1"), s("2026-01-02")},
		{s("1"), s("5"), s("not a date")},
		{s("2"), s("7.5"), s("2026-02-03")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var probs []string
	for _, pr := range p.Problems {
		probs = append(probs, fmt.Sprintf("%d:%s", pr.Change, pr.Column))
	}
	if strings.Join(probs, " ") != "1:customer_id 2: 3:placed_at" && strings.Join(probs, " ") != "1:customer_id 2:total 3:placed_at" {
		t.Errorf("problems %v %+v", probs, p.Problems)
	}
	if len(p.Preview) != 2 || *p.Preview[0][2] != "2026-01-02 03:04:05" || *p.Preview[1][1] != "7.50" {
		t.Errorf("preview %+v", p.Preview)
	}
	if rows, _ := all(t, c, "SELECT COUNT(*) FROM orders"); rows[0][0] != "3" {
		t.Errorf("the check wrote: %v", rows)
	}
	// A column that needs a value is missing from every row.
	p, err = c.CheckImport(ctx, orders, driver.ImportRows{Columns: []string{"total"}, Rows: [][]*string{{s("1")}}})
	if err != nil || strings.Join(p.Missing, ",") != "customer_id" || len(p.Problems) != 0 {
		t.Errorf("missing %+v %v", p, err)
	}
}

func TestApplyImport(t *testing.T) {
	c, db := shop(t)
	ctx := context.Background()
	customers := driver.Object{Schema: db, Name: "customers", Kind: driver.KindTable}
	opts := driver.ImportOptions{LockWait: time.Second}
	rows := [][]*string{{s("a@example.com"), s("Ann Updated")}, {s("d@example.com"), s("Dee")}, {nil, s("bad")}}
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
	got, _ := all(t, c, "SELECT email, name FROM customers ORDER BY id")
	if fmt.Sprint(got) != "[[a@example.com Ann Updated] [b@example.com NULL] [c@example.com 50% off] [d@example.com Dee]]" {
		t.Errorf("rows %v", got)
	}
	for _, u := range res.Undo {
		all(t, c, u)
	}
	got, _ = all(t, c, "SELECT email, name FROM customers ORDER BY id")
	if fmt.Sprint(got) != "[[a@example.com Ann] [b@example.com NULL] [c@example.com 50% off]]" {
		t.Errorf("after undo %v", got)
	}

	// Many rows, in batches, keyed by the server's ids.
	var many [][]*string
	for i := 0; i < 1234; i++ {
		many = append(many, []*string{s(fmt.Sprintf("u%d@example.com", i)), s(fmt.Sprint("user ", i))})
	}
	res, err = c.ApplyImport(ctx, customers, driver.ImportRows{Columns: []string{"email", "name"}, Rows: many, OnMatch: driver.ImportSkip},
		driver.ImportOptions{LockWait: time.Second, OneTransaction: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Added) != 1234 || len(res.Undo) != 3 {
		t.Fatalf("many: %d added, %d undo", len(res.Added), len(res.Undo))
	}
	got, _ = all(t, c, "SELECT COUNT(*), MIN(name) FROM customers WHERE email LIKE 'u%'")
	if got[0][0] != "1234" {
		t.Errorf("count %v", got)
	}
	for _, u := range res.Undo {
		all(t, c, u)
	}
	if got, _ = all(t, c, "SELECT COUNT(*) FROM customers"); got[0][0] != "3" {
		t.Errorf("after undo %v", got)
	}
	// Nothing left to write.
	if _, err := c.ApplyImport(ctx, customers, driver.ImportRows{Columns: []string{"email"}, Rows: [][]*string{{s("a@example.com")}},
		OnMatch: driver.ImportSkip}, opts); !errors.Is(err, driver.ErrImportNothing) {
		t.Errorf("nothing: %v", err)
	}
}
