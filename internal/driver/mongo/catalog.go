package mongo

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/suberahq/rida/internal/driver"
)

// sampleSize is how many documents a collection's fields are read from.
const sampleSize = 200

// sampleAge is how long a sample is kept before it is read again.
const sampleAge = time.Minute

// sample is what a sample of a collection's documents holds: its
// top-level fields in the order they appear, and the type of each field
// and nested field by its dotted path.
type sample struct {
	cols  []driver.Column
	types map[string]string
	at    time.Time
}

// sample reads a sample of the collection's documents, or the one read in
// the last minute unless fresh is set.
func (c *mgConn) sample(ctx context.Context, coll string, fresh bool) (sample, error) {
	c.mu.Lock()
	s, ok := c.samples[coll]
	c.mu.Unlock()
	if ok && !fresh && time.Since(s.at) < sampleAge {
		return s, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cur, err := c.db.Collection(coll).Aggregate(ctx, bson.A{bson.D{{Key: "$sample", Value: bson.D{{Key: "size", Value: sampleSize}}}}})
	if err != nil {
		// A view may not sample; its first documents will do.
		cur, err = c.db.Collection(coll).Find(ctx, bson.D{}, options.Find().SetLimit(sampleSize))
		if err != nil {
			return sample{}, err
		}
	}
	defer cur.Close(context.Background())
	var docs []bson.Raw
	for cur.Next(ctx) {
		docs = append(docs, append(bson.Raw(nil), cur.Current...))
	}
	if err := cur.Err(); err != nil {
		return sample{}, err
	}
	s = sample{cols: columnsOf(nil, docs), types: map[string]string{}, at: time.Now()}
	sortFields(s.cols)
	for _, d := range docs {
		paths(d, "", 0, s.types)
	}
	c.mu.Lock()
	c.samples[coll] = s
	c.mu.Unlock()
	return s, nil
}

// sortFields keeps _id first and the rest as most documents order them,
// which columnsOf already has; it only moves _id.
func sortFields(cols []driver.Column) {
	sort.SliceStable(cols, func(i, j int) bool { return cols[i].Name == "_id" && cols[j].Name != "_id" })
}

// paths records the type of every field of d, nested ones by dotted path,
// down to depth 3; the elements of an array record under the array's path.
func paths(d bson.Raw, prefix string, depth int, out map[string]string) {
	elems, _ := d.Elements()
	for _, e := range elems {
		path := prefix + e.Key()
		v := e.Value()
		out[path] = mergeType(out[path], typeName(v.Type))
		if depth >= 3 {
			continue
		}
		switch v.Type {
		case bson.TypeEmbeddedDocument:
			paths(v.Document(), path+".", depth+1, out)
		case bson.TypeArray:
			vals, _ := v.Array().Values()
			for _, item := range vals {
				if item.Type == bson.TypeEmbeddedDocument {
					paths(item.Document(), path+".", depth+1, out)
				} else {
					// A query on the array compares its elements.
					out[path] = mergeType(strings.TrimSuffix(out[path], "array"), typeName(item.Type))
				}
			}
		}
	}
}

// columnHint is the collection's fields in the order a sample has them,
// for a find's columns.
func (c *mgConn) columnHint(coll string) []driver.Column {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.samples[coll].cols
}

// collection is a collection or view as listCollections describes it.
type collection struct {
	Name    string `bson:"name"`
	Type    string `bson:"type"`
	Options struct {
		ViewOn    string   `bson:"viewOn"`
		Pipeline  bson.Raw `bson:"pipeline"`
		Validator bson.Raw `bson:"validator"`
		Capped    bool     `bson:"capped"`
	} `bson:"options"`
}

func (c *mgConn) collections(ctx context.Context) ([]collection, error) {
	cur, err := c.db.ListCollections(ctx, bson.D{}, options.ListCollections().SetAuthorizedCollections(true))
	if err != nil {
		return nil, err
	}
	var out []collection
	if err := cur.All(ctx, &out); err != nil {
		return nil, err
	}
	kept := out[:0]
	for _, col := range out {
		if !strings.HasPrefix(col.Name, "system.") && col.Type != "timeseries-bucket" {
			kept = append(kept, col)
		}
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].Name < kept[j].Name })
	return kept, nil
}

// Objects lists the collections and views, with each collection's
// document count from its metadata.
func (c *mgConn) Objects(ctx context.Context) ([]driver.Object, error) {
	cols, err := c.collections(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]driver.Object, 0, len(cols))
	for _, col := range cols {
		o := driver.Object{Schema: c.dbName, Name: col.Name, Kind: driver.KindTable, RowEstimate: -1, Ref: col.Name}
		if col.Type == "view" {
			o.Kind = driver.KindView
		} else {
			cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			if n, err := c.db.Collection(col.Name).EstimatedDocumentCount(cctx); err == nil {
				o.RowEstimate = n
			}
			cancel()
		}
		out = append(out, o)
	}
	return out, nil
}

// Definition is a view's pipeline.
func (c *mgConn) Definition(ctx context.Context, o driver.Object) (string, error) {
	col, err := c.find(ctx, o.Name)
	if err != nil {
		return "", err
	}
	if col.Type != "view" {
		return "", driver.ErrNoDefinition
	}
	return viewStatement(col), nil
}

// viewStatement is the shell statement that makes a view.
func viewStatement(col collection) string {
	return "db.createCollection(" + quote(col.Name) + ", {viewOn: " + quote(col.Options.ViewOn) + ", pipeline: " + extJSON(bson.RawValue{Type: bson.TypeArray, Value: col.Options.Pipeline}) + "})"
}

func extJSON(v bson.RawValue) string {
	if len(v.Value) == 0 {
		return "[]"
	}
	return string(text(v))
}

func (c *mgConn) find(ctx context.Context, name string) (collection, error) {
	cols, err := c.collections(ctx)
	if err != nil {
		return collection{}, err
	}
	for _, col := range cols {
		if col.Name == name {
			return col, nil
		}
	}
	return collection{}, fmt.Errorf("there is no collection %s", name)
}

// Columns are the fields a sample of documents has, _id first as the key.
func (c *mgConn) Columns(ctx context.Context, o driver.Object) ([]driver.TableColumn, error) {
	s, err := c.sample(ctx, o.Name, true)
	if err != nil {
		return nil, err
	}
	out := make([]driver.TableColumn, len(s.cols))
	for i, col := range s.cols {
		out[i] = driver.TableColumn{Name: col.Name, Type: col.Type, NotNull: col.Name == "_id", PrimaryKey: col.Name == "_id"}
	}
	return out, nil
}

// References: MongoDB declares no references between collections.
func (c *mgConn) References(context.Context, driver.Object) ([]driver.Reference, error) {
	return []driver.Reference{}, nil
}

// index is an index as listIndexes describes it.
type index struct {
	Name    string   `bson:"name"`
	Key     bson.Raw `bson:"key"`
	Unique  bool     `bson:"unique"`
	Sparse  bool     `bson:"sparse"`
	Partial bson.Raw `bson:"partialFilterExpression"`
	TTL     *int32   `bson:"expireAfterSeconds"`
}

func (c *mgConn) indexes(ctx context.Context, coll string) ([]index, error) {
	cur, err := c.db.Collection(coll).Indexes().List(ctx)
	if err != nil {
		return nil, err
	}
	var out []index
	err = cur.All(ctx, &out)
	return out, err
}

// fields are an index's key fields, in order.
func (ix index) fields() []string {
	elems, _ := ix.Key.Elements()
	out := make([]string, len(elems))
	for i, e := range elems {
		out[i] = e.Key()
	}
	return out
}

// definition writes an index's key and options as the shell does.
func (ix index) definition() string {
	s := string(text(bson.RawValue{Type: bson.TypeEmbeddedDocument, Value: ix.Key}))
	var opts []string
	if ix.Unique {
		opts = append(opts, "unique")
	}
	if ix.Sparse {
		opts = append(opts, "sparse")
	}
	if ix.TTL != nil {
		opts = append(opts, fmt.Sprintf("documents expire after %d s", *ix.TTL))
	}
	if len(ix.Partial) > 0 {
		opts = append(opts, "only where "+string(text(bson.RawValue{Type: bson.TypeEmbeddedDocument, Value: ix.Partial})))
	}
	if len(opts) > 0 {
		s += ", " + strings.Join(opts, ", ")
	}
	return s
}

// stats are a collection's sizes, from $collStats.
type stats struct {
	Size, Storage, Indexes int64
	PerIndex               map[string]int64
	Count                  int64
}

func (c *mgConn) stats(ctx context.Context, coll string) (stats, error) {
	cur, err := c.db.Collection(coll).Aggregate(ctx, bson.A{bson.D{{Key: "$collStats", Value: bson.D{{Key: "storageStats", Value: bson.D{}}}}}})
	if err != nil {
		return stats{}, err
	}
	defer cur.Close(context.Background())
	var out stats
	for cur.Next(ctx) {
		var r struct {
			Storage struct {
				Size        int64            `bson:"size"`
				StorageSize int64            `bson:"storageSize"`
				TotalIndex  int64            `bson:"totalIndexSize"`
				IndexSizes  map[string]int64 `bson:"indexSizes"`
				Count       int64            `bson:"count"`
			} `bson:"storageStats"`
		}
		if err := cur.Decode(&r); err != nil {
			return stats{}, err
		}
		out.Size += r.Storage.Size
		out.Storage += r.Storage.StorageSize
		out.Indexes += r.Storage.TotalIndex
		out.Count += r.Storage.Count
		if out.PerIndex == nil {
			out.PerIndex = map[string]int64{}
		}
		for k, v := range r.Storage.IndexSizes {
			out.PerIndex[k] += v
		}
	}
	return out, cur.Err()
}

// indexUse counts each index's reads since the server started.
func (c *mgConn) indexUse(ctx context.Context, coll string) map[string]int64 {
	out := map[string]int64{}
	cur, err := c.db.Collection(coll).Aggregate(ctx, bson.A{bson.D{{Key: "$indexStats", Value: bson.D{}}}})
	if err != nil {
		return out
	}
	defer cur.Close(context.Background())
	for cur.Next(ctx) {
		var r struct {
			Name     string `bson:"name"`
			Accesses struct {
				Ops int64 `bson:"ops"`
			} `bson:"accesses"`
		}
		if cur.Decode(&r) == nil {
			out[r.Name] += r.Accesses.Ops
		}
	}
	return out
}

// Schema describes every collection of the database.
func (c *mgConn) Schema(ctx context.Context, schema string) (driver.SchemaInfo, error) {
	info := driver.SchemaInfo{Name: c.dbName, Tables: []driver.TableInfo{}, ForeignKeys: []driver.ForeignKey{}}
	if schema != c.dbName {
		return info, nil
	}
	objs, err := c.Objects(ctx)
	if err != nil {
		return info, err
	}
	all, err := c.collections(ctx)
	if err != nil {
		return info, err
	}
	byName := map[string]collection{}
	for _, col := range all {
		byName[col.Name] = col
	}
	for _, o := range objs {
		if o.Kind != driver.KindTable {
			continue
		}
		cols, err := c.Columns(ctx, o)
		if err != nil {
			return info, err
		}
		t := driver.TableInfo{Object: o, Columns: cols, Indexes: []driver.IndexInfo{}}
		ixs, err := c.indexes(ctx, o.Name)
		if err != nil {
			return info, err
		}
		st, _ := c.stats(ctx, o.Name)
		use := c.indexUse(ctx, o.Name)
		for _, ix := range ixs {
			t.Indexes = append(t.Indexes, driver.IndexInfo{Name: ix.Name, Columns: ix.fields(), Primary: ix.Name == "_id_",
				Unique: ix.Unique || ix.Name == "_id_", SizeBytes: st.PerIndex[ix.Name], Scans: use[ix.Name]})
		}
		t.Size = driver.TableSize{TotalBytes: st.Storage + st.Indexes, DataBytes: st.Storage, IndexBytes: st.Indexes}
		t.Stats.LiveRows = max(o.RowEstimate, 0)
		t.DDL = ddl(byName[o.Name], ixs)
		info.Tables = append(info.Tables, t)
	}
	return info, nil
}

// ddl is the shell statements that make a collection and its indexes.
func ddl(col collection, ixs []index) string {
	var b strings.Builder
	b.WriteString("db.createCollection(" + quote(col.Name))
	var opts []string
	if col.Options.Capped {
		opts = append(opts, "capped: true")
	}
	if len(col.Options.Validator) > 0 {
		opts = append(opts, "validator: "+string(text(bson.RawValue{Type: bson.TypeEmbeddedDocument, Value: col.Options.Validator})))
	}
	if len(opts) > 0 {
		b.WriteString(", {" + strings.Join(opts, ", ") + "}")
	}
	b.WriteString(");\n")
	for _, ix := range ixs {
		if ix.Name == "_id_" {
			continue
		}
		key := string(text(bson.RawValue{Type: bson.TypeEmbeddedDocument, Value: ix.Key}))
		o := []string{"name: " + quote(ix.Name)}
		if ix.Unique {
			o = append(o, "unique: true")
		}
		if ix.Sparse {
			o = append(o, "sparse: true")
		}
		if ix.TTL != nil {
			o = append(o, fmt.Sprintf("expireAfterSeconds: %d", *ix.TTL))
		}
		if len(ix.Partial) > 0 {
			o = append(o, "partialFilterExpression: "+string(text(bson.RawValue{Type: bson.TypeEmbeddedDocument, Value: ix.Partial})))
		}
		b.WriteString("db.getCollection(" + quote(col.Name) + ").createIndex(" + key + ", {" + strings.Join(o, ", ") + "});\n")
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// CountRows counts each Select's documents, stopping at max+1.
func (c *mgConn) CountRows(ctx context.Context, sels []driver.Select, max int64) ([]int64, error) {
	out := make([]int64, len(sels))
	for i, sel := range sels {
		out[i] = -1
		filter, args, err := filterDoc(sel.Filters)
		if err != nil {
			return nil, err
		}
		st, err := parse("db.getCollection(" + quote(sel.Name) + ").countDocuments(" + filter + ")")
		if err != nil {
			return nil, err
		}
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if st, err = c.bind(cctx, st, args); err == nil {
			n, err := c.db.Collection(sel.Name).CountDocuments(cctx, first(st.args), options.Count().SetLimit(max+1))
			if err == nil {
				out[i] = n
			}
		}
		cancel()
	}
	return out, nil
}

// QueryReadOnly runs a statement that reads, keeping at most maxRows rows.
func (c *mgConn) QueryReadOnly(ctx context.Context, query string, args []any, maxRows int, timeout time.Duration) (cols []driver.Column, rows [][]*string, truncated bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	st, err := c.query(ctx, query, args, true)
	if err != nil {
		return nil, nil, false, err
	}
	defer st.Close()
	cols = st.Columns()
	for st.Next() {
		if len(rows) == maxRows {
			truncated = true
			break
		}
		r := make([]*string, len(cols))
		for i, v := range st.Row() {
			if v != nil {
				s := string(v)
				r[i] = &s
			}
		}
		rows = append(rows, r)
	}
	return cols, rows, truncated, st.Err()
}

// Lookup reads documents matching sel, for pickers.
func (c *mgConn) Lookup(ctx context.Context, sel driver.Select) ([]driver.Column, [][]*string, error) {
	q, args, err := dialect{}.SelectRows(sel)
	if err != nil {
		return nil, nil, err
	}
	cols, rows, _, err := c.QueryReadOnly(ctx, q, args, max(sel.Limit, 1), 5*time.Second)
	return cols, rows, err
}

// Structure describes a collection: the fields a sample has, its indexes,
// what its validator allows, and the views on it.
func (c *mgConn) Structure(ctx context.Context, o driver.Object) (driver.TableStructure, error) {
	col, err := c.find(ctx, o.Name)
	if err != nil {
		return driver.TableStructure{}, err
	}
	s, err := c.sample(ctx, o.Name, true)
	if err != nil {
		return driver.TableStructure{}, err
	}
	ts := driver.TableStructure{Columns: []driver.StructColumn{}, Indexes: []driver.StructIndex{}, Constraints: []driver.StructConstraint{},
		Triggers: []driver.StructTrigger{}, Views: []string{}, RowEstimate: -1}
	rules := validator(col.Options.Validator)
	var ixs []index
	if col.Type != "view" {
		if ixs, err = c.indexes(ctx, o.Name); err != nil {
			return ts, err
		}
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		if n, err := c.db.Collection(o.Name).EstimatedDocumentCount(cctx); err == nil {
			ts.RowEstimate = n
		}
		cancel()
	}
	unique := map[string]bool{}
	for _, ix := range ixs {
		if f := ix.fields(); ix.Unique && len(f) == 1 && len(ix.Partial) == 0 {
			unique[f[0]] = true
		}
		ts.Indexes = append(ts.Indexes, driver.StructIndex{Name: ix.Name, Definition: ix.definition(), Primary: ix.Name == "_id_", Unique: ix.Unique || ix.Name == "_id_", Valid: true})
	}
	for _, f := range s.cols {
		sc := driver.StructColumn{Name: f.Name, Type: f.Type, NotNull: f.Name == "_id" || rules.required[f.Name]}
		if f.Name == "_id" {
			sc.Keys = append(sc.Keys, "pk")
		} else if unique[f.Name] {
			sc.Keys = append(sc.Keys, "unique")
		}
		sc.Choices = rules.choices[f.Name]
		if len(rules.choices[f.Name]) > 0 || rules.required[f.Name] {
			sc.Checks = append(sc.Checks, "validator")
		}
		ts.Columns = append(ts.Columns, sc)
	}
	if len(col.Options.Validator) > 0 {
		ts.Constraints = append(ts.Constraints, driver.StructConstraint{Name: "validator", Kind: "check",
			Definition: string(text(bson.RawValue{Type: bson.TypeEmbeddedDocument, Value: col.Options.Validator}))})
	}
	all, err := c.collections(ctx)
	if err != nil {
		return ts, err
	}
	for _, v := range all {
		if v.Type == "view" && v.Options.ViewOn == o.Name {
			ts.Views = append(ts.Views, v.Name)
		}
	}
	return ts, nil
}

// rules are what a $jsonSchema validator says of top-level fields.
type rules struct {
	required map[string]bool
	choices  map[string][]string
}

func validator(v bson.Raw) rules {
	r := rules{required: map[string]bool{}, choices: map[string][]string{}}
	if len(v) == 0 {
		return r
	}
	schema, err := v.LookupErr("$jsonSchema")
	if err != nil || schema.Type != bson.TypeEmbeddedDocument {
		return r
	}
	if req, err := schema.Document().LookupErr("required"); err == nil && req.Type == bson.TypeArray {
		vals, _ := req.Array().Values()
		for _, f := range vals {
			if s, ok := f.StringValueOK(); ok {
				r.required[s] = true
			}
		}
	}
	props, err := schema.Document().LookupErr("properties")
	if err != nil || props.Type != bson.TypeEmbeddedDocument {
		return r
	}
	elems, _ := props.Document().Elements()
	for _, e := range elems {
		if e.Value().Type != bson.TypeEmbeddedDocument {
			continue
		}
		enum, err := e.Value().Document().LookupErr("enum")
		if err != nil || enum.Type != bson.TypeArray {
			continue
		}
		vals, _ := enum.Array().Values()
		for _, x := range vals {
			r.choices[e.Key()] = append(r.choices[e.Key()], string(text(x)))
		}
	}
	return r
}

func (c *mgConn) Routine(context.Context, driver.Object) (driver.RoutineInfo, error) {
	return driver.RoutineInfo{}, errors.ErrUnsupported
}

func (c *mgConn) TryRoutine(context.Context, driver.Object, []*string, int) (driver.TryResult, error) {
	return driver.TryResult{}, errors.ErrUnsupported
}

func (c *mgConn) PlanStructure(context.Context, driver.Object, []driver.ColumnChange) (driver.StructurePlan, error) {
	return driver.StructurePlan{}, errors.ErrUnsupported
}

func (c *mgConn) ApplyStructure(context.Context, driver.Object, []driver.ColumnChange, time.Duration) (driver.StructurePlan, error) {
	return driver.StructurePlan{}, errors.ErrUnsupported
}

func (c *mgConn) CheckRows(context.Context, driver.Object, []driver.RowChange) (driver.RowsPlan, error) {
	return driver.RowsPlan{}, errors.ErrUnsupported
}

func (c *mgConn) ApplyRows(context.Context, driver.Object, []driver.RowChange, time.Duration) (driver.RowsResult, error) {
	return driver.RowsResult{}, errors.ErrUnsupported
}
