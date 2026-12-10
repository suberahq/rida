package weaviate

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/policy"
)

func ptr(s string) *string { return &s }

func run(t *testing.T, c *wvConn, stmt string) driver.RowStream {
	t.Helper()
	st, err := c.Query(context.Background(), stmt)
	if err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
	return st
}

const (
	editA = "00000000-0000-4000-8000-e00000000001"
	editB = "00000000-0000-4000-8000-e00000000002"
	ann   = "00000000-0000-4000-8000-a00000000001"
	bob   = "00000000-0000-4000-8000-a00000000002"
)

// editCollection makes a collection of two objects with vectors through
// REST statements, dropped afterwards.
func editCollection(t *testing.T, c *wvConn) {
	t.Helper()
	ctx := context.Background()
	_, _ = c.Query(ctx, "DELETE /v1/schema/RidaEdit")
	t.Cleanup(func() { _, _ = c.Query(context.Background(), "DELETE /v1/schema/RidaEdit") })
	run(t, c, `POST /v1/schema
{"class": "RidaEdit", "vectorizer": "none", "properties": [
  {"name": "title", "dataType": ["text"]}, {"name": "words", "dataType": ["int"]},
  {"name": "rating", "dataType": ["number"]}, {"name": "tags", "dataType": ["text[]"]},
  {"name": "published", "dataType": ["date"]}, {"name": "featured", "dataType": ["boolean"]},
  {"name": "writtenBy", "dataType": ["Author"]}]}`)
	run(t, c, `POST /v1/objects {"class": "RidaEdit", "id": "`+editA+`", "vector": [0.25, 0.5, 1],
 "properties": {"title": "First", "words": 120, "rating": 4.5, "tags": ["a", "b"], "published": "2026-03-01T09:30:00Z",
  "featured": true, "writtenBy": [{"beacon": "weaviate://localhost/Author/`+ann+`"}]}}`)
	st := run(t, c, `POST /v1/objects {"class": "RidaEdit", "id": "`+editB+`", "vector": [1, 0, 0], "properties": {"title": "Second", "words": 5}}`)
	if st.Result().Tag != "POST" || st.Result().RowsAffected != 1 || st.Columns()[0].Name != "id" {
		t.Errorf("insert answered %+v %+v", st.Result(), st.Columns())
	}
}

// gridRows reads the collection as the grid does, by _id.
func gridRows(t *testing.T, c *wvConn) map[string]map[string]*string {
	t.Helper()
	cols, rows, err := c.Lookup(context.Background(), driver.Select{Schema: Collections, Name: "RidaEdit", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]*string{}
	for _, r := range rows {
		m := map[string]*string{}
		for i, col := range cols {
			m[col.Name] = r[i]
		}
		out[*m["_id"]] = m
	}
	return out
}

func TestEditObjects(t *testing.T) {
	c := open(t)
	ctx := context.Background()
	editCollection(t, c)
	o := driver.Object{Schema: Collections, Name: "RidaEdit", Kind: driver.KindTable}
	before, _ := c.get(ctx, "RidaEdit", "", editA)
	grid := gridRows(t, c)
	a := grid[editA]
	if a == nil || *a["writtenBy"] != ann || *a["tags"] != `["a","b"]` {
		t.Fatalf("grid %v", a)
	}
	// What the grid shows is what the check reads over REST.
	cl, _ := c.class(ctx, "RidaEdit")
	for _, p := range cl.Properties {
		if !same(cellOf(p, before.Properties[p.Name]), a[p.Name]) {
			t.Errorf("%s: grid %v, REST %v", p.Name, show(a[p.Name]), show(cellOf(p, before.Properties[p.Name])))
		}
	}

	orig := func(row map[string]*string, cols ...string) map[string]*string {
		m := map[string]*string{}
		for _, c := range cols {
			m[c] = row[c]
		}
		return m
	}
	changes := []driver.RowChange{
		{Kind: driver.RowUpdate, Key: map[string]string{"_id": editA}, Values: map[string]*string{"words": ptr("130"), "tags": ptr(`["c"]`)},
			Original: orig(a, "words", "tags")},
		// Clearing a property, or setting a reference, replaces the
		// object, keeping its vector.
		{Kind: driver.RowUpdate, Key: map[string]string{"_id": editB}, Values: map[string]*string{"words": nil, "title": ptr("Second, again"), "writtenBy": ptr(bob)},
			Original: orig(grid[editB], "words", "title", "writtenBy")},
		{Kind: driver.RowInsert, Values: map[string]*string{"title": ptr("Third"), "rating": ptr("2"), "published": ptr("2026-05-01T00:00:00Z")}},
	}
	plan, err := c.CheckRows(ctx, o, changes)
	if err != nil || len(plan.Problems) != 0 {
		t.Fatalf("check: %v %+v", err, plan.Problems)
	}
	if want := `PATCH /v1/objects/RidaEdit/` + editA + ` {"class":"RidaEdit","id":"` + editA + `","properties":{"tags":["c"],"words":130}}`; plan.Statements[0] != want {
		t.Errorf("statement:\n%s\nwant\n%s", plan.Statements[0], want)
	}
	if !strings.HasPrefix(plan.Statements[1], "PUT /v1/objects/RidaEdit/"+editB+" ") || !strings.Contains(plan.Statements[1], `"vector":[1,0,0]`) {
		t.Errorf("put %s", plan.Statements[1])
	}
	for _, s := range plan.Statements {
		if st := policy.ClassifyIn(policy.GraphQL, s); len(st) != 1 || st[0].Kind != policy.KindWrite {
			t.Errorf("%s reads as %+v", s, st)
		}
	}
	res, err := c.ApplyRows(ctx, o, changes, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	now := gridRows(t, c)
	if a := now[editA]; *a["words"] != "130" || *a["tags"] != `["c"]` || *a["writtenBy"] != ann || *a["title"] != "First" {
		t.Errorf("A words=%s tags=%s by=%s title=%s", show(a["words"]), show(a["tags"]), show(a["writtenBy"]), show(a["title"]))
	}
	b, _ := c.get(ctx, "RidaEdit", "", editB)
	if b.Properties["words"] != nil || string(b.Properties["title"]) != `"Second, again"` || string(b.Vector) != "[1,0,0]" ||
		*cellOf(property{DataType: []string{"Author"}}, b.Properties["writtenBy"]) != bob {
		t.Errorf("B %s %s", b.whole(), b.Vector)
	}
	if len(now) != 3 || len(res.Applied) != 3 || len(res.Applied[2].Key["_id"]) != 36 {
		t.Errorf("%d objects; applied %+v", len(now), res.Applied)
	}
	a2, _ := c.get(ctx, "RidaEdit", "", editA)
	if string(a2.Vector) != string(before.Vector) {
		t.Errorf("the merge changed the vector: %s", a2.Vector)
	}

	// The undo script, run through Rida, puts each object back whole.
	for _, s := range res.Undo {
		run(t, c, s)
	}
	after := gridRows(t, c)
	if len(after) != 2 {
		t.Fatalf("%d objects after undo", len(after))
	}
	for id, row := range grid {
		for k, v := range row {
			if !same(after[id][k], v) {
				t.Errorf("%s %s: %v, was %v", id, k, show(after[id][k]), show(v))
			}
		}
	}
	a3, _ := c.get(ctx, "RidaEdit", "", editA)
	if string(a3.Vector) != string(before.Vector) {
		t.Error("undo lost the vector")
	}

	// A delete, put back by its undo with its vector.
	res, err = c.ApplyRows(ctx, o, []driver.RowChange{{Kind: driver.RowDelete, Key: map[string]string{"_id": editB}, Original: after[editB]}}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.Applied != nil {
		t.Error("an object with a vector was kept for undo from its cells")
	}
	run(t, c, res.Undo[0])
	if b, _ := c.get(ctx, "RidaEdit", "", editB); b == nil || string(b.Vector) != "[1,0,0]" {
		t.Errorf("restored %v", b)
	}
}

func TestEditObjectsProblems(t *testing.T) {
	c := open(t)
	ctx := context.Background()
	editCollection(t, c)
	o := driver.Object{Schema: Collections, Name: "RidaEdit", Kind: driver.KindTable}
	plan, err := c.CheckRows(ctx, o, []driver.RowChange{
		{Kind: driver.RowUpdate, Key: map[string]string{"_id": editA}, Values: map[string]*string{"words": ptr("12.5"), "tags": ptr("c"),
			"published": ptr("yesterday"), "writtenBy": ptr("nobody"), "_id": ptr(editB), "nothing": ptr("x"), "_distance": ptr("0")},
			Original: map[string]*string{"words": ptr("999")}},
		{Kind: driver.RowDelete, Key: map[string]string{"_id": "00000000-0000-4000-8000-e00000000009"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range plan.Problems {
		got = append(got, p.Column+": "+p.Message)
	}
	for _, w := range []string{
		`words: "12.5" is not a whole number`,
		"tags: A text[] is written as a JSON list: [ … ]",
		`published: "yesterday" is not a date and time, such as 2026-03-01T09:30:00Z`,
		`writtenBy: "nobody" is not an object's id`,
		"_id: An object's id cannot change; add a copy with the new id and delete this one",
		"nothing: The collection has no property nothing; add it in the structure first",
		"_distance: _distance is worked out by Weaviate, not kept in the object, so it cannot be changed",
		": The object was changed since it was read; read it again to edit it",
		": No object has this id any more; it was deleted since it was read",
	} {
		found := false
		for _, g := range got {
			found = found || g == w
		}
		if !found {
			t.Errorf("no problem %q in\n%s", w, strings.Join(got, "\n"))
		}
	}
	if _, err := c.CheckRows(ctx, driver.Object{Name: "Note"}, nil); err == nil || !strings.Contains(err.Error(), "tenant") {
		t.Errorf("tenants: %v", err)
	}
}

func TestRESTStatements(t *testing.T) {
	c := open(t)
	ctx := context.Background()
	st := run(t, c, "GET /v1/objects/Article/00000000-0000-4000-8000-000000000001")
	if cols := st.Columns(); cols[0].Name != "id" || cols[1].Name != "class" || !st.Next() {
		t.Errorf("columns %+v", cols)
	}
	if err := c.SetReadOnly(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Query(ctx, "DELETE /v1/objects/Article/00000000-0000-4000-8000-000000000001"); !errors.Is(err, ErrWrites) {
		t.Errorf("read-only delete: %v", err)
	}
	run(t, c, "GET /v1/schema/Article")
	_ = c.SetReadOnly(ctx, false)
	if _, _, _, err := c.QueryReadOnly(ctx, "PATCH /v1/objects/Article/x {}", nil, 10, time.Second); !errors.Is(err, ErrWrites) {
		t.Errorf("QueryReadOnly patch: %v", err)
	}
	if _, err := c.Query(ctx, "POST /v1/objects {not json"); err == nil || !strings.Contains(err.Error(), "not valid JSON") {
		t.Errorf("bad body: %v", err)
	}
}

func show(s *string) string {
	if s == nil {
		return "NULL"
	}
	return *s
}
