package redis

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/suberahq/rida/internal/driver"
)

func TestParse(t *testing.T) {
	words, err := parse("# a comment\n  HSET \"user:1\" name 'Ann O\\'Neil' bio \"line\\nnext \\x41\" json {\"a\":1}  \n")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, w := range words {
		got = append(got, w.text)
	}
	want := []string{"HSET", "user:1", "name", "Ann O'Neil", "bio", "line\nnext A", "json", `{"a":1}`}
	if !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
	for _, bad := range []string{"GET \"open", "GET 'a'b", "", "# only\n", "GET a\nGET b"} {
		if _, err := parse(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestBind(t *testing.T) {
	words, _ := parse(`HGET user:$1 $2 "$1"`)
	words = bind(words, []any{"42", int64(7)})
	if words[1].text != "user:42" || !words[2].bound || words[2].arg != int64(7) || words[3].text != "$1" {
		t.Errorf("%+v", words)
	}
}

func TestPatternOf(t *testing.T) {
	for key, want := range map[string]string{
		"customer:42":          "customer:*",
		"customer:42:tags":     "customer:*:tags",
		"session:9e3779b9a0b6": "session:*",
		"cache:/api/x?page=2":  "cache:*",
		"user:ann@example.com": "user:*",
		"stats:visits":         "stats:visits",
		"config":               "config",
		"12345":                "12345",
		"1:2":                  "1:2",
		"odd*key":              `odd\*key`,
		"v2:users:7":           "v2:users:*",
	} {
		if got := patternOf(key); got != want {
			t.Errorf("%s: %s, want %s", key, got, want)
		}
	}
	if !isTable("customer:*:tags") || isTable("customer*") || isTable("a:b") {
		t.Error("table patterns")
	}
	if isGlob(`odd\*key`) || !isGlob("a:*") || unescapeGlob(`odd\*key`) != "odd*key" {
		t.Error("glob")
	}
	if !natural("customer:2", "customer:10") || natural("b", "a") {
		t.Error("natural")
	}
}

func TestSelectRows(t *testing.T) {
	q, args, err := dialect{}.SelectRows(driver.Select{Name: "order:*", Columns: []string{"key", "total"}, Limit: 20,
		Filters: []driver.Filter{{Column: "status", Op: driver.OpEq, Value: "paid"}, {Column: "note", Op: driver.OpIsNull},
			{Column: "total", Op: driver.OpGt, Value: "100", Or: true}},
		Sort: []driver.SortKey{{Column: "total", Desc: true}}, OrderBy: []string{"key"}})
	if err != nil {
		t.Fatal(err)
	}
	want := `BROWSE "order:*" FIELDS "key" "total" WHERE "status" = $1 AND "note" IS NULL OR "total" > $2 SORT "total" DESC "key" LIMIT 20`
	if q != want || !slices.Equal(args, []any{"paid", "100"}) {
		t.Errorf("%s %v", q, args)
	}
	words, _ := parse(q)
	b, err := parseBrowse(bind(words, args))
	if err != nil {
		t.Fatal(err)
	}
	if b.pattern != "order:*" || len(b.groups) != 2 || len(b.groups[0]) != 2 || b.groups[1][0].value != "100" ||
		!slices.Equal(b.fields, []string{"key", "total"}) || len(b.sort) != 2 || !b.sort[0].Desc || b.limit != 20 {
		t.Errorf("%+v", b)
	}
	// A field called like a keyword is quoted, so it is a field.
	words, _ = parse(`BROWSE "x:*" WHERE "LIMIT" CONTAINS "a" SORT "WHERE"`)
	if b, err = parseBrowse(words); err != nil || b.groups[0][0].column != "LIMIT" || b.sort[0].Column != "WHERE" {
		t.Errorf("%+v %v", b, err)
	}
	for _, bad := range []string{`BROWSE`, `BROWSE "x" LIMIT many`, `BROWSE "x" WHERE "a" ~ 1`, `BROWSE "x" HAVING 1`} {
		words, _ := parse(bad)
		if _, err := parseBrowse(words); err == nil {
			t.Errorf("%s read", bad)
		}
	}
}

func TestObjectFields(t *testing.T) {
	fs, ok := objectFields(`{"b":"x","a":2,"c":1.5,"d":true,"e":null,"f":[1],"g":{"h":1},"at":"2026-01-02T03:04:05Z"}`)
	if !ok || len(fs) != 8 || fs[0].name != "b" || fs[1].typ != "integer" || fs[2].typ != "double" || fs[3].typ != "boolean" ||
		!fs[4].null || fs[5].value != "[1]" || fs[6].typ != "object" || fs[7].typ != "timestamp" {
		t.Errorf("%+v", fs)
	}
	if _, ok := objectFields("[1,2]"); ok {
		t.Error("an array has no fields")
	}
}

func TestReply(t *testing.T) {
	rows := func(s driver.RowStream) (cols []string, out [][]string) {
		for _, c := range s.Columns() {
			cols = append(cols, c.Name)
		}
		for s.Next() {
			var r []string
			for _, v := range s.Row() {
				if v == nil {
					r = append(r, "NULL")
				} else {
					r = append(r, string(v))
				}
			}
			out = append(out, r)
		}
		return cols, out
	}
	words := func(s string) []word { w, _ := parse(s); return w }
	cols, out := rows(reply("HGETALL", words("HGETALL x"), map[any]any{"b": "2", "a": "1"}, false))
	if !slices.Equal(cols, []string{"field", "value"}) || out[0][0] != "a" {
		t.Errorf("map %v %v", cols, out)
	}
	cols, out = rows(reply("SCAN", words("SCAN 0"), []any{"17", []any{"k1", "k2"}}, false))
	if !slices.Equal(cols, []string{"key"}) || len(out) != 2 {
		t.Errorf("scan %v %v", cols, out)
	}
	cols, out = rows(reply("ZRANGE", words("ZRANGE z 0 -1 WITHSCORES"), []any{[]any{"a", 1.5}}, false))
	if !slices.Equal(cols, []string{"member", "score"}) || out[0][1] != "1.5" {
		t.Errorf("zrange %v %v", cols, out)
	}
	cols, out = rows(reply("XRANGE", words("XRANGE s - +"), []any{[]any{"1-0", []any{"type", "a"}}, []any{"2-0", []any{"n", "1"}}}, false))
	if !slices.Equal(cols, []string{"id", "type", "n"}) || out[1][1] != "NULL" || out[1][2] != "1" {
		t.Errorf("xrange %v %v", cols, out)
	}
	cols, out = rows(reply("GET", words("GET x"), nil, false))
	if !slices.Equal(cols, []string{"value"}) || out[0][0] != "NULL" {
		t.Errorf("nil %v %v", cols, out)
	}
	s := reply("DEL", words("DEL a b"), int64(2), true)
	if s.Next() || s.Result().Tag != "DEL 2" || s.Result().RowsAffected != 2 {
		t.Errorf("write %+v", s.Result())
	}
}

// connect opens the dev Redis: make db-redis-up.
func connect(t *testing.T) *rdConn {
	t.Helper()
	if os.Getenv("RIDA_TEST_REDIS") != "1" {
		t.Skip("set RIDA_TEST_REDIS=1 to test against Redis")
	}
	c, err := rdDriver{}.Open(context.Background(), driver.ConnConfig{Host: "127.0.0.1", Port: 6379, User: "rida", Password: "rida"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c.(*rdConn)
}

func collect(t *testing.T) func(driver.RowStream, error) ([]string, [][]string) {
	return func(s driver.RowStream, err error) ([]string, [][]string) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return read(s)
	}
}

func read(s driver.RowStream) ([]string, [][]string) {
	var cols []string
	for _, c := range s.Columns() {
		cols = append(cols, c.Name)
	}
	var out [][]string
	for s.Next() {
		var r []string
		for _, v := range s.Row() {
			if v == nil {
				r = append(r, "NULL")
			} else {
				r = append(r, string(v))
			}
		}
		out = append(out, r)
	}
	return cols, out
}

func TestQuery(t *testing.T) {
	c := connect(t)
	ctx := context.Background()
	if !strings.HasPrefix(c.ServerVersion(), "8.") {
		t.Errorf("version %s", c.ServerVersion())
	}
	cols, rows := collect(t)(c.Query(ctx, "HGETALL order:7"))
	if !slices.Equal(cols, []string{"field", "value"}) || len(rows) != 5 {
		t.Errorf("hgetall %v %v", cols, rows)
	}
	_, rows = collect(t)(c.Query(ctx, "HGET customer:$1 name", "5"))
	if len(rows) != 1 || rows[0][0] != "Customer 5" {
		t.Errorf("bound %v", rows)
	}
	cols, rows = collect(t)(c.Query(ctx, "ZREVRANGE leaderboard 0 2 WITHSCORES"))
	if !slices.Equal(cols, []string{"member", "score"}) || len(rows) != 3 {
		t.Errorf("zrange %v %v", cols, rows)
	}
	cols, rows = collect(t)(c.Query(ctx, "XRANGE events - + COUNT 3"))
	if !slices.Equal(cols, []string{"id", "type", "customer_id"}) || len(rows) != 3 {
		t.Errorf("xrange %v %v", cols, rows)
	}
	cols, rows = collect(t)(c.Query(ctx, "SCAN 0 MATCH customer:1* COUNT 1000"))
	if cols[0] != "key" || len(rows) == 0 {
		t.Errorf("scan %v %d", cols, len(rows))
	}
	s, err := c.Query(ctx, "SET rida:test:x 1 EX 60")
	if err != nil || s.Next() || s.Result().Tag != "SET OK" {
		t.Errorf("set %v %+v", err, s)
	}
	if _, err := c.Query(ctx, "SELECT 1"); err == nil {
		t.Error("SELECT ran")
	}
	if err := c.SetReadOnly(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Query(ctx, "DEL rida:test:x"); !errors.Is(err, ErrWrites) {
		t.Errorf("read-only delete: %v", err)
	}
	if _, err := c.Query(ctx, "EVAL \"return 1\" 0"); !errors.Is(err, ErrWrites) {
		t.Errorf("read-only eval: %v", err)
	}
	if _, rows := collect(t)(c.Query(ctx, "GET rida:test:x")); rows[0][0] != "1" {
		t.Errorf("read-only get %v", rows)
	}
	_ = c.SetReadOnly(ctx, false)
	if s, err := c.Query(ctx, "DEL rida:test:x"); err != nil || s.Result().RowsAffected != 1 {
		t.Errorf("delete %v", err)
	}
}

func TestCatalog(t *testing.T) {
	c := connect(t)
	ctx := context.Background()
	objs, err := c.Objects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]driver.Object{}
	for _, o := range objs {
		byName[o.Name] = o
	}
	for name, n := range map[string]int64{"customer:*": 200, "order:*": 2000, "product:*": 20, "session:*": 50, "customer:*:tags": 100,
		"leaderboard": 1, "config": 1, "queue:emails": 1, "stats:visits": 1} {
		if o, ok := byName[name]; !ok || o.RowEstimate != n || o.Schema != "db0" {
			t.Errorf("%s: %+v", name, o)
		}
	}
	cols, err := c.Columns(ctx, byName["customer:*"])
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, col := range cols {
		names = append(names, col.Name)
	}
	if !slices.Equal(names, []string{"key", "type", "ttl", "country", "created_at", "email", "name"}) || !cols[0].PrimaryKey || cols[4].Type != "timestamp" {
		t.Errorf("customer columns %v %+v", names, cols)
	}
	cols, _ = c.Columns(ctx, byName["product:*"])
	names = nil
	for _, col := range cols {
		names = append(names, col.Name)
	}
	if !slices.Equal(names, []string{"key", "type", "ttl", "sku", "name", "price", "stock", "tags"}) {
		t.Errorf("product columns %v", names)
	}

	// The grid's first page: in key order, numbers as numbers.
	q, args, _ := dialect{}.SelectRows(driver.Select{Name: "customer:*", Limit: 3, OrderBy: []string{"key"}})
	_, rows := collect(t)(c.Query(ctx, q, args...))
	if len(rows) != 3 || rows[0][0] != "customer:1" || rows[2][0] != "customer:3" {
		t.Errorf("first page %v", rows)
	}
	q, args, _ = dialect{}.SelectRows(driver.Select{Name: "order:*", Columns: []string{"key", "total"}, Limit: 5,
		Filters: []driver.Filter{{Column: "status", Op: driver.OpEq, Value: "paid"}, {Column: "total", Op: driver.OpGe, Value: "500"}},
		Sort:    []driver.SortKey{{Column: "total", Desc: true}}})
	cols2, rows := collect(t)(c.Query(ctx, q, args...))
	if !slices.Equal(cols2, []string{"key", "total"}) || len(rows) == 0 || rows[0][1] < rows[len(rows)-1][1] {
		t.Errorf("filtered %v %v", cols2, rows)
	}
	for _, r := range rows {
		if r[1] < "500" {
			t.Errorf("total %s", r[1])
		}
	}
	_, rows = collect(t)(c.Query(ctx, `BROWSE "session:*" FIELDS key ttl customer_id WHERE customer_id = 9`))
	if len(rows) != 1 || rows[0][1] == "NULL" || rows[0][2] != "9" {
		t.Errorf("session %v", rows)
	}
	_, rows = collect(t)(c.Query(ctx, `BROWSE "leaderboard"`))
	if len(rows) != 1 || rows[0][4] != "50" {
		t.Errorf("leaderboard %v", rows)
	}

	counts, err := c.CountRows(ctx, []driver.Select{{Name: "customer:*"}, {Name: "order:*", Filters: []driver.Filter{{Column: "status", Op: driver.OpEq, Value: "paid"}}},
		{Name: "order:*"}}, 1000)
	if err != nil || !slices.Equal(counts, []int64{200, 500, 1001}) {
		t.Errorf("counts %v %v", counts, err)
	}
	ts, err := c.Structure(ctx, byName["order:*"])
	if err != nil || ts.RowEstimate != 2000 || len(ts.Columns) != 8 || ts.Columns[0].Keys[0] != "pk" {
		t.Errorf("structure %+v %v", ts, err)
	}
	info, err := c.Schema(ctx, "db0")
	if err != nil || len(info.Tables) != len(objs) || info.Tables[0].Size.TotalBytes <= 0 {
		t.Errorf("schema %d %v", len(info.Tables), err)
	}
	cols3, lrows, err := c.Lookup(ctx, driver.Select{Name: "customer:*", Columns: []string{"key", "name"}, Limit: 5,
		Filters: []driver.Filter{{Column: "country", Op: driver.OpEq, Value: "EE"}}})
	if err != nil || len(cols3) != 2 || len(lrows) != 5 {
		t.Errorf("lookup %v %v", lrows, err)
	}
}

func TestLogin(t *testing.T) {
	connect(t)
	ctx := context.Background()
	for _, tc := range []struct {
		cfg   driver.ConnConfig
		title string
	}{
		{driver.ConnConfig{Host: "127.0.0.1", Port: 6379, User: "rida", Password: "wrong"}, "Wrong password for rida"},
		{driver.ConnConfig{Host: "127.0.0.1", Port: 6379}, "Redis asks for a password"},
		{driver.ConnConfig{Host: "127.0.0.1", Port: 6379, User: "rida", Password: "rida", Database: "99"}, "There is no database 99"},
		{driver.ConnConfig{Host: "127.0.0.1", Port: 6379, User: "rida", Password: "rida", Database: "shop"}, "The database is a number"},
	} {
		_, err := rdDriver{}.Open(ctx, tc.cfg)
		if err == nil {
			t.Errorf("%s: connected", tc.title)
			continue
		}
		if a, ok := (rdDriver{}).ExplainLogin(err, tc.cfg); !ok || a.Title != tc.title {
			t.Errorf("%s: %+v %v", tc.title, a, err)
		}
	}
	// The default user's password alone.
	c, err := rdDriver{}.Open(ctx, driver.ConnConfig{Host: "127.0.0.1", Port: 6379, Password: "Rida-dev-1", Database: "1"})
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close(ctx)
}
