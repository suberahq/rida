package mongo

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/suberahq/rida/internal/driver"
)

func TestParse(t *testing.T) {
	st, err := parse(`// paid orders
	db.orders.find({status: 'paid', total: {$gt: NumberDecimal("100.5")}, _id: ObjectId("000000000000000000000001"),
		at: {$gte: ISODate("2026-01-02")}, "items.qty": {$in: [1, 2, 3000000000]}, note: /gift\/wrap/i, n: -1.5e2, x: null},
		{number: 1}).sort({at: -1}).limit(5);`)
	if err != nil {
		t.Fatal(err)
	}
	if st.coll != "orders" || st.method != "find" || len(st.args) != 2 || len(st.chain) != 2 || st.chain[1].name != "limit" {
		t.Fatalf("%+v", st)
	}
	f := st.args[0].(bson.D)
	if f[0].Value != "paid" || f[2].Value.(bson.ObjectID).Hex() != "000000000000000000000001" {
		t.Errorf("filter %v", f)
	}
	in := f[4].Value.(bson.D)[0].Value.(bson.A)
	if in[0] != int32(1) || in[2] != int64(3000000000) {
		t.Errorf("numbers %#v", in)
	}
	if re := f[5].Value.(bson.Regex); re.Pattern != `gift\/wrap` || re.Options != "i" {
		t.Errorf("regex %#v", re)
	}
	if f[6].Value != -150.0 || f[7].Value != nil {
		t.Errorf("number %v %v", f[6].Value, f[7].Value)
	}
	for q, want := range map[string]string{
		`db.getCollection("a.b").find()`:                     "a.b",
		`db["weird name"].countDocuments({})`:                "weird name",
		`db.a.b.find()`:                                      "a.b",
		`db.orders.aggregate([{$match: {x: $1}}]).toArray()`: "orders",
	} {
		if st, err := parse(q); err != nil || st.coll != want {
			t.Errorf("%s: %+v %v", q, st, err)
		}
	}
	for _, bad := range []string{"SELECT 1", "db.orders.find({a: b})", "db.orders.find({a: 1}", "db.orders", "db.a.find(); db.b.find()", `db.a.find({a: "x})`} {
		if _, err := parse(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestWrites(t *testing.T) {
	for q, want := range map[string]bool{
		"db.o.find()": false, "db.o.aggregate([{$match: {}}])": false, "db.o.aggregate([{$match: {}}, {$out: 'x'}])": true,
		"db.o.deleteMany({})": true, "db.o.insertOne({a: 1})": true, "db.runCommand({dbStats: 1})": false,
		"db.runCommand({dropDatabase: 1})": true, "db.o.drop()": true, "db.getCollectionNames()": false,
	} {
		st, err := parse(q)
		if err != nil || writes(st) != want {
			t.Errorf("%s: %v %v", q, writes(st), err)
		}
	}
}

func TestSelectRows(t *testing.T) {
	q, args, err := dialect{}.SelectRows(driver.Select{
		Name: "orders", Columns: []string{"number", "total"}, Limit: 50,
		Filters: []driver.Filter{
			{Column: "total", Op: driver.OpGt, Value: "100"},
			{Column: "note", Op: driver.OpContains, Value: "a.b"},
			{Column: "status", Op: driver.OpIsNull, Or: true},
		},
		Sort: []driver.SortKey{{Column: "total", Desc: true}}, OrderBy: []string{"_id"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `db.getCollection("orders").find({$or: [{$and: [{"total": {$gt: $1}}, {"note": {$regex: $2, $options: "i"}}]}, {"status": null}]}, {"number": 1, "total": 1, "_id": 0}).sort({"total": -1, "_id": 1}).limit(50)`
	if q != want {
		t.Errorf("got  %s\nwant %s", q, want)
	}
	if !slices.Equal(args, []any{"100", `a\.b`}) {
		t.Errorf("args %q", args)
	}
	if _, err := parse(q); err != nil {
		t.Errorf("does not parse: %v", err)
	}
}

func TestConvert(t *testing.T) {
	for _, c := range []struct {
		v        any
		kind, op string
		want     any
	}{
		{"42", "int", "", int32(42)}, {"42", "long", "", int64(42)}, {"4.5", "double", "", 4.5}, {"true", "bool", "", true},
		{"42", "string", "", "42"}, {"42", "int", "$regex", "42"}, {"x", "", "", "x"}, {nil, "int", "", nil},
	} {
		got, err := convert(c.v, c.kind, c.op)
		if err != nil || got != c.want {
			t.Errorf("%v as %s: %#v %v", c.v, c.kind, got, err)
		}
	}
	if d, err := convert("2026-12-08", "date", ""); err != nil || d.(bson.DateTime).Time().UTC().Format("2006-01-02") != "2026-12-08" {
		t.Errorf("date %v %v", d, err)
	}
	if _, err := convert("lots", "int", ""); err == nil {
		t.Error("lots as an int")
	}
	if _, err := convert("xyz", "objectId", ""); err == nil {
		t.Error("xyz as an ObjectId")
	}
}

// connect connects to the local MongoDB of make db-mongo-up.
func connect(t *testing.T) *mgConn {
	t.Helper()
	if os.Getenv("RIDA_TEST_MONGO") != "1" {
		t.Skip("set RIDA_TEST_MONGO=1 to test against MongoDB (make db-mongo-up)")
	}
	conn, err := mgDriver{}.Open(context.Background(), config())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return conn.(*mgConn)
}

func config() driver.ConnConfig {
	return driver.ConnConfig{Host: "127.0.0.1", Port: 27017, Database: "rida", User: "rida", Password: "rida", TLS: driver.TLSPrefer}
}

func read(t *testing.T, c *mgConn, q string, args ...any) ([]driver.Column, [][]string, driver.Result) {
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
	if err := st.Err(); err != nil {
		t.Fatal(err)
	}
	return st.Columns(), rows, st.Result()
}

func names(cols []driver.Column) []string {
	var out []string
	for _, c := range cols {
		out = append(out, c.Name)
	}
	return out
}

func TestQuery(t *testing.T) {
	c := connect(t)
	if !strings.HasPrefix(c.ServerVersion(), "8.") {
		t.Errorf("version %q", c.ServerVersion())
	}
	cols, rows, res := read(t, c, `db.orders.find({number: {$lte: 10}}).sort({number: 1})`)
	if !slices.Equal(names(cols), []string{"_id", "number", "customer_id", "status", "total", "at", "items", "note"}) {
		t.Errorf("columns %q", names(cols))
	}
	if len(rows) != 10 || res.Tag != "FIND 10" {
		t.Fatalf("%d rows, %q", len(rows), res.Tag)
	}
	r := rows[0]
	if r[0] != "000000000000000000000001" || r[1] != "1" || r[4] != "47.99" || r[5] != "2026-01-01T01:00:00.000Z" || r[7] != "NULL" ||
		!strings.HasPrefix(r[6], `[{"product":"Bog boots","qty":2,"price":{"$numberDecimal":"12.5"}}`) {
		t.Errorf("row %q", r)
	}
	if rows[9][7] != "gift wrap" || cols[4].Type != "decimal" || cols[5].Type != "date" || cols[7].Type != "string" {
		t.Errorf("note %q types %+v", rows[9][7], cols)
	}
	cols, rows, _ = read(t, c, `db.orders.aggregate([{$group: {_id: "$status", n: {$sum: 1}}}, {$sort: {_id: 1}}])`)
	if len(rows) != 4 || rows[0][0] != "cancelled" || rows[0][1] != "2500" {
		t.Errorf("aggregate %q %q", names(cols), rows)
	}
	_, rows, _ = read(t, c, `db.orders.countDocuments({status: "paid", total: {$gt: $1}})`, "400")
	if len(rows) != 1 || rows[0][0] == "0" {
		t.Errorf("count %q", rows)
	}
	_, rows, _ = read(t, c, `db.customers.distinct("country")`)
	if len(rows) != 5 {
		t.Errorf("distinct %q", rows)
	}
	_, rows, _ = read(t, c, `db.orders.find({_id: $1})`, "000000000000000000000002")
	if len(rows) != 1 || rows[0][1] != "2" {
		t.Errorf("by _id %q", rows)
	}
	_, rows, _ = read(t, c, `db.paid_orders.find().limit(3)`)
	if len(rows) != 3 {
		t.Errorf("view %q", rows)
	}

	// Writes report how many documents they changed.
	_, _, res = read(t, c, `db.scratch.insertMany([{a: 1}, {a: 2}, {a: 3}])`)
	t.Cleanup(func() { c.db.Collection("scratch").Drop(context.Background()) })
	if res.Tag != "INSERT" || res.RowsAffected != 3 {
		t.Errorf("insert %+v", res)
	}
	_, _, res = read(t, c, `db.scratch.updateMany({a: {$gte: 2}}, {$set: {b: true}})`)
	if res.RowsAffected != 2 {
		t.Errorf("update %+v", res)
	}
	_, _, res = read(t, c, `db.scratch.deleteOne({a: 1})`)
	if res.Tag != "DELETE" || res.RowsAffected != 1 {
		t.Errorf("delete %+v", res)
	}

	// Read-only refuses writes before they are sent.
	c.SetReadOnly(context.Background(), true)
	if _, err := c.Query(context.Background(), `db.scratch.deleteMany({})`); !errors.Is(err, ErrWrites) {
		t.Errorf("read-only: %v", err)
	}
	c.SetReadOnly(context.Background(), false)
	if _, _, _, err := c.QueryReadOnly(context.Background(), `db.orders.aggregate([{$out: "x"}])`, nil, 10, time.Second); !errors.Is(err, ErrWrites) {
		t.Errorf("$out: %v", err)
	}
	if _, err := c.Query(context.Background(), `db.orders.find({$bogus: 1})`); err == nil {
		t.Error("bad operator")
	}
}

func TestCatalog(t *testing.T) {
	c := connect(t)
	ctx := context.Background()
	objs, err := c.Objects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, o := range objs {
		got = append(got, o.Name+":"+string(o.Kind))
	}
	if !slices.Contains(got, "orders:table") || !slices.Contains(got, "paid_orders:view") || slices.ContainsFunc(got, func(s string) bool { return strings.HasPrefix(s, "system.") }) {
		t.Errorf("objects %q", got)
	}
	orders := driver.Object{Schema: "rida", Name: "orders", Kind: driver.KindTable}
	cols, err := c.Columns(ctx, orders)
	if err != nil || cols[0].Name != "_id" || !cols[0].PrimaryKey || cols[0].Type != "objectId" {
		t.Errorf("columns %+v %v", cols, err)
	}
	def, err := c.Definition(ctx, driver.Object{Name: "paid_orders", Kind: driver.KindView})
	if err != nil || !strings.Contains(def, `viewOn: "orders"`) || !strings.Contains(def, `"$match"`) {
		t.Errorf("definition %q %v", def, err)
	}
	info, err := c.Schema(ctx, "rida")
	if err != nil {
		t.Fatal(err)
	}
	for _, tb := range info.Tables {
		if tb.Object.Name == "orders" && (len(tb.Indexes) != 3 || tb.Size.TotalBytes == 0 || !strings.Contains(tb.DDL, `createIndex({"customer_id":1,"at":-1}`)) {
			t.Errorf("orders %+v\n%s", tb.Indexes, tb.DDL)
		}
	}
	ts, err := c.Structure(ctx, driver.Object{Name: "customers", Kind: driver.KindTable})
	if err != nil {
		t.Fatal(err)
	}
	var country, email driver.StructColumn
	for _, col := range ts.Columns {
		switch col.Name {
		case "country":
			country = col
		case "email":
			email = col
		}
	}
	if !slices.Equal(country.Choices, []string{"EE", "FI", "SE", "LV", "DE"}) || !email.NotNull || !slices.Contains(email.Keys, "unique") || ts.RowEstimate != 200 {
		t.Errorf("structure %+v %+v %d", country, email, ts.RowEstimate)
	}
	counts, err := c.CountRows(ctx, []driver.Select{
		{Name: "orders"},
		{Name: "orders", Filters: []driver.Filter{{Column: "status", Op: driver.OpEq, Value: "paid"}}},
		{Name: "orders", Filters: []driver.Filter{{Column: "number", Op: driver.OpLe, Value: "10"}}},
		{Name: "orders", Filters: []driver.Filter{{Column: "at", Op: driver.OpInLast, Value: "100 years"}}},
	}, 5000)
	if err != nil || !slices.Equal(counts, []int64{5001, 2500, 10, 5001}) {
		t.Errorf("counts %v %v", counts, err)
	}
	q, args, _ := dialect{}.SelectRows(driver.Select{Name: "customers", Filters: []driver.Filter{{Column: "address.city", Op: driver.OpEq, Value: "Tartu"}, {Column: "vip", Op: driver.OpEq, Value: "true"}}, Limit: 100})
	_, rows, _ := read(t, c, q, args...)
	if len(rows) == 0 {
		t.Error("nested filter found nothing")
	}
}

func TestLogin(t *testing.T) {
	connect(t)
	cfg := config()
	cfg.Password = "wrong"
	_, err := mgDriver{}.Open(context.Background(), cfg)
	if a, ok := (mgDriver{}).ExplainLogin(err, cfg); !ok || !strings.HasPrefix(a.Title, "Wrong password") {
		t.Errorf("wrong password: %v %+v", err, a)
	}
	// root is defined in admin: found there without saying so.
	cfg = config()
	cfg.User, cfg.Password = "root", "Rida-dev-1"
	c, err := mgDriver{}.Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("admin login: %v", err)
	}
	c.Close(context.Background())
}
