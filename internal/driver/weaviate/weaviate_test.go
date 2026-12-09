package weaviate

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func TestLex(t *testing.T) {
	sel := firstSelection(`# a comment
	query Q { Get { latest: Article(limit: 2, where: {path: ["title"], operator: Like, valueText: "a}b"}) {
		title writtenBy { ... on Author { name } } _additional { id distance } geo { latitude }
	} } }`)
	if sel.op != "Get" || sel.key != "latest" || sel.class != "Article" {
		t.Errorf("%+v", sel)
	}
	want := []string{"title", "writtenBy", "_additional.id", "_additional.distance", "geo.latitude"}
	if !slices.Equal(sel.fields, want) {
		t.Errorf("fields %q", sel.fields)
	}
	ex := firstSelection(`{ Explore(nearVector: {vector: [1, 2]}) { beacon className } }`)
	if ex.op != "Explore" || !slices.Equal(ex.fields, []string{"beacon", "className"}) {
		t.Errorf("explore %+v", ex)
	}
	sel = selection{op: "Explore"}
	if raw := pick(map[string]json.RawMessage{"Explore": json.RawMessage(`[{"beacon": "b"}]`)}, &sel); string(raw) != `[{"beacon": "b"}]` {
		t.Errorf("pick explore %s", raw)
	}
	sel = selection{}
	if raw := pick(map[string]json.RawMessage{"Get": json.RawMessage(`{"B": [], "A": [{"x": 1}]}`)}, &sel); string(raw) != `[{"x": 1}]` || sel.class != "A" {
		t.Errorf("pick %s %+v", raw, sel)
	}
	if !looksGraphQL("  # x\n{ Get { A { b } } }") || looksGraphQL("SELECT 1") {
		t.Error("looksGraphQL")
	}
}

func TestSelectRows(t *testing.T) {
	q, args, err := dialect{}.SelectRows(driver.Select{
		Name: "Article", Columns: []string{"title", "_id"}, Limit: 50,
		Filters: []driver.Filter{
			{Column: "words", Op: driver.OpGt, Value: "1000"},
			{Column: "title", Op: driver.OpContains, Value: "wolves"},
			{Column: "_id", Op: driver.OpEq, Value: "x", Or: true},
		},
		Sort: []driver.SortKey{{Column: "words", Desc: true}}, OrderBy: []string{"_id"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{ Get { Article(limit: 50, where: {operator: Or, operands: [{operator: And, operands: [{path: ["words"], operator: GreaterThan, valueRida: $1}, {path: ["title"], operator: Like, valueText: $2}]}, {path: ["id"], operator: Equal, valueRida: $3}]}, sort: [{path: ["words"], order: desc}, {path: ["_id"], order: asc}]) { RIDA_SELECT(title _id) } } }`
	if q != want {
		t.Errorf("got  %s\nwant %s", q, want)
	}
	if !slices.Equal(args, []any{"1000", "*wolves*", "x"}) {
		t.Errorf("args %q", args)
	}
	if _, _, err := (dialect{}).SelectRows(driver.Select{Name: "A", Filters: []driver.Filter{{Column: "at", Op: driver.OpInLast, Value: "3 fortnights"}}}); !errors.Is(err, driver.ErrBadFilter) {
		t.Errorf("interval: %v", err)
	}
}

func TestLiteral(t *testing.T) {
	for _, c := range []struct {
		key  string
		v    any
		want string
	}{
		{"valueInt", "42", "42"}, {"valueNumber", "4.5", "4.5"}, {"valueBoolean", "TRUE", "true"},
		{"valueText", "4\"2", `"4\"2"`}, {"valueText", "42", `"42"`}, {"valueDate", "2026-12-08", `"2026-12-08T00:00:00Z"`},
		{"limit", "10", "10"}, {"valueInt", nil, "null"},
	} {
		got, err := literal(c.key, c.v)
		if err != nil || got != c.want {
			t.Errorf("%s %v: %s %v", c.key, c.v, got, err)
		}
	}
	if _, err := literal("valueInt", "4.5"); err == nil {
		t.Error("4.5 as an int")
	}
}

// open connects to the local Weaviate of make db-weaviate-up.
func open(t *testing.T) *wvConn {
	t.Helper()
	if os.Getenv("RIDA_TEST_WEAVIATE") != "1" {
		t.Skip("set RIDA_TEST_WEAVIATE=1 to test against Weaviate (make db-weaviate-up)")
	}
	conn, err := wvDriver{}.Open(context.Background(), config())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return conn.(*wvConn)
}

func config() driver.ConnConfig {
	return driver.ConnConfig{Host: "127.0.0.1", Port: 8080, Password: "rida", TLS: driver.TLSPrefer}
}

func read(t *testing.T, c *wvConn, q string, args ...any) ([]driver.Column, [][]string) {
	t.Helper()
	st, err := c.Query(context.Background(), q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer st.Close()
	var rows [][]string
	for st.Next() {
		var row []string
		for _, v := range st.Row() {
			if v == nil {
				row = append(row, "NULL")
			} else {
				row = append(row, string(v))
			}
		}
		rows = append(rows, row)
	}
	return st.Columns(), rows
}

func names(cols []driver.Column) []string {
	var out []string
	for _, c := range cols {
		out = append(out, c.Name)
	}
	return out
}

func TestQuery(t *testing.T) {
	c := open(t)
	if !strings.HasPrefix(c.ServerVersion(), "1.") {
		t.Errorf("version %q", c.ServerVersion())
	}
	cols, rows := read(t, c, `{ Get { Article(limit: 2, sort: [{path: ["words"], order: desc}]) {
		title words tags published featured writtenBy { ... on Author { name } } _additional { id } } } }`)
	if !slices.Equal(names(cols), []string{"title", "words", "tags", "published", "featured", "writtenBy", "_id"}) {
		t.Errorf("columns %q", names(cols))
	}
	if cols[1].Type != "int" || cols[6].Type != "uuid" || cols[5].Type != "→ Author" {
		t.Errorf("types %+v", cols)
	}
	if len(rows) != 2 || rows[0][0] != "On forests, part 81" || rows[0][1] != "3397" || rows[0][2] != `["travel","history"]` ||
		rows[0][3] != "2026-03-26T10:00:00Z" || rows[0][4] != "true" || rows[0][5] != `[{"name":"Bo Lind"}]` ||
		rows[0][6] != "00000000-0000-4000-8000-000000000081" {
		t.Errorf("rows %q", rows)
	}
	cols, rows = read(t, c, `{ Aggregate { Article(groupBy: ["featured"]) { groupedBy { value } meta { count } words { mean } } } }`)
	if !slices.Equal(names(cols), []string{"groupedBy.value", "meta.count", "words.mean"}) || len(rows) != 2 {
		t.Errorf("aggregate %q %q", names(cols), rows)
	}
	cols, rows = read(t, c, `{ Get { Article(nearVector: {vector: [0.9, 0.5, 0.1, 1]}, limit: 3) { title _additional { distance } } } }`)
	if len(rows) != 3 || cols[1].Name != "_distance" || cols[1].Type != "number" {
		t.Errorf("near %q %q", names(cols), rows)
	}
	if _, err := c.Query(context.Background(), "SELECT 1"); err == nil || !strings.Contains(err.Error(), "GraphQL") {
		t.Errorf("SQL: %v", err)
	}
	if _, err := c.Query(context.Background(), "{ Get { Nope { a } } }"); err == nil {
		t.Error("no such collection")
	}
	// Rida's own query, with typed values bound by the properties' types.
	q, args, err := dialect{}.SelectRows(driver.Select{Name: "Article", Limit: 5,
		Filters: []driver.Filter{{Column: "words", Op: driver.OpGe, Value: "3300"}, {Column: "featured", Op: driver.OpEq, Value: "false"},
			{Column: "published", Op: driver.OpGt, Value: "2026-01-01"}},
		Sort: []driver.SortKey{{Column: "words"}}, OrderBy: []string{"_id"}})
	if err != nil {
		t.Fatal(err)
	}
	cols, rows = read(t, c, q, args...)
	if names(cols)[0] != "_id" || names(cols)[1] != "title" || len(rows) == 0 || len(rows) > 5 {
		t.Fatalf("select %q %d", names(cols), len(rows))
	}
	if w := rows[0][4]; w < "3300" {
		t.Errorf("words %q", rows[0])
	}
	if ref := rows[0][len(rows[0])-1]; !strings.HasPrefix(ref, "00000000-0000-4000-8000-a") {
		t.Errorf("reference %q", ref)
	}
	_, rows = read(t, c, `{ Get { Article(where: {path: ["writtenBy", "Author", "name"], operator: Equal, valueRida: $1}, limit: 100) { title } } }`, "Bo Lind")
	if len(rows) != 60 {
		t.Errorf("by author: %d", len(rows))
	}
	if _, err := c.Query(context.Background(), q, "lots", "false", "2026-01-01"); err == nil || !strings.Contains(err.Error(), "whole number") {
		t.Errorf("bad value: %v", err)
	}
}

func TestCatalog(t *testing.T) {
	c := open(t)
	ctx := context.Background()
	objs, err := c.Objects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Note has tenants: acme and globex, and initech, which is cold.
	if len(objs) != 4 || objs[0].Name != "Article" || objs[0].RowEstimate != 300 || objs[1].RowEstimate != 5 || objs[0].Schema != Collections ||
		objs[2].Name != "Note/acme" || objs[2].RowEstimate != 20 || objs[3].Name != "Note/globex" || objs[3].RowEstimate != 10 {
		t.Fatalf("objects %+v", objs)
	}
	cols, err := c.Columns(ctx, objs[0])
	if err != nil {
		t.Fatal(err)
	}
	if cols[0].Name != "_id" || !cols[0].PrimaryKey || cols[len(cols)-1].References == nil || cols[len(cols)-1].References.Table != "Author" {
		t.Errorf("columns %+v", cols)
	}
	refs, err := c.References(ctx, objs[1])
	if err != nil || len(refs) != 1 || refs[0].Table != "Article" || refs[0].Name != "writtenBy" {
		t.Errorf("references %+v %v", refs, err)
	}
	info, err := c.Schema(ctx, Collections)
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Tables) != 3 || len(info.ForeignKeys) != 1 || !strings.Contains(info.Tables[0].DDL, `"class": "Article"`) ||
		info.Tables[2].Stats.LiveRows != 30 {
		t.Errorf("schema %+v", info)
	}
	ts, err := c.Structure(ctx, objs[0])
	if err != nil {
		t.Fatal(err)
	}
	if ts.RowEstimate != 300 || len(ts.Indexes) == 0 || ts.Indexes[0].Definition != "vector, hnsw, cosine" {
		t.Errorf("structure %+v", ts)
	}
	counts, err := c.CountRows(ctx, []driver.Select{
		{Name: "Article"},
		{Name: "Article", Filters: []driver.Filter{{Column: "featured", Op: driver.OpEq, Value: "true"}}},
		{Name: "Article", Filters: []driver.Filter{{Column: "published", Op: driver.OpInLast, Value: "100 years"}}},
	}, 1000)
	if err != nil || !slices.Equal(counts, []int64{300, 33, 300}) {
		t.Errorf("counts %v %v", counts, err)
	}
	cols2, rows, err := c.Lookup(ctx, driver.Select{Name: "Author", Columns: []string{"_id", "name"}, Filters: []driver.Filter{{Column: "country", Op: driver.OpEq, Value: "EE"}}, Limit: 10})
	if err != nil || len(cols2) != 2 || len(rows) != 2 {
		t.Errorf("lookup %v %v", rows, err)
	}
}

func TestLogin(t *testing.T) {
	open(t)
	cfg := config()
	cfg.Password = "wrong"
	_, err := wvDriver{}.Open(context.Background(), cfg)
	a, ok := wvDriver{}.ExplainLogin(err, cfg)
	if !ok || a.Title != "Wrong API key" {
		t.Errorf("wrong key: %v %+v", err, a)
	}
	cfg.Password = ""
	_, err = wvDriver{}.Open(context.Background(), cfg)
	if a, ok := (wvDriver{}).ExplainLogin(err, cfg); !ok || !strings.Contains(a.Title, "asks for an API key") {
		t.Errorf("no key: %v %+v", err, a)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond)
	if _, err := (wvDriver{}).Open(ctx, config()); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("cancelled: %v", err)
	}
}

// TestTenants reads a collection with tenants one tenant at a time.
func TestTenants(t *testing.T) {
	c := open(t)
	ctx := context.Background()
	note := driver.Object{Schema: Collections, Name: "Note/globex", Kind: driver.KindTable}
	cols, err := c.Columns(ctx, note)
	if err != nil || len(cols) != 3 || cols[1].Name != "text" {
		t.Fatalf("columns %+v %v", cols, err)
	}
	q, args, err := dialect{}.SelectRows(driver.Select{Name: "Note/globex", Limit: 50, OrderBy: []string{"text"},
		Filters: []driver.Filter{{Column: "pinned", Op: driver.OpEq, Value: "true"}}})
	if err != nil {
		t.Fatal(err)
	}
	st, err := c.Query(ctx, q, args...)
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for st.Next() {
		for i, col := range st.Columns() {
			if col.Name == "text" {
				texts = append(texts, string(st.Row()[i]))
			}
		}
	}
	if !slices.Equal(texts, []string{"Note 24 for globex", "Note 28 for globex"}) {
		t.Errorf("rows %v", texts)
	}
	counts, err := c.CountRows(ctx, []driver.Select{{Name: "Note/acme"}, {Name: "Note/acme", Filters: []driver.Filter{{Column: "pinned", Op: driver.OpEq, Value: "true"}}}}, 1000)
	if err != nil || !slices.Equal(counts, []int64{20, 5}) {
		t.Errorf("counts %v %v", counts, err)
	}
	if ts, err := c.Structure(ctx, note); err != nil || ts.RowEstimate != 10 {
		t.Errorf("structure %+v %v", ts, err)
	}
	if _, err := c.Query(ctx, "{ Get { Note(limit: 1) { text } } }"); err == nil || !strings.Contains(err.Error(), `Note(tenant: "…"`) {
		t.Errorf("no tenant: %v", err)
	}
}
