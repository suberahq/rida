package weaviate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// class is a collection as /v1/schema describes it.
type class struct {
	Name              string     `json:"class"`
	Description       string     `json:"description"`
	Properties        []property `json:"properties"`
	Vectorizer        string     `json:"vectorizer"`
	VectorIndex       string     `json:"vectorIndexType"`
	VectorIndexConfig struct {
		Distance string `json:"distance"`
	} `json:"vectorIndexConfig"`
	VectorConfig map[string]struct {
		// Vectorizer names its module, keyed by name: {"none": {}}.
		Vectorizer        map[string]json.RawMessage `json:"vectorizer"`
		VectorIndexType   string                     `json:"vectorIndexType"`
		VectorIndexConfig struct {
			Distance string `json:"distance"`
		} `json:"vectorIndexConfig"`
	} `json:"vectorConfig"`
	InvertedIndexConfig struct {
		IndexNullState      bool `json:"indexNullState"`
		IndexTimestamps     bool `json:"indexTimestamps"`
		IndexPropertyLength bool `json:"indexPropertyLength"`
	} `json:"invertedIndexConfig"`
	MultiTenancyConfig struct {
		Enabled bool `json:"enabled"`
	} `json:"multiTenancyConfig"`
	ReplicationConfig struct {
		Factor int `json:"factor"`
	} `json:"replicationConfig"`
	// raw is the collection's definition as the server wrote it.
	raw json.RawMessage
}

// property is one of a collection's properties.
type property struct {
	Name              string     `json:"name"`
	DataType          []string   `json:"dataType"`
	Description       string     `json:"description"`
	Tokenization      string     `json:"tokenization"`
	IndexFilterable   *bool      `json:"indexFilterable"`
	IndexSearchable   *bool      `json:"indexSearchable"`
	IndexRangeFilters *bool      `json:"indexRangeFilters"`
	NestedProperties  []property `json:"nestedProperties"`
}

// primitives are Weaviate's own data types; any other names a collection
// the property refers to.
var primitives = map[string]bool{
	"text": true, "string": true, "int": true, "number": true, "boolean": true, "date": true, "uuid": true, "blob": true,
	"geoCoordinates": true, "phoneNumber": true, "object": true,
	"text[]": true, "string[]": true, "int[]": true, "number[]": true, "boolean[]": true, "date[]": true, "uuid[]": true, "object[]": true,
}

func (p property) isRef() bool { return len(p.DataType) > 0 && !primitives[p.DataType[0]] }

// typeName is the property's type in words: text, int[], → Author.
func (p property) typeName() string {
	if len(p.DataType) == 0 {
		return ""
	}
	if p.isRef() {
		return "→ " + strings.Join(p.DataType, " | ")
	}
	return p.DataType[0]
}

// structured reports whether the property's value is an object Rida
// shows whole, as JSON.
func (p property) structured() bool {
	switch p.typeName() {
	case "geoCoordinates", "phoneNumber", "object", "object[]":
		return true
	}
	return false
}

// filterable reports whether a where filter can read the property.
func (p property) filterable() bool { return p.IndexFilterable == nil || *p.IndexFilterable }

func (cl class) prop(name string) (property, bool) {
	for _, p := range cl.Properties {
		if p.Name == name {
			return p, true
		}
	}
	return property{}, false
}

// typeOf is the type of a result column of the collection.
func (cl class) typeOf(col string) string {
	switch col {
	case "_id":
		return "uuid"
	case "_distance", "_certainty", "_score":
		return "number"
	case "_vector":
		return "number[]"
	case "_creationTimeUnix", "_lastUpdateTimeUnix":
		return "int"
	}
	if p, ok := cl.prop(col); ok {
		return p.typeName()
	}
	return ""
}

// columns are the collection's columns: _id, then its properties.
func (cl class) columns() []string {
	out := []string{"_id"}
	for _, p := range cl.Properties {
		out = append(out, p.Name)
	}
	return out
}

// selection writes the fields that read cols, all of them when none:
// _id and other _ columns under _additional, references as the ids they
// point to, and structured values whole.
func (cl class) selection(c *wvConn, cols []string) (string, error) {
	if len(cols) == 0 {
		cols = cl.columns()
	}
	var fields, additional []string
	at := -1 // where _additional goes: at the first _ column
	for _, col := range cols {
		if rest, ok := strings.CutPrefix(col, "_"); ok {
			if at < 0 {
				at = len(fields)
			}
			additional = append(additional, rest)
			continue
		}
		p, ok := cl.prop(col)
		if !ok {
			return "", fmt.Errorf("%s has no property %s", cl.Name, col)
		}
		f, err := c.field(p)
		if err != nil {
			return "", err
		}
		fields = append(fields, f)
	}
	if len(additional) > 0 {
		fields = slices.Insert(fields, at, "_additional { "+strings.Join(additional, " ")+" }")
	}
	return strings.Join(fields, " "), nil
}

// field is the selection that reads a property.
func (c *wvConn) field(p property) (string, error) {
	if p.isRef() {
		var frags []string
		for _, target := range p.DataType {
			frags = append(frags, "... on "+target+" { _additional { id } }")
		}
		return p.Name + " { " + strings.Join(frags, " ") + " }", nil
	}
	switch p.typeName() {
	case "geoCoordinates":
		return p.Name + " { latitude longitude }", nil
	case "phoneNumber":
		return p.Name + " { input internationalFormatted countryCode national nationalFormatted valid }", nil
	case "object", "object[]":
		return p.Name + " { " + nested(p.NestedProperties) + " }", nil
	}
	return p.Name, nil
}

// nested selects every nested property of an object.
func nested(props []property) string {
	var out []string
	for _, p := range props {
		if len(p.NestedProperties) > 0 {
			out = append(out, p.Name+" { "+nested(p.NestedProperties)+" }")
		} else {
			out = append(out, p.Name)
		}
	}
	return strings.Join(out, " ")
}

// collapse folds the fields of a structured property into the property,
// so it is one column.
func (cl class) collapse(fields []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, f := range fields {
		root, _, nestedField := strings.Cut(f, ".")
		if p, ok := cl.prop(root); nestedField && ok && p.structured() {
			f = root
		}
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	return out
}

// schema reads every collection, from the server when fresh is set or
// none has been read.
func (c *wvConn) schema(ctx context.Context, fresh bool) (map[string]class, error) {
	c.mu.Lock()
	cached := c.classes
	c.mu.Unlock()
	if cached != nil && !fresh {
		return cached, nil
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var resp struct {
		Classes []json.RawMessage `json:"classes"`
	}
	if err := c.ep.do(ctx, http.MethodGet, "/v1/schema", nil, &resp); err != nil {
		return nil, c.fail(ctx, err)
	}
	out := make(map[string]class, len(resp.Classes))
	for _, raw := range resp.Classes {
		var cl class
		if err := json.Unmarshal(raw, &cl); err != nil {
			return nil, fmt.Errorf("read the schema: %v", err)
		}
		cl.raw = raw
		out[cl.Name] = cl
	}
	c.mu.Lock()
	c.classes = out
	c.mu.Unlock()
	return out, nil
}

// tenantSep joins a collection with tenants to one of them, in the name
// of the table that reads it: Note/acme. Neither collection nor tenant
// names may hold it.
const tenantSep = "/"

// splitName reads a table's name as its collection and tenant; tenant is
// "" for a collection without tenants.
func splitName(name string) (collection, tenant string) {
	collection, tenant, _ = strings.Cut(name, tenantSep)
	return collection, tenant
}

// maxTenants is as many of a collection's tenants as are listed.
const maxTenants = 500

// tenants lists the tenants of a collection that can be read, sorted:
// cold and offloaded ones answer nothing until they are made active.
func (c *wvConn) tenants(ctx context.Context, collection string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var resp []struct {
		Name   string `json:"name"`
		Status string `json:"activityStatus"`
	}
	if err := c.ep.do(ctx, http.MethodGet, "/v1/schema/"+url.PathEscape(collection)+"/tenants", nil, &resp); err != nil {
		return nil, c.fail(ctx, err)
	}
	var out []string
	for _, t := range resp {
		switch t.Status {
		case "", "HOT", "ACTIVE":
			out = append(out, t.Name)
		}
	}
	sort.Strings(out)
	if len(out) > maxTenants {
		out = out[:maxTenants]
	}
	return out, nil
}

// class is one collection, reading the schema again when it is not known,
// as when it was made since. A table's name with a tenant names its
// collection.
func (c *wvConn) class(ctx context.Context, name string) (class, error) {
	name, _ = splitName(name)
	if name == "" {
		return class{}, errors.New("the query reads no collection")
	}
	classes, err := c.schema(ctx, false)
	if err != nil {
		return class{}, err
	}
	if cl, ok := classes[name]; ok {
		return cl, nil
	}
	if classes, err = c.schema(ctx, true); err != nil {
		return class{}, err
	}
	if cl, ok := classes[name]; ok {
		return cl, nil
	}
	return class{}, fmt.Errorf("there is no collection %s", name)
}

// Objects lists the collections, with their object counts. A collection
// with tenants is a table for each tenant that can be read, as Note/acme,
// since Weaviate reads one tenant at a time.
func (c *wvConn) Objects(ctx context.Context) ([]driver.Object, error) {
	classes, err := c.schema(ctx, true)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(classes))
	for n, cl := range classes {
		if !cl.MultiTenancyConfig.Enabled {
			names = append(names, n)
			continue
		}
		ts, err := c.tenants(ctx, n)
		if err != nil {
			return nil, err
		}
		for _, t := range ts {
			names = append(names, n+tenantSep+t)
		}
	}
	sort.Strings(names)
	counts := c.counts(ctx, names)
	out := make([]driver.Object, len(names))
	for i, n := range names {
		out[i] = driver.Object{Schema: Collections, Name: n, Kind: driver.KindTable, RowEstimate: counts[n], Ref: n}
	}
	return out, nil
}

// counts counts each table's objects in one query, a tenant's by an
// alias; -1 where it cannot.
func (c *wvConn) counts(ctx context.Context, names []string) map[string]int64 {
	out := make(map[string]int64, len(names))
	c.mu.Lock()
	classes := c.classes
	c.mu.Unlock()
	var b strings.Builder
	alias := map[string]string{}
	for i, n := range names {
		out[n] = -1
		coll, tenant := splitName(n)
		switch {
		case tenant != "":
			a := "t" + strconv.Itoa(i)
			alias[a] = n
			b.WriteString(a + ": " + coll + "(tenant: " + quote(tenant) + ") { meta { count } } ")
		case !classes[n].MultiTenancyConfig.Enabled:
			b.WriteString(n + " { meta { count } } ")
		}
	}
	if b.Len() == 0 {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var resp struct {
		Data struct {
			Aggregate map[string][]struct {
				Meta struct {
					Count json.Number `json:"count"`
				} `json:"meta"`
			} `json:"Aggregate"`
		} `json:"data"`
	}
	if c.ep.do(ctx, http.MethodPost, "/v1/graphql", map[string]string{"query": "{ Aggregate { " + b.String() + "} }"}, &resp) != nil {
		return out
	}
	for n, r := range resp.Data.Aggregate {
		if a, ok := alias[n]; ok {
			n = a
		}
		if len(r) == 1 {
			if v, err := r[0].Meta.Count.Int64(); err == nil {
				out[n] = v
			}
		}
	}
	return out
}

// Definition: collections have no source; their definition is in Schema.
func (c *wvConn) Definition(context.Context, driver.Object) (string, error) {
	return "", driver.ErrNoDefinition
}

// Columns are _id and the collection's properties. A reference points to
// the _id of the collection it names, when it names one.
func (c *wvConn) Columns(ctx context.Context, o driver.Object) ([]driver.TableColumn, error) {
	cl, err := c.class(ctx, o.Name)
	if err != nil {
		return nil, err
	}
	_, tenant := splitName(o.Name)
	out := []driver.TableColumn{{Name: "_id", Type: "uuid", NotNull: true, PrimaryKey: true}}
	for _, p := range cl.Properties {
		col := driver.TableColumn{Name: p.Name, Type: p.typeName()}
		if p.isRef() && len(p.DataType) == 1 {
			if t, ok := c.refTable(ctx, p.DataType[0], tenant); ok {
				col.References = &driver.ColumnRef{Schema: Collections, Table: t, Column: "_id"}
			}
		}
		out = append(out, col)
	}
	return out, nil
}

// refTable is the table a reference to collection reads, from a table of
// tenant: a collection with tenants is read in the same tenant.
func (c *wvConn) refTable(ctx context.Context, collection, tenant string) (string, bool) {
	cl, err := c.class(ctx, collection)
	if err != nil || !cl.MultiTenancyConfig.Enabled {
		return collection, true
	}
	if tenant == "" {
		return "", false
	}
	return collection + tenantSep + tenant, true
}

// References lists the references in any collection to o.
func (c *wvConn) References(ctx context.Context, o driver.Object) ([]driver.Reference, error) {
	classes, err := c.schema(ctx, false)
	if err != nil {
		return nil, err
	}
	target, tenant := splitName(o.Name)
	out := []driver.Reference{}
	for _, cl := range classes {
		table := cl.Name
		if cl.MultiTenancyConfig.Enabled {
			// Only the same tenant's objects can point here.
			if tenant == "" {
				continue
			}
			table += tenantSep + tenant
		}
		for _, p := range cl.Properties {
			if !p.isRef() {
				continue
			}
			for _, t := range p.DataType {
				if t == target {
					out = append(out, driver.Reference{Schema: Collections, Table: table, Name: p.Name, Columns: []string{p.Name}, RefColumns: []string{"_id"}})
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Table != out[j].Table {
			return out[i].Table < out[j].Table
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// Schema describes every collection: properties, the indexes Weaviate
// keeps for them, and each collection's definition as JSON.
func (c *wvConn) Schema(ctx context.Context, schema string) (driver.SchemaInfo, error) {
	info := driver.SchemaInfo{Name: Collections, Tables: []driver.TableInfo{}, ForeignKeys: []driver.ForeignKey{}}
	if schema != Collections {
		return info, nil
	}
	objs, err := c.Objects(ctx)
	if err != nil {
		return info, err
	}
	c.mu.Lock()
	classes := c.classes
	c.mu.Unlock()
	// A collection with tenants is described once, by its first tenant's
	// table, with the objects of all of them.
	seen := map[string]int{}
	for _, o := range objs {
		name, _ := splitName(o.Name)
		if i, ok := seen[name]; ok {
			info.Tables[i].Stats.LiveRows += max(o.RowEstimate, 0)
			continue
		}
		seen[name] = len(info.Tables)
		cl := classes[name]
		cols, err := c.Columns(ctx, o)
		if err != nil {
			return info, err
		}
		t := driver.TableInfo{Object: o, Columns: cols, Indexes: cl.indexes(), DDL: definition(cl)}
		if o.RowEstimate >= 0 {
			t.Stats.LiveRows = o.RowEstimate
		}
		info.Tables = append(info.Tables, t)
		for _, p := range cl.Properties {
			if p.isRef() && len(p.DataType) == 1 {
				info.ForeignKeys = append(info.ForeignKeys, driver.ForeignKey{
					Name: p.Name, Table: cl.Name, Columns: []string{p.Name},
					RefSchema: Collections, RefTable: p.DataType[0], RefColumns: []string{"_id"},
				})
			}
		}
	}
	return info, nil
}

// definition is the collection's definition, indented.
func definition(cl class) string {
	var v any
	if json.Unmarshal(cl.raw, &v) != nil {
		return string(cl.raw)
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return string(cl.raw)
	}
	return string(b)
}

// indexes are the vector indexes and each property's inverted indexes.
func (cl class) indexes() []driver.IndexInfo {
	out := []driver.IndexInfo{{Name: "_id", Columns: []string{"_id"}, Primary: true, Unique: true}}
	for _, v := range cl.vectors() {
		out = append(out, driver.IndexInfo{Name: v.name, Columns: []string{v.describe()}})
	}
	for _, p := range cl.Properties {
		if p.filterable() && !p.structured() {
			out = append(out, driver.IndexInfo{Name: p.Name + " (filter)", Columns: []string{p.Name}})
		}
		if searchable(p) {
			out = append(out, driver.IndexInfo{Name: p.Name + " (search)", Columns: []string{p.Name}})
		}
		if p.IndexRangeFilters != nil && *p.IndexRangeFilters {
			out = append(out, driver.IndexInfo{Name: p.Name + " (range)", Columns: []string{p.Name}})
		}
	}
	return out
}

// searchable reports whether a property has a keyword (BM25) index.
func searchable(p property) bool {
	t := strings.TrimSuffix(p.typeName(), "[]")
	return (t == "text" || t == "string") && (p.IndexSearchable == nil || *p.IndexSearchable)
}

// vector is one of a collection's vector indexes.
type vector struct{ name, kind, distance, vectorizer string }

func (v vector) describe() string {
	s := "vector, " + v.kind
	if v.distance != "" {
		s += ", " + v.distance
	}
	if v.vectorizer != "" && v.vectorizer != "none" {
		s += ", " + v.vectorizer
	}
	return s
}

func (cl class) vectors() []vector {
	if len(cl.VectorConfig) == 0 {
		return []vector{{name: "vector", kind: or(cl.VectorIndex, "hnsw"), distance: cl.VectorIndexConfig.Distance, vectorizer: cl.Vectorizer}}
	}
	names := make([]string, 0, len(cl.VectorConfig))
	for n := range cl.VectorConfig {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []vector
	for _, n := range names {
		v := cl.VectorConfig[n]
		out = append(out, vector{name: "vector " + n, kind: or(v.VectorIndexType, "hnsw"), distance: v.VectorIndexConfig.Distance})
	}
	return out
}

// errNoVectorizer is searching by text a collection whose vectors come
// from elsewhere: only a vectorizer turns text into a vector.
var errNoVectorizer = errors.New("has no vectorizer to turn text into a vector, so it cannot be searched by text; find objects like one of its objects instead")

// nearTarget is the named vector a search by meaning compares: by text,
// the first with a vectorizer; like an object, the first. A collection
// with one unnamed vector has none to name.
func (cl class) nearTarget(text bool) (string, error) {
	if len(cl.VectorConfig) == 0 {
		if text && (cl.Vectorizer == "" || cl.Vectorizer == "none") {
			return "", fmt.Errorf("%s %w", cl.Name, errNoVectorizer)
		}
		return "", nil
	}
	names := make([]string, 0, len(cl.VectorConfig))
	for n := range cl.VectorConfig {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if !text {
			return n, nil
		}
		for m := range cl.VectorConfig[n].Vectorizer {
			if m != "none" {
				return n, nil
			}
		}
	}
	return "", fmt.Errorf("%s %w", cl.Name, errNoVectorizer)
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// CountRows counts each Select's objects with an Aggregate query, which
// takes the same filters as Get.
func (c *wvConn) CountRows(ctx context.Context, sels []driver.Select, max int64) ([]int64, error) {
	out := make([]int64, len(sels))
	for i, sel := range sels {
		out[i] = -1
		where, args, err := whereClause(sel.Filters)
		if err != nil {
			return nil, err
		}
		coll, tenant := splitName(sel.Name)
		var parts []string
		if tenant != "" {
			parts = append(parts, "tenant: "+quote(tenant))
		}
		if where != "" {
			parts = append(parts, where)
		}
		q := "{ Aggregate { " + coll
		if len(parts) > 0 {
			q += "(" + strings.Join(parts, ", ") + ")"
		}
		q += " { meta { count } } } }"
		qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		cols, rows, _, err := c.QueryReadOnly(qctx, q, args, 1, 5*time.Second)
		cancel()
		if err != nil || len(cols) != 1 || len(rows) != 1 || rows[0][0] == nil {
			continue
		}
		var n int64
		if _, err := fmt.Sscan(*rows[0][0], &n); err == nil {
			out[i] = min(n, max+1)
		}
	}
	return out, nil
}

// Structure describes a collection for the structure page.
func (c *wvConn) Structure(ctx context.Context, o driver.Object) (driver.TableStructure, error) {
	cl, err := c.class(ctx, o.Name)
	if err != nil {
		return driver.TableStructure{}, err
	}
	ts := driver.TableStructure{
		// Weaviate gives an object added without an id a new one.
		Columns:     []driver.StructColumn{{Name: "_id", Type: "uuid", NotNull: true, Keys: []string{"pk"}, Default: "a new UUID"}},
		Indexes:     []driver.StructIndex{},
		Constraints: []driver.StructConstraint{},
		Triggers:    []driver.StructTrigger{},
		Views:       []string{},
		RowEstimate: c.counts(ctx, []string{o.Name})[o.Name],
	}
	for _, p := range cl.Properties {
		col := driver.StructColumn{Name: p.Name, Type: p.typeName()}
		if p.isRef() {
			for _, t := range p.DataType {
				col.Keys = append(col.Keys, "fk → "+t+"._id")
			}
		}
		ts.Columns = append(ts.Columns, col)
	}
	for _, v := range cl.vectors() {
		ts.Indexes = append(ts.Indexes, driver.StructIndex{Name: v.name, Definition: v.describe(), Valid: true})
	}
	for _, p := range cl.Properties {
		var kinds []string
		if p.filterable() && !p.structured() {
			kinds = append(kinds, "filter")
		}
		if searchable(p) {
			kinds = append(kinds, "keyword search, "+or(p.Tokenization, "word")+" tokens")
		}
		if p.IndexRangeFilters != nil && *p.IndexRangeFilters {
			kinds = append(kinds, "range")
		}
		if len(kinds) > 0 {
			ts.Indexes = append(ts.Indexes, driver.StructIndex{Name: p.Name, Definition: strings.Join(kinds, "; "), Valid: true})
		}
	}
	return ts, nil
}

func (c *wvConn) Routine(context.Context, driver.Object) (driver.RoutineInfo, error) {
	return driver.RoutineInfo{}, errors.ErrUnsupported
}

func (c *wvConn) TryRoutine(context.Context, driver.Object, []*string, int) (driver.TryResult, error) {
	return driver.TryResult{}, errors.ErrUnsupported
}

func (c *wvConn) PlanStructure(context.Context, driver.Object, []driver.ColumnChange) (driver.StructurePlan, error) {
	return driver.StructurePlan{}, errors.ErrUnsupported
}

func (c *wvConn) ApplyStructure(context.Context, driver.Object, []driver.ColumnChange, time.Duration) (driver.StructurePlan, error) {
	return driver.StructurePlan{}, errors.ErrUnsupported
}
