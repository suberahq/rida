package postgres

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func TestLookup(t *testing.T) {
	c := open(t)
	lc := c.(driver.LookupConn)
	ctx := context.Background()
	s := "rida_lookup_test_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	run := func(sql string) {
		t.Helper()
		collect(t, mustQuery(t, c, strings.ReplaceAll(sql, "S.", s+".")))
	}
	run(`CREATE SCHEMA ` + s)
	t.Cleanup(func() { run(`DROP SCHEMA ` + s + ` CASCADE`) })
	run(`CREATE TABLE S.customers (id int PRIMARY KEY, email text, name text)`)
	run(`INSERT INTO S.customers VALUES (9921, 'm.tamm@example.com', 'M. Tamm'), (4410, 'tammik@example.com', 'K. Tammik'),
		(7712, 'e.saar@example.com', 'E. Tamme'), (1, 'a.berg@example.com', NULL)`)

	sel := driver.Select{
		Schema: s, Name: "customers", Columns: []string{"id", "email", "name"},
		Filters: []driver.Filter{
			{Column: "email", Op: driver.OpContains, Value: "tamm"},
			{Column: "name", Op: driver.OpContains, Value: "tamm", Or: true},
		},
		OrderBy: []string{"id"}, Limit: 10,
	}
	cols, rows, err := lc.Lookup(ctx, sel)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rows {
		got = append(got, *r[0])
	}
	if len(cols) != 3 || cols[1].Name != "email" || strings.Join(got, ",") != "4410,7712,9921" {
		t.Errorf("columns %+v, ids %v", cols, got)
	}
	sel.Filters, sel.Limit = nil, 2
	if _, rows, err = lc.Lookup(ctx, sel); err != nil || len(rows) != 2 || rows[0][2] != nil {
		t.Errorf("first two: %v, %v", rows, err)
	}
	// Nothing stays open after a lookup.
	run(`BEGIN`)
	if _, _, err := lc.Lookup(ctx, sel); !errors.Is(err, driver.ErrInTransaction) {
		t.Errorf("inside a transaction: %v", err)
	}
	run(`ROLLBACK`)
}
