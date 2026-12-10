package mongo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/suberahq/rida/internal/driver"
)

func TestImport(t *testing.T) {
	c := connect(t)
	ctx := context.Background()
	name := "rida_import_test"
	coll := c.db.Collection(name)
	_ = coll.Drop(ctx)
	t.Cleanup(func() { _ = coll.Drop(context.Background()) })
	if _, err := coll.InsertOne(ctx, bson.D{{Key: "email", Value: "k.saar@example.com"}, {Key: "name", Value: "Kaja"},
		{Key: "visits", Value: int32(3)}, {Key: "since", Value: bson.NewDateTimeFromTime(time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC))}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Query(ctx, `db.getCollection("rida_import_test").createIndex({email: 1}, {unique: true, name: "email_u"})`); err != nil {
		t.Fatal(err)
	}
	o := driver.Object{Schema: "rida", Name: name, Kind: driver.KindTable}
	in := driver.ImportRows{
		Columns: []string{"email", "name", "visits", "since", "city"},
		Rows: [][]*string{
			{ptr("t.lepp@example.com"), ptr("T. Lepp"), ptr("4"), ptr("2026-12-01"), ptr("Tartu")},
			{ptr("a.berg@example.com"), ptr("A. Berg"), nil, nil, nil},
			{ptr("t.lepp@example.com"), ptr("T. Lepp again"), ptr("5"), nil, nil}, // repeats row 0
			{ptr("k.saar@example.com"), ptr("Kaja Saar"), ptr("9"), nil, nil},     // already there
			{ptr("m.tamm@example.com"), ptr("M. Tamm"), ptr("lots"), nil, nil},    // not a number
		},
		OnMatch: driver.ImportSkip,
	}
	ch, err := c.CheckImport(ctx, o, in)
	if err != nil {
		t.Fatal(err)
	}
	if len(ch.Problems) != 1 || ch.Problems[0].Change != 4 || ch.Problems[0].Column != "visits" {
		t.Errorf("problems %+v", ch.Problems)
	}
	if fmt.Sprint(ch.Match) != "[email]" || ch.Duplicates[2] != 0 || !strings.HasPrefix(ch.Existing[3], "_id ") {
		t.Errorf("match %v dup %v existing %v", ch.Match, ch.Duplicates, ch.Existing)
	}
	if len(ch.Preview) != 2 || *ch.Preview[0][2] != "4" || ch.Preview[1][2] != nil {
		t.Errorf("preview %v", ch.Preview)
	}

	res, err := c.ApplyImport(ctx, o, in, driver.ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(res.Added) != "[0 1]" || len(res.Undo) != 1 {
		t.Fatalf("added %v undo %v", res.Added, res.Undo)
	}
	// Values take the sample's types; an empty value leaves the field out.
	var lepp, berg bson.Raw
	_ = coll.FindOne(ctx, bson.D{{Key: "email", Value: "t.lepp@example.com"}}).Decode(&lepp)
	_ = coll.FindOne(ctx, bson.D{{Key: "email", Value: "a.berg@example.com"}}).Decode(&berg)
	if lepp.Lookup("visits").Type != bson.TypeInt32 || lepp.Lookup("since").Type != bson.TypeDateTime || lepp.Lookup("city").StringValue() != "Tartu" {
		t.Errorf("typed %s", lepp)
	}
	if _, err := berg.LookupErr("visits"); err == nil {
		t.Errorf("empty value written: %s", berg)
	}

	// Updating a document there, then undoing both imports.
	up := driver.ImportRows{Columns: []string{"email", "visits", "city"}, OnMatch: driver.ImportUpdate,
		Rows: [][]*string{{ptr("k.saar@example.com"), ptr("10"), ptr("Pärnu")}}}
	res2, err := c.ApplyImport(ctx, o, up, driver.ImportOptions{})
	if err != nil || fmt.Sprint(res2.Updated) != "[0]" || len(res2.Undo) != 1 {
		t.Fatalf("update %+v %v", res2, err)
	}
	var kaja bson.Raw
	_ = coll.FindOne(ctx, bson.D{{Key: "email", Value: "k.saar@example.com"}}).Decode(&kaja)
	if kaja.Lookup("visits").Int32() != 10 || kaja.Lookup("city").StringValue() != "Pärnu" {
		t.Errorf("updated %s", kaja)
	}
	for _, u := range append(res2.Undo, res.Undo...) {
		if _, err := c.Query(ctx, u); err != nil {
			t.Fatalf("%s: %v", u, err)
		}
	}
	if n, _ := coll.CountDocuments(ctx, bson.D{}); n != 1 {
		t.Errorf("%d documents after undo", n)
	}
	_ = coll.FindOne(ctx, bson.D{}).Decode(&kaja)
	if kaja.Lookup("visits").Int32() != 3 {
		t.Errorf("after undo %s", kaja)
	}
	if _, err := kaja.LookupErr("city"); err == nil {
		t.Errorf("undo kept the new field: %s", kaja)
	}

	stop := up
	stop.OnMatch = driver.ImportStop
	if _, err := c.ApplyImport(ctx, o, stop, driver.ImportOptions{}); !errors.Is(err, driver.ErrImportMatches) {
		t.Errorf("stop: %v", err)
	}
	if _, err := c.CheckImport(ctx, o, driver.ImportRows{Columns: []string{"$bad"}, Rows: [][]*string{{ptr("x")}}}); err == nil {
		t.Error("a $ field was accepted")
	}
}
