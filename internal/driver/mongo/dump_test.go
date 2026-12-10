package mongo

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/suberahq/rida/internal/driver"
)

var (
	_ driver.DumpConn      = (*mgConn)(nil)
	_ driver.DatabaseMaker = (*mgConn)(nil)
)

// awkward is a document with every BSON type a backup must keep.
func awkward() bson.D {
	dec, _ := bson.ParseDecimal128("1234.5600")
	return bson.D{
		{Key: "_id", Value: bson.NewObjectID()},
		{Key: "i32", Value: int32(7)}, {Key: "i64", Value: int64(7)}, {Key: "big", Value: int64(math.MaxInt64)},
		{Key: "dbl", Value: 2.0}, {Key: "negzero", Value: math.Copysign(0, -1)}, {Key: "frac", Value: 0.1},
		{Key: "inf", Value: math.Inf(1)}, {Key: "ninf", Value: math.Inf(-1)}, {Key: "nan", Value: math.NaN()},
		{Key: "dec", Value: dec},
		{Key: "s", Value: "line\n\"quoted\" \\ tab\t😀 <tag> & \u2028"},
		{Key: "t", Value: true}, {Key: "null", Value: nil},
		{Key: "date", Value: bson.NewDateTimeFromTime(time.Date(2026, 12, 10, 10, 0, 0, 123e6, time.UTC))},
		{Key: "old", Value: bson.DateTime(-62198755200000 - 86400000*400)},
		{Key: "uuid", Value: bson.Binary{Subtype: 4, Data: bytes.Repeat([]byte{0xab}, 16)}},
		{Key: "bin", Value: bson.Binary{Subtype: 0, Data: []byte{0, 1, 2, 255}}},
		{Key: "md5", Value: bson.Binary{Subtype: 5, Data: bytes.Repeat([]byte{1}, 16)}},
		{Key: "re", Value: bson.Regex{Pattern: `^a/b"c\d`, Options: "im"}},
		{Key: "ts", Value: bson.Timestamp{T: 1700000000, I: 3}},
		{Key: "min", Value: bson.MinKey{}}, {Key: "max", Value: bson.MaxKey{}},
		{Key: "nested", Value: bson.D{{Key: "a.b", Value: bson.A{int32(1), "x", bson.D{{Key: "deep", Value: int64(2)}}, bson.A{}}}, {Key: "empty", Value: bson.D{}}}},
	}
}

func TestShellLiteralsReadBack(t *testing.T) {
	raw, _ := bson.Marshal(awkward())
	text, err := shellDoc(nil, raw)
	if err != nil {
		t.Fatal(err)
	}
	st, err := parse("db.x.insertOne(" + string(text) + ")")
	if err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	back, err := bson.Marshal(first(st.args))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(back, raw) {
		t.Errorf("read back differs:\n%s\n%s", bson.Raw(raw), bson.Raw(back))
	}
	if strings.Contains(string(text), "\n") {
		t.Error("a literal spans lines")
	}
}

// rootConfig is the dev server's root login, from docker-compose.yml, for
// tests that make databases of their own.
func rootConfig() driver.ConnConfig {
	cfg := config()
	cfg.User, cfg.Password, cfg.Options = "root", "Rida-dev-1", map[string]string{"authSource": "admin"}
	return cfg
}

func TestDumpAndLoad(t *testing.T) {
	connect(t)
	ctx := context.Background()
	rc, err := mgDriver{}.Open(ctx, rootConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close(ctx)
	c := rc.(*mgConn)
	src := fmt.Sprintf("rida_dump_%d", time.Now().UnixNano())
	dst := src + "_r"
	t.Cleanup(func() {
		_ = c.client.Database(src).Drop(context.Background())
		_ = c.client.Database(dst).Drop(context.Background())
	})
	db := c.client.Database(src)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.CreateCollection(ctx, "things", options.CreateCollection().SetValidator(bson.D{{Key: "i32", Value: bson.D{{Key: "$exists", Value: true}}}})))
	_, err = db.Collection("things").InsertMany(ctx, []any{awkward(), append(awkward()[:1], append(bson.D{{Key: "i32", Value: int32(8)}}, awkward()[2:]...)...)})
	must(err)
	_, err = db.Collection("things").Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "i32", Value: 1}, {Key: "s", Value: -1}}, Options: options.Index().SetUnique(true).SetName("pair")},
		{Keys: bson.D{{Key: "date", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(3600).SetPartialFilterExpression(bson.D{{Key: "t", Value: true}})},
		{Keys: bson.D{{Key: "s", Value: "text"}}, Options: options.Index().SetWeights(bson.D{{Key: "s", Value: 3}})},
		{Keys: bson.D{{Key: "nested.empty", Value: 1}}, Options: options.Index().SetCollation(&options.Collation{Locale: "fr", Strength: 2})},
	})
	must(err)
	must(db.CreateCollection(ctx, "log", options.CreateCollection().SetCapped(true).SetSizeInBytes(1<<20).SetMaxDocuments(100)))
	_, err = db.Collection("log").InsertOne(ctx, bson.D{{Key: "n", Value: int32(1)}})
	must(err)
	must(db.CreateCollection(ctx, "metrics", options.CreateCollection().SetTimeSeriesOptions(options.TimeSeries().SetTimeField("at").SetMetaField("host"))))
	_, err = db.Collection("metrics").InsertOne(ctx, bson.D{{Key: "at", Value: bson.NewDateTimeFromTime(time.Now())}, {Key: "host", Value: "a"}, {Key: "v", Value: 1.5}})
	must(err)
	must(db.CreateView(ctx, "v_true", "things", bson.A{bson.D{{Key: "$match", Value: bson.D{{Key: "t", Value: true}}}}}))
	must(db.CreateView(ctx, "a_view_on_view", "v_true", bson.A{bson.D{{Key: "$project", Value: bson.D{{Key: "s", Value: 1}}}}}))

	cfg := rootConfig()
	cfg.Database = src
	sc, err := mgDriver{}.Open(ctx, cfg)
	must(err)
	defer sc.Close(ctx)
	s := sc.(*mgConn)
	var buf bytes.Buffer
	must(s.Dump(ctx, &buf, driver.DumpOptions{Data: true}, func(driver.DumpProgress) {}))
	sum, err := s.ReadDump(ctx, bytes.NewReader(buf.Bytes()))
	must(err)
	if !sum.Complete || sum.Problem != "" || sum.Counts["TABLE"] != 3 || sum.Counts["VIEW"] != 2 || sum.Counts["INDEX"] < 4 {
		t.Fatalf("summary %+v", sum)
	}
	if db, _ := s.Database(ctx); db != src {
		t.Errorf("database %s", db)
	}

	must(s.CreateDatabase(ctx, dst))
	cfg.Database = dst
	dc, err := mgDriver{}.Open(ctx, cfg)
	must(err)
	defer dc.Close(ctx)
	d := dc.(*mgConn)
	must(d.Load(ctx, bytes.NewReader(buf.Bytes()), func(driver.LoadProgress) {}))

	docs := func(dbName, coll string) []bson.Raw {
		cur, err := c.client.Database(dbName).Collection(coll).Find(ctx, bson.D{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetProjection(bson.D{{Key: "_id", Value: 0}}))
		must(err)
		var out []bson.Raw
		must(cur.All(ctx, &out))
		return out
	}
	for _, coll := range []string{"things", "log", "a_view_on_view"} {
		a, b := docs(src, coll), docs(dst, coll)
		if len(a) != len(b) || len(a) == 0 {
			t.Fatalf("%s: %d documents, restored %d", coll, len(a), len(b))
		}
		for i := range a {
			if !bytes.Equal(a[i], b[i]) {
				t.Errorf("%s document %d:\n%s\n%s", coll, i, a[i], b[i])
			}
		}
	}
	if n, _ := c.client.Database(dst).Collection("metrics").CountDocuments(ctx, bson.D{}); n != 1 {
		t.Errorf("metrics: %d", n)
	}
	specs := func(dbName string) map[string]string {
		out := map[string]string{}
		cur, err := c.client.Database(dbName).ListCollections(ctx, bson.D{})
		must(err)
		var cs []rawCollection
		must(cur.All(ctx, &cs))
		for _, rc := range cs {
			if !strings.HasPrefix(rc.Name, "system.") {
				out["coll "+rc.Name] = rc.Options.String()
			}
		}
		icur, err := c.client.Database(dbName).Collection("things").Indexes().List(ctx)
		must(err)
		var ixs []bson.Raw
		must(icur.All(ctx, &ixs))
		for _, ix := range ixs {
			n, _ := ix.Lookup("name").StringValueOK()
			out["index "+n] = ix.String()
		}
		return out
	}
	a, b := specs(src), specs(dst)
	for k, v := range a {
		if b[k] != v {
			t.Errorf("%s:\n %s\n %s", k, v, b[k])
		}
	}

	if err := d.Load(ctx, strings.NewReader("db.dropDatabase()\n"), func(driver.LoadProgress) {}); err == nil {
		t.Error("dropDatabase ran")
	}
	if err := s.CreateDatabase(ctx, dst); err == nil {
		t.Error("made a database that is there")
	}
}
