package mongo

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/suberahq/rida/internal/driver"
)

// The grid edits a document's top-level fields, each shown as text. A
// value goes back as the type its field holds in the document, or in the
// collection's sample when the document lacks it; documents and arrays
// are read as Extended JSON. Each change applies only while the document
// still holds what Rida read, so an edit never overwrites someone else's.
// MongoDB changes one document at a time without a transaction, so a
// commit that fails part way keeps the changes before it.

// errView is the answer for a view, which holds no documents of its own.
var errView = errors.New("a view holds no documents of its own; change the collection it reads")

// noKind are the types Rida does not write from the grid.
var noKind = map[string]string{"binData": "binary data", "regex": "regular expressions", "timestamp": "timestamps",
	"javascript": "JavaScript", "minKey": "MinKey", "maxKey": "MaxKey", "dbPointer": "DBPointer", "symbol": "symbols"}

// docColl is a collection being edited.
type docColl struct {
	name  string
	types map[string]string
}

func (c *mgConn) docColl(ctx context.Context, o driver.Object) (*docColl, error) {
	if o.Kind == driver.KindView {
		return nil, errView
	}
	s, err := c.sample(ctx, o.Name, false)
	if err != nil {
		return nil, err
	}
	return &docColl{name: o.Name, types: s.types}, nil
}

// prepared is a change read against the document it changes.
type prepared struct {
	// filter matches the document only while it holds what was read.
	filter bson.D
	id     any
	// set and unset are an update's; doc an insert's, or what a delete
	// removes.
	set, unset bson.D
	doc        bson.Raw
	insert     bson.D
}

// value turns text from the grid into the value a field holds.
func (t *docColl) value(s *string, field string, now bson.RawValue) (any, error) {
	if s == nil {
		return nil, nil
	}
	kind := ""
	if now.Type != 0 && now.Type != bson.TypeNull && now.Type != bson.TypeUndefined {
		kind = typeName(now.Type)
		if now.Type == bson.TypeBinary {
			if sub, data := now.Binary(); sub == 4 && len(data) == 16 {
				kind = "uuid"
			}
		}
	} else if k := t.types[field]; k != "" {
		kind = k
	}
	if label, ok := noKind[kind]; ok {
		return nil, fmt.Errorf("Rida does not write %s from the grid; change it with a statement", label)
	}
	switch kind {
	case "object", "array":
		var d bson.D
		if err := bson.UnmarshalExtJSON([]byte(`{"v":`+*s+`}`), false, &d); err != nil || len(d) != 1 {
			return nil, fmt.Errorf("not valid JSON for an %s", map[string]string{"object": "embedded document", "array": "array"}[kind])
		}
		v := d[0].Value
		if _, isArr := v.(bson.A); kind == "array" && !isArr {
			return nil, errors.New("not an array: write it as [ … ]")
		}
		if _, isDoc := v.(bson.D); kind == "object" && !isDoc {
			return nil, errors.New("not an embedded document: write it as { … }")
		}
		return v, nil
	case "", "null", "mixed", "string":
		return *s, nil
	}
	return convert(*s, kind, "")
}

// matches says whether a document's field holds the text read.
func matches(doc bson.Raw, field string, want *string) bool {
	v, err := doc.LookupErr(field)
	if err != nil || v.Type == bson.TypeNull || v.Type == bson.TypeUndefined {
		return want == nil
	}
	return want != nil && string(text(v)) == *want
}

// current reads the document a change names by its _id, or nil when it
// is gone.
func (c *mgConn) current(ctx context.Context, t *docColl, key map[string]string) (bson.Raw, any, error) {
	k, ok := key["_id"]
	if !ok {
		return nil, nil, driver.ErrNoPrimaryKey
	}
	// The _id as its sampled type first, then as an ObjectId, text or a
	// number: a collection may mix them.
	var tries []any
	if id, err := convert(k, t.types["_id"], ""); err == nil {
		tries = append(tries, id)
	}
	if id, err := bson.ObjectIDFromHex(k); err == nil {
		tries = append(tries, id)
	}
	tries = append(tries, k)
	if n, err := strconv.ParseInt(k, 10, 64); err == nil {
		tries = append(tries, int32(n), n)
	}
	coll := c.db.Collection(t.name)
	for _, id := range tries {
		var doc bson.Raw
		err := coll.FindOne(ctx, bson.D{{Key: "_id", Value: id}}).Decode(&doc)
		if err == nil {
			return doc, doc.Lookup("_id"), nil
		}
		if !errors.Is(err, mongo.ErrNoDocuments) {
			return nil, nil, err
		}
	}
	return nil, nil, nil
}

// prepare reads changes against their documents: problems, the shell
// statements, and what runs.
func (c *mgConn) prepare(ctx context.Context, t *docColl, changes []driver.RowChange) (driver.RowsPlan, []prepared, error) {
	p := driver.RowsPlan{Statements: []string{}, Problems: []driver.RowProblem{}, Triggers: []string{}, Effects: []string{}}
	out := make([]prepared, len(changes))
	problem := func(i int, col, msg string) {
		p.Problems = append(p.Problems, driver.RowProblem{Change: i, Column: col, Message: msg})
	}
	coll := "db.getCollection(" + strconv.Quote(t.name) + ")"
	for i, ch := range changes {
		pr := &out[i]
		switch ch.Kind {
		case driver.RowInsert:
			for _, f := range sortedFields(ch.Values) {
				v, err := t.value(ch.Values[f], f, bson.RawValue{})
				if err != nil {
					problem(i, f, upper(err.Error()))
					continue
				}
				if f == "_id" && v == nil {
					continue
				}
				pr.insert = append(pr.insert, bson.E{Key: f, Value: v})
			}
			p.Statements = append(p.Statements, coll+".insertOne("+literalOf(pr.insert)+")")
		case driver.RowUpdate, driver.RowDelete:
			doc, id, err := c.current(ctx, t, ch.Key)
			if err != nil {
				return p, nil, err
			}
			if doc == nil {
				problem(i, "", "No document has this _id any more; it was deleted since it was read")
				p.Statements = append(p.Statements, "")
				continue
			}
			pr.doc, pr.id = doc, id
			pr.filter = bson.D{{Key: "_id", Value: id}}
			// The fields a change depends on: an update's own, a
			// delete's every one.
			check := map[string]bool{}
			if ch.Kind == driver.RowUpdate {
				for f := range ch.Values {
					check[f] = true
				}
			} else {
				for f := range ch.Original {
					check[f] = true
				}
			}
			changed := false
			for _, f := range sortedKeys(check) {
				if f == "_id" {
					continue
				}
				if orig, ok := ch.Original[f]; ok && !matches(doc, f, orig) {
					changed = true
				}
				if v, err := doc.LookupErr(f); err == nil {
					pr.filter = append(pr.filter, bson.E{Key: f, Value: v})
				} else {
					pr.filter = append(pr.filter, bson.E{Key: f, Value: bson.D{{Key: "$exists", Value: false}}})
				}
			}
			if changed {
				problem(i, "", "The document was changed since it was read; read it again to edit it")
			}
			if ch.Kind == driver.RowDelete {
				p.Statements = append(p.Statements, coll+".deleteOne("+literalOf(bson.D{{Key: "_id", Value: id}})+")")
				continue
			}
			for _, f := range sortedFields(ch.Values) {
				if f == "_id" {
					problem(i, f, "A document's _id cannot change; insert a copy with the new _id and delete this one")
					continue
				}
				now, _ := doc.LookupErr(f)
				v, err := t.value(ch.Values[f], f, now)
				if err != nil {
					problem(i, f, upper(err.Error()))
					continue
				}
				pr.set = append(pr.set, bson.E{Key: f, Value: v})
			}
			p.Statements = append(p.Statements, coll+".updateOne("+literalOf(bson.D{{Key: "_id", Value: id}})+", "+literalOf(bson.D{{Key: "$set", Value: pr.set}})+")")
		default:
			return p, nil, fmt.Errorf("unknown change %q", ch.Kind)
		}
	}
	return p, out, nil
}

func (c *mgConn) CheckRows(ctx context.Context, o driver.Object, changes []driver.RowChange) (driver.RowsPlan, error) {
	t, err := c.docColl(ctx, o)
	if err != nil {
		return driver.RowsPlan{}, err
	}
	p, _, err := c.prepare(ctx, t, changes)
	return p, err
}

// ApplyRows makes the changes one by one, each only while its document
// holds what was read.
func (c *mgConn) ApplyRows(ctx context.Context, o driver.Object, changes []driver.RowChange, _ time.Duration) (driver.RowsResult, error) {
	res := driver.RowsResult{Undo: []string{}}
	t, err := c.docColl(ctx, o)
	if err != nil {
		return res, err
	}
	p, prep, err := c.prepare(ctx, t, changes)
	res.Plan = p
	if err != nil {
		return res, err
	}
	if len(p.Problems) > 0 {
		return res, driver.ErrRowProblems
	}
	coll := c.db.Collection(t.name)
	name := "db.getCollection(" + strconv.Quote(t.name) + ")"
	var undo []string
	partly := func(i int, err error) (driver.RowsResult, error) {
		res.Undo = reversed(undo)
		return res, &driver.RowError{Change: i, Err: err, Saved: i}
	}
	for i, ch := range changes {
		pr := prep[i]
		switch ch.Kind {
		case driver.RowInsert:
			r, err := coll.InsertOne(ctx, pr.insert)
			if err != nil {
				return partly(i, err)
			}
			var stored bson.Raw
			if err := coll.FindOne(ctx, bson.D{{Key: "_id", Value: r.InsertedID}}).Decode(&stored); err != nil {
				return partly(i, err)
			}
			id := stored.Lookup("_id")
			res.Applied = append(res.Applied, driver.RowChange{Kind: driver.RowInsert, Key: map[string]string{"_id": string(text(id))}, Values: texts(stored, nil)})
			undo = append(undo, name+".deleteOne("+literalOf(bson.D{{Key: "_id", Value: id}})+")")
		case driver.RowUpdate:
			r, err := coll.UpdateOne(ctx, pr.filter, bson.D{{Key: "$set", Value: pr.set}})
			if err != nil {
				return partly(i, err)
			}
			if r.MatchedCount == 0 {
				return partly(i, driver.ErrRowChanged)
			}
			var stored bson.Raw
			if err := coll.FindOne(ctx, bson.D{{Key: "_id", Value: pr.id}}).Decode(&stored); err != nil {
				return partly(i, err)
			}
			fields := map[string]bool{}
			var back, gone bson.D
			for _, e := range pr.set {
				fields[e.Key] = true
				if v, err := pr.doc.LookupErr(e.Key); err == nil {
					back = append(back, bson.E{Key: e.Key, Value: v})
				} else {
					gone = append(gone, bson.E{Key: e.Key, Value: ""})
				}
			}
			res.Applied = append(res.Applied, driver.RowChange{Kind: driver.RowUpdate, Key: ch.Key, Values: texts(stored, fields), Original: texts(pr.doc, fields)})
			update := bson.D{}
			if len(back) > 0 {
				update = append(update, bson.E{Key: "$set", Value: back})
			}
			if len(gone) > 0 {
				update = append(update, bson.E{Key: "$unset", Value: gone})
			}
			undo = append(undo, name+".updateOne("+literalOf(bson.D{{Key: "_id", Value: pr.id}})+", "+literalOf(update)+")")
		case driver.RowDelete:
			r, err := coll.DeleteOne(ctx, pr.filter)
			if err != nil {
				return partly(i, err)
			}
			if r.DeletedCount == 0 {
				return partly(i, driver.ErrRowChanged)
			}
			res.Applied = append(res.Applied, driver.RowChange{Kind: driver.RowDelete, Key: ch.Key, Values: texts(pr.doc, nil)})
			undo = append(undo, name+".insertOne("+literalOf(pr.doc)+")")
		}
	}
	res.Undo = reversed(undo)
	return res, nil
}

// texts are a document's fields as the grid shows them; only those in
// fields, when given.
func texts(doc bson.Raw, fields map[string]bool) map[string]*string {
	out := map[string]*string{}
	elems, _ := doc.Elements()
	for _, e := range elems {
		if fields != nil && !fields[e.Key()] {
			continue
		}
		if b := text(e.Value()); b != nil {
			s := string(b)
			out[e.Key()] = &s
		} else {
			out[e.Key()] = nil
		}
	}
	for f := range fields {
		if _, ok := out[f]; !ok {
			out[f] = nil
		}
	}
	return out
}

func reversed(s []string) []string {
	out := make([]string, len(s))
	for i, v := range s {
		out[len(s)-1-i] = v
	}
	return out
}

func sortedFields(m map[string]*string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] == "_id" || (keys[j] != "_id" && keys[i] < keys[j]) })
	return keys
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func upper(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// literalOf writes a value as the shell, and Rida's reading of it, takes
// it back: ObjectId("…"), ISODate("…"), NumberLong("…") and so on.
func literalOf(v any) string {
	raw, err := bson.Marshal(bson.D{{Key: "v", Value: v}})
	if err != nil {
		return "null"
	}
	var b strings.Builder
	literal(&b, bson.Raw(raw).Lookup("v"))
	return b.String()
}

func literal(b *strings.Builder, v bson.RawValue) {
	switch v.Type {
	case bson.TypeString:
		b.WriteString(quote(v.StringValue()))
	case bson.TypeInt32:
		b.WriteString(strconv.FormatInt(int64(v.Int32()), 10))
	case bson.TypeInt64:
		b.WriteString(`NumberLong("` + strconv.FormatInt(v.Int64(), 10) + `")`)
	case bson.TypeDouble:
		f := v.Double()
		switch {
		case math.IsNaN(f) || math.IsInf(f, 0):
			b.WriteString(`Double("` + strconv.FormatFloat(f, 'g', -1, 64) + `")`)
		case f == math.Trunc(f) && math.Abs(f) < 1e15:
			b.WriteString("Double(" + strconv.FormatFloat(f, 'f', -1, 64) + ")")
		default:
			b.WriteString(strconv.FormatFloat(f, 'g', -1, 64))
		}
	case bson.TypeDecimal128:
		b.WriteString(`NumberDecimal("` + v.Decimal128().String() + `")`)
	case bson.TypeBoolean:
		b.WriteString(strconv.FormatBool(v.Boolean()))
	case bson.TypeNull, bson.TypeUndefined:
		b.WriteString("null")
	case bson.TypeObjectID:
		b.WriteString(`ObjectId("` + v.ObjectID().Hex() + `")`)
	case bson.TypeDateTime:
		b.WriteString(`ISODate("` + time.UnixMilli(v.DateTime()).UTC().Format("2006-01-02T15:04:05.000Z") + `")`)
	case bson.TypeBinary:
		if sub, data := v.Binary(); sub == 4 && len(data) == 16 {
			b.WriteString(`UUID("` + string(text(v)) + `")`)
		} else {
			b.WriteString("null /* binary data Rida cannot write back */")
		}
	case bson.TypeRegex:
		p, o := v.Regex()
		b.WriteString("RegExp(" + quote(p) + ", " + quote(o) + ")")
	case bson.TypeTimestamp:
		t, i := v.Timestamp()
		fmt.Fprintf(b, "Timestamp(%d, %d)", t, i)
	case bson.TypeMinKey:
		b.WriteString("MinKey()")
	case bson.TypeMaxKey:
		b.WriteString("MaxKey()")
	case bson.TypeEmbeddedDocument:
		elems, _ := v.Document().Elements()
		b.WriteByte('{')
		for i, e := range elems {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(quote(e.Key()) + ": ")
			literal(b, e.Value())
		}
		b.WriteByte('}')
	case bson.TypeArray:
		vals, _ := v.Array().Values()
		b.WriteByte('[')
		for i, e := range vals {
			if i > 0 {
				b.WriteString(", ")
			}
			literal(b, e)
		}
		b.WriteByte(']')
	default:
		b.WriteString("null /* " + v.Type.String() + " Rida cannot write back */")
	}
}
