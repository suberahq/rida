package mongo

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/suberahq/rida/internal/driver"
)

func ptr(s string) *string { return &s }

// editColl makes a collection of varied documents, dropped afterwards.
func editColl(t *testing.T, c *mgConn) (driver.Object, []bson.Raw) {
	t.Helper()
	ctx := context.Background()
	name := "rida_edit_test"
	coll := c.db.Collection(name)
	_ = coll.Drop(ctx)
	t.Cleanup(func() { _ = coll.Drop(context.Background()) })
	id := bson.NewObjectID()
	price, _ := bson.ParseDecimal128("12.50")
	docs := []any{
		bson.D{{Key: "_id", Value: id}, {Key: "name", Value: "lamp"}, {Key: "n", Value: int64(5)}, {Key: "price", Value: price},
			{Key: "at", Value: bson.NewDateTimeFromTime(time.Date(2026, 3, 1, 9, 30, 0, 0, time.UTC))},
			{Key: "tags", Value: bson.A{"a", int32(2)}}, {Key: "meta", Value: bson.D{{Key: "x", Value: 1.5}, {Key: "y", Value: math.Inf(1)}}},
			{Key: "ok", Value: true}, {Key: "note", Value: "say \"hi\"\n<b>&"}},
		bson.D{{Key: "_id", Value: "s1"}, {Key: "name", Value: "desk"}, {Key: "n", Value: int64(1)}},
		bson.D{{Key: "_id", Value: int32(7)}, {Key: "name", Value: "chair"}},
	}
	if _, err := coll.InsertMany(ctx, docs); err != nil {
		t.Fatal(err)
	}
	return driver.Object{Schema: "rida", Name: name, Kind: driver.KindTable}, snapshot(t, c, name)
}

func snapshot(t *testing.T, c *mgConn, name string) []bson.Raw {
	t.Helper()
	cur, err := c.db.Collection(name).Find(context.Background(), bson.D{})
	if err != nil {
		t.Fatal(err)
	}
	var out []bson.Raw
	if err := cur.All(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func doc(t *testing.T, c *mgConn, name string, id any) bson.Raw {
	t.Helper()
	var d bson.Raw
	if err := c.db.Collection(name).FindOne(context.Background(), bson.D{{Key: "_id", Value: id}}).Decode(&d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestEditRows(t *testing.T) {
	c := connect(t)
	ctx := context.Background()
	o, before := editColl(t, c)
	first := before[0]
	id := first.Lookup("_id").ObjectID()
	key := map[string]string{"_id": id.Hex()}

	changes := []driver.RowChange{
		// Values keep their field's type: a long, an array, a date.
		{Kind: driver.RowUpdate, Key: key, Values: map[string]*string{"n": ptr("6"), "tags": ptr(`["b", {"$numberLong": "3"}]`),
			"at": ptr("2026-04-01T10:00:00Z"), "name": nil, "extra": ptr("new field")},
			Original: map[string]*string{"n": ptr("5"), "tags": ptr(`["a",2]`), "at": ptr("2026-03-01T09:30:00.000Z"), "name": ptr("lamp"), "extra": nil}},
		{Kind: driver.RowDelete, Key: map[string]string{"_id": "s1"}, Original: map[string]*string{"_id": ptr("s1"), "name": ptr("desk"), "n": ptr("1")}},
		{Kind: driver.RowUpdate, Key: map[string]string{"_id": "7"}, Values: map[string]*string{"name": ptr("stool")}, Original: map[string]*string{"name": ptr("chair")}},
		{Kind: driver.RowInsert, Values: map[string]*string{"name": ptr("rug"), "n": ptr("2")}},
	}
	plan, err := c.CheckRows(ctx, o, changes)
	if err != nil || len(plan.Problems) != 0 {
		t.Fatalf("check: %v %+v", err, plan.Problems)
	}
	want := `db.getCollection("rida_edit_test").updateOne({"_id": ObjectId("` + id.Hex() + `")}, {"$set": {"at": ISODate("2026-04-01T10:00:00.000Z"), "extra": "new field", "n": NumberLong("6"), "name": null, "tags": ["b", NumberLong("3")]}})`
	if plan.Statements[0] != want || plan.Statements[1] != `db.getCollection("rida_edit_test").deleteOne({"_id": "s1"})` ||
		plan.Statements[3] != `db.getCollection("rida_edit_test").insertOne({"n": NumberLong("2"), "name": "rug"})` {
		t.Errorf("statements:\n%s", strings.Join(plan.Statements, "\n"))
	}
	for _, s := range plan.Statements {
		if _, err := parse(s); err != nil {
			t.Errorf("the shell does not read %s: %v", s, err)
		}
	}

	res, err := c.ApplyRows(ctx, o, changes, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	got := doc(t, c, o.Name, id)
	if got.Lookup("n").Type != bson.TypeInt64 || got.Lookup("n").Int64() != 6 || got.Lookup("name").Type != bson.TypeNull ||
		got.Lookup("tags").String() != `["b",{"$numberLong":"3"}]` || got.Lookup("extra").StringValue() != "new field" {
		t.Errorf("updated %s", got)
	}
	if doc(t, c, o.Name, int32(7)).Lookup("name").StringValue() != "stool" {
		t.Error("the int _id was not found")
	}
	if len(res.Applied) != 4 || res.Applied[3].Kind != driver.RowInsert || len(res.Applied[3].Key["_id"]) != 24 ||
		*res.Applied[0].Values["n"] != "6" || res.Applied[0].Original["extra"] != nil || *res.Applied[1].Values["name"] != "desk" {
		t.Errorf("applied %+v", res.Applied)
	}

	// The undo script, run through Rida's shell, puts every document back.
	for _, s := range res.Undo {
		st, err := c.Query(ctx, s)
		if err != nil {
			t.Fatalf("undo %s: %v", s, err)
		}
		st.Close()
	}
	after := snapshot(t, c, o.Name)
	if len(after) != len(before) {
		t.Fatalf("%d documents after undo, %d before", len(after), len(before))
	}
	for i := range before {
		var a, b bson.Raw = before[i], nil
		for _, d := range after {
			if d.Lookup("_id").Equal(a.Lookup("_id")) {
				b = d
			}
		}
		if !a.Lookup("name").Equal(b.Lookup("name")) || len(a) != len(b) {
			t.Errorf("undo left\n%s\nfor\n%s", b, a)
		}
	}
	if !doc(t, c, o.Name, id).Lookup("meta").Equal(first.Lookup("meta")) {
		t.Error("meta changed")
	}
}

func TestEditRowsProblems(t *testing.T) {
	c := connect(t)
	ctx := context.Background()
	o, before := editColl(t, c)
	key := map[string]string{"_id": before[0].Lookup("_id").ObjectID().Hex()}
	plan, err := c.CheckRows(ctx, o, []driver.RowChange{
		{Kind: driver.RowUpdate, Key: key, Values: map[string]*string{"n": ptr("lots"), "tags": ptr("[1,"), "meta": ptr("[1]"), "_id": ptr("x")},
			Original: map[string]*string{"n": ptr("5"), "tags": ptr(`["a",2]`), "meta": ptr(`{"x":1.5,"y":Infinity}`)}},
		{Kind: driver.RowUpdate, Key: key, Values: map[string]*string{"name": ptr("x")}, Original: map[string]*string{"name": ptr("not lamp")}},
		{Kind: driver.RowDelete, Key: map[string]string{"_id": "nobody"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range plan.Problems {
		got = append(got, p.Column+": "+p.Message)
	}
	for _, w := range []string{
		`n: "lots" is not a number`,
		"tags: Not valid JSON for an array",
		"meta: Not an embedded document: write it as { … }",
		"_id: A document's _id cannot change; insert a copy with the new _id and delete this one",
		": The document was changed since it was read; read it again to edit it",
		": No document has this _id any more; it was deleted since it was read",
	} {
		found := false
		for _, g := range got {
			found = found || g == w
		}
		if !found {
			t.Errorf("no problem %q in\n%s", w, strings.Join(got, "\n"))
		}
	}
	if _, err := c.ApplyRows(ctx, o, []driver.RowChange{{Kind: driver.RowUpdate, Key: key, Values: map[string]*string{"name": ptr("x")},
		Original: map[string]*string{"name": ptr("not lamp")}}}, time.Second); !errors.Is(err, driver.ErrRowProblems) {
		t.Errorf("apply with problems: %v", err)
	}
	if _, err := c.CheckRows(ctx, driver.Object{Name: "paid_orders", Kind: driver.KindView}, nil); !errors.Is(err, errView) {
		t.Errorf("view: %v", err)
	}
}

func TestLiteralRoundTrip(t *testing.T) {
	price, _ := bson.ParseDecimal128("-0.001")
	u, _ := uuidValue("0e2c5b6a-8f1d-4c3e-9a7b-112233445566")
	d := bson.D{{Key: "s", Value: "a\"b\\c\n é😀<>&"}, {Key: "i", Value: int32(-3)}, {Key: "l", Value: int64(1 << 40)}, {Key: "small", Value: int64(2)},
		{Key: "f", Value: 2.0}, {Key: "g", Value: -1.25e-9}, {Key: "inf", Value: math.Inf(-1)}, {Key: "dec", Value: price},
		{Key: "b", Value: false}, {Key: "nil", Value: nil}, {Key: "oid", Value: bson.NewObjectID()},
		{Key: "at", Value: bson.NewDateTimeFromTime(time.Date(1960, 1, 2, 3, 4, 5, 6e6, time.UTC))}, {Key: "u", Value: u},
		{Key: "re", Value: bson.Regex{Pattern: `a"b`, Options: "i"}}, {Key: "ts", Value: bson.Timestamp{T: 5, I: 6}},
		{Key: "min", Value: bson.MinKey{}}, {Key: "arr", Value: bson.A{bson.D{{Key: "x.y", Value: bson.A{}}}, bson.D{}}}}
	lit := literalOf(d)
	st, err := parse("db.c.insertOne(" + lit + ")")
	if err != nil {
		t.Fatalf("%s: %v", lit, err)
	}
	want, _ := bson.Marshal(d)
	gotRaw, _ := bson.Marshal(st.args[0])
	if string(want) != string(gotRaw) {
		t.Errorf("round trip\n%s\n%s", bson.Raw(want), bson.Raw(gotRaw))
	}
}
