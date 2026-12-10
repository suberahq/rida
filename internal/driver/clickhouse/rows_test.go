package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func TestEditRows(t *testing.T) {
	c, db := shop(t)
	ctx := context.Background()
	customers := driver.Object{Schema: db, Name: "customers", Kind: driver.KindTable}
	events := driver.Object{Schema: db, Name: "events", Kind: driver.KindTable}
	tab := "50% off\ttab"

	// What cannot be done is found before anything is sent.
	p, err := c.CheckRows(ctx, customers, []driver.RowChange{
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "1"}, Values: map[string]*string{"name": sp("Annie")}, Original: map[string]*string{"name": sp("Ann")}},
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "1"}, Values: map[string]*string{"id": sp("9")}, Original: map[string]*string{"id": sp("1")}},
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "2"}, Values: map[string]*string{"name": sp("x")}, Original: map[string]*string{"name": sp("not this")}},
		{Kind: driver.RowInsert, Values: map[string]*string{"id": sp("4"), "plan": sp("team")}},
		{Kind: driver.RowInsert, Values: map[string]*string{"id": sp("x")}},
		{Kind: driver.RowInsert, Values: map[string]*string{"id": sp("5"), "plan": nil}},
		{Kind: driver.RowInsert, Values: map[string]*string{"id": sp("99999999999")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var probs []string
	for _, pr := range p.Problems {
		probs = append(probs, fmt.Sprintf("%d:%s", pr.Change, pr.Column))
	}
	if strings.Join(probs, " ") != "1:id 2: 3:plan 4:id 5:plan 6:id" {
		t.Errorf("problems %v %+v", probs, p.Problems)
	}
	if p.Statements[0] != "ALTER TABLE `"+db+"`.`customers` UPDATE `name` = 'Annie' WHERE `id` = 1 AND `name` = 'Ann' SETTINGS mutations_sync = 2;" {
		t.Errorf("statement %s", p.Statements[0])
	}

	// An update, an insert and a delete, then their undo.
	changes := []driver.RowChange{
		{Kind: driver.RowUpdate, Key: map[string]string{"id": "1"}, Values: map[string]*string{"name": sp("Annie")}, Original: map[string]*string{"name": sp("Ann")}},
		{Kind: driver.RowInsert, Values: map[string]*string{"id": sp("4"), "name": sp("Dee"), "plan": sp("it's pro")}},
		{Kind: driver.RowDelete, Key: map[string]string{"id": "3"}, Original: map[string]*string{"id": sp("3"), "name": &tab, "plan": sp("free")}},
	}
	res, err := c.ApplyRows(ctx, customers, changes, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := all(t, c, "SELECT id, name, plan FROM customers ORDER BY id"); fmt.Sprint(got) != "[[1 Annie free] [2 NULL free] [4 Dee it's pro]]" {
		t.Errorf("rows %v", got)
	}
	if len(res.Applied) != 3 || len(res.Undo) != 3 || !strings.HasPrefix(res.Undo[0], "INSERT INTO") {
		t.Fatalf("result %+v", res)
	}
	for _, u := range res.Undo {
		all(t, c, strings.TrimSuffix(u, ";"))
	}
	if got, _ := all(t, c, "SELECT id, name, plan FROM customers ORDER BY id"); fmt.Sprint(got) != "[[1 Ann free] [2 NULL free] [3 50% off\ttab free]]" {
		t.Errorf("after undo %v", got)
	}

	// Two rows alike cannot be told apart.
	all(t, c, "INSERT INTO customers (id, name) VALUES (1, 'Ann')")
	_, err = c.ApplyRows(ctx, customers, changes[:1], time.Second)
	if !errors.Is(err, driver.ErrRowProblems) {
		t.Errorf("twins: %v", err)
	}

	// An insert reaches the materialized view; updates are said not to.
	p, err = c.CheckRows(ctx, events, []driver.RowChange{
		{Kind: driver.RowInsert, Values: map[string]*string{"id": sp("9"), "customer_id": sp("2"), "kind": sp("order"), "amount": sp("1.5"), "tags": sp("['z']")}},
		{Kind: driver.RowUpdate, Key: map[string]string{"customer_id": "1", "at": "2000-01-01 00:00:00"}, Values: map[string]*string{"kind": sp("x")}, Original: map[string]*string{"kind": sp("order")}},
	})
	if err != nil || fmt.Sprint(p.Triggers) != "[totals_mv (materialized view, on insert)]" || len(p.Effects) != 2 || len(p.Problems) != 1 {
		t.Errorf("events %+v %v", p, err)
	}
	// A view's rows are not a table's.
	if _, err := c.CheckRows(ctx, driver.Object{Schema: db, Name: "orders", Kind: driver.KindView}, nil); err == nil {
		t.Error("a view's rows")
	}
}

func TestRowErrorSaved(t *testing.T) {
	err := &driver.RowError{Change: 2, Err: driver.ErrRowChanged, Saved: 2}
	if !strings.HasSuffix(err.Error(), "so the 2 before it were saved") {
		t.Error(err)
	}
}
