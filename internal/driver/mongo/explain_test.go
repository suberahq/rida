package mongo

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func explainOf(t *testing.T, c *mgConn, q string, analyze bool) driver.Plan {
	t.Helper()
	p, err := c.Explain(context.Background(), q, nil, analyze, 10*time.Second)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return p
}

func labels(n driver.PlanNode) []string {
	out := []string{n.Label}
	for _, c := range n.Children {
		out = append(out, labels(c)...)
	}
	return out
}

func TestExplain(t *testing.T) {
	c := connect(t)

	// An index scan, measured: each step lists what it returned.
	p := explainOf(t, c, `db.orders.find({status: "paid"}).sort({total: -1}).limit(5)`, true)
	got := strings.Join(labels(p.Root), " > ")
	if !p.Analyzed || !p.NoShares || p.Unit != "documents" || got != `Sort by {"total":-1} > Fetch documents from orders > Index scan on orders using status_1` {
		t.Fatalf("plan %s %+v", got, p)
	}
	ix := p.Root.Children[0].Children[0]
	if ix.Index != "status_1" || ix.Cond != `status ["paid", "paid"]` || ix.Rows != 2500 || ix.Notes[0] != "2,500 returned" {
		t.Errorf("index scan %+v", ix)
	}
	if p.Root.Rows != 5 || p.RowsRead != 2500 || !strings.Contains(p.Raw, `"winningPlan"`) || strings.Contains(p.Raw, "serverInfo") {
		t.Errorf("root %+v read %v", p.Root, p.RowsRead)
	}
	if len(p.Findings) != 1 || p.Findings[0].Title != "Sorted in memory" ||
		p.Findings[0].SQL != `db.getCollection("orders").createIndex({"status": 1, "total": -1})` {
		t.Errorf("findings %+v", p.Findings)
	}
	if _, err := parse(p.Findings[0].SQL); err != nil {
		t.Errorf("the shell does not read the fix: %v", err)
	}

	// A collection read whole for a filter that keeps nothing.
	p = explainOf(t, c, `db.orders.find({total: {$gt: 10}, note: "x"})`, false)
	if p.Analyzed || p.Root.Op != "COLLSCAN" || len(p.Findings) != 1 ||
		p.Findings[0].SQL != `db.getCollection("orders").createIndex({"note": 1, "total": 1})` {
		t.Errorf("scan %+v %+v", p.Root, p.Findings)
	}
	// Measured, a filter that keeps every document is not pointed out.
	p = explainOf(t, c, `db.orders.aggregate([{$match: {total: {$gt: 0}}}, {$group: {_id: "$status", n: {$sum: 1}}}, {$sort: {n: -1}}])`, true)
	if got := strings.Join(labels(p.Root), " > "); got != `Sort by {"n":-1} > Group > Collection scan on orders` || len(p.Findings) != 0 {
		t.Errorf("pipeline %s %+v", got, p.Findings)
	}

	// Writes are planned, not run. status_1 is partial, for paid orders
	// only, so another status reads the collection.
	p = explainOf(t, c, `db.orders.updateMany({status: "nothing"}, {$set: {a: 1}})`, true)
	if p.Analyzed || p.NotRun == "" || p.Root.Op != "UPDATE" || p.Root.Children[0].Op != "COLLSCAN" {
		t.Errorf("update %+v", p)
	}
	if n, _ := c.db.Collection("orders").CountDocuments(context.Background(), map[string]any{"a": 1}); n != 0 {
		t.Errorf("explain wrote %d documents", n)
	}
	p = explainOf(t, c, `db.orders.insertOne({a: 1})`, true)
	if !strings.Contains(p.NotRun, "plans only finds") || len(p.Root.Children) != 0 {
		t.Errorf("insert %+v", p)
	}
	p = explainOf(t, c, `db.orders.countDocuments({status: "paid"})`, true)
	if p.Root.Op != "COUNT" || p.Root.Rows != 2500 || p.Root.Children[0].Index != "status_1" {
		t.Errorf("count %+v", p.Root)
	}
}

func TestIndexKeys(t *testing.T) {
	for _, tc := range []struct{ q, want string }{
		{`db.o.find({a: 1, b: {$gt: 2}}).sort({c: -1})`, `{"a": 1, "c": -1, "b": 1}`},
		{`db.o.find({$and: [{a: {$in: [1, 2]}}, {b: {$lt: 3}}]})`, `{"a": 1, "b": 1}`},
		{`db.o.aggregate([{$match: {a: 1}}, {$sort: {d: 1}}])`, `{"a": 1, "d": 1}`},
		{`db.o.aggregate([{$match: {a: 1}}, {$group: {_id: "$a"}}, {$sort: {d: 1}}])`, `{"a": 1}`},
	} {
		st, err := parse(tc.q)
		if err != nil {
			t.Fatal(err)
		}
		got := createIndex("o", indexKeys(filterOf(st), sortOf(st)))
		if want := `db.getCollection("o").createIndex(` + tc.want + `)`; got != want {
			t.Errorf("%s: %s", tc.q, got)
		}
	}
}
