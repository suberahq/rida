package mongo

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/suberahq/rida/internal/driver"
)

// An import adds each row as a document, its values typed as the field
// holds them in the collection's sample; a field the sample lacks takes
// text. An empty value leaves the field out. Rows whose _id, or the
// fields of a unique index, match a document already there are skipped
// or update it. MongoDB writes without a transaction here, so a batch
// that fails keeps the documents before it, and the undo script deletes
// what was added and puts updated fields back.

// importBatch is how many documents one insertMany writes.
const importBatch = 1000

// importPlan is a checked import.
type importPlan struct {
	check driver.ImportCheck
	docs  []bson.D
	bad   map[int]bool
	// filters find each row's document by the match key; nil without one.
	filters []bson.D
	// existing are the documents already there, by row.
	existing map[int]bson.Raw
}

// uniqueKeys are the collection's keys that tell documents apart: _id,
// then unique indexes on plain fields that are neither partial nor
// sparse, which leave some documents out.
func (c *mgConn) uniqueKeys(ctx context.Context, coll string) ([][]string, error) {
	keys := [][]string{{"_id"}}
	idx, err := c.indexes(ctx, coll)
	if err != nil {
		return nil, err
	}
	for _, ix := range idx {
		if !ix.Unique || ix.Sparse || len(ix.Partial) > 0 || ix.Name == "_id_" {
			continue
		}
		elems, err := ix.Key.Elements()
		if err != nil {
			continue
		}
		var fields []string
		for _, e := range elems {
			// 1 or -1; text, hashed and 2d keys are not values to match.
			if e.Value().Type == bson.TypeString {
				fields = nil
				break
			}
			fields = append(fields, e.Key())
		}
		if len(fields) > 0 {
			keys = append(keys, fields)
		}
	}
	return keys, nil
}

func (c *mgConn) CheckImport(ctx context.Context, o driver.Object, in driver.ImportRows) (driver.ImportCheck, error) {
	t, err := c.docColl(ctx, o)
	if err != nil {
		return driver.ImportCheck{}, err
	}
	p, err := c.checkImport(ctx, t, in)
	return p.check, err
}

// checkImport types each row's values, then finds rows repeated in the
// file or already in the collection.
func (c *mgConn) checkImport(ctx context.Context, t *docColl, in driver.ImportRows) (*importPlan, error) {
	p := &importPlan{bad: map[int]bool{}, existing: map[int]bson.Raw{}}
	ch := &p.check
	*ch = driver.ImportCheck{Problems: []driver.RowProblem{}, Missing: []string{}, Duplicates: map[int]int{},
		Existing: map[int]string{}, Triggers: []string{}, Preview: [][]*string{}}
	seen := map[string]bool{}
	for _, f := range in.Columns {
		switch {
		case f == "":
			return p, errors.New("a column has no name")
		case strings.HasPrefix(f, "$") || strings.Contains(f, "."):
			return p, fmt.Errorf("%s cannot name a field: a field name may not start with $ or hold a dot", f)
		case seen[f]:
			return p, fmt.Errorf("%s is imported twice", f)
		}
		seen[f] = true
	}
	if len(in.Columns) == 0 {
		return p, errors.New("no columns are imported")
	}
	keys, err := c.uniqueKeys(ctx, t.name)
	if err != nil {
		return p, err
	}
	for _, k := range keys {
		all := true
		for _, f := range k {
			all = all && seen[f]
		}
		if all {
			ch.Match = k
			break
		}
	}

	p.docs = make([]bson.D, len(in.Rows))
	for i, r := range in.Rows {
		if len(r) != len(in.Columns) {
			return p, fmt.Errorf("row %d has %d values for %d columns", i+1, len(r), len(in.Columns))
		}
		var doc bson.D
		for j, f := range in.Columns {
			if r[j] == nil {
				continue
			}
			v, err := t.value(r[j], f, bson.RawValue{})
			if err != nil {
				ch.Problems = append(ch.Problems, driver.RowProblem{Change: i, Column: f, Message: upper(err.Error())})
				p.bad[i] = true
				continue
			}
			doc = append(doc, bson.E{Key: f, Value: v})
		}
		p.docs[i] = doc
	}

	if ch.Match != nil {
		p.filters = make([]bson.D, len(in.Rows))
		first := map[string]int{}
		coll := c.db.Collection(t.name)
		for i, doc := range p.docs {
			if p.bad[i] {
				continue
			}
			f, k, ok := matchFilter(doc, ch.Match)
			if !ok {
				continue
			}
			p.filters[i] = f
			if j, dup := first[k]; dup {
				ch.Duplicates[i] = j
				continue
			}
			first[k] = i
			var there bson.Raw
			err := coll.FindOne(ctx, f).Decode(&there)
			switch {
			case err == nil:
				p.existing[i] = there
				ch.Existing[i] = "_id " + string(text(there.Lookup("_id")))
			case !errors.Is(err, mongo.ErrNoDocuments):
				return p, err
			}
		}
	}
	for i, doc := range p.docs {
		if len(ch.Preview) == 5 {
			break
		}
		_, dup := ch.Duplicates[i]
		_, exists := ch.Existing[i]
		if p.bad[i] || dup || exists {
			continue
		}
		raw, err := bson.Marshal(doc)
		if err != nil {
			continue
		}
		row := make([]*string, len(in.Columns))
		for j, f := range in.Columns {
			if v, err := bson.Raw(raw).LookupErr(f); err == nil {
				if b := text(v); b != nil {
					s := string(b)
					row[j] = &s
				}
			}
		}
		ch.Preview = append(ch.Preview, row)
	}
	return p, nil
}

// matchFilter finds a document by the match key's values in doc; ok is
// false when one is left out, since a missing field matches nothing
// imported.
func matchFilter(doc bson.D, match []string) (bson.D, string, bool) {
	var f bson.D
	var parts []string
	for _, k := range match {
		found := false
		for _, e := range doc {
			if e.Key == k {
				f = append(f, e)
				parts = append(parts, literalOf(e.Value))
				found = true
				break
			}
		}
		if !found {
			return nil, "", false
		}
	}
	return f, strings.Join(parts, "\x00"), true
}

func (c *mgConn) ApplyImport(ctx context.Context, o driver.Object, in driver.ImportRows, _ driver.ImportOptions) (driver.ImportResult, error) {
	res := driver.ImportResult{Undo: []string{}}
	t, err := c.docColl(ctx, o)
	if err != nil {
		return res, err
	}
	p, err := c.checkImport(ctx, t, in)
	res.Check = p.check
	if err != nil {
		return res, err
	}
	check := p.check
	if in.OnMatch == driver.ImportStop && len(check.Existing) > 0 {
		return res, driver.ErrImportMatches
	}
	var inserts, updates []int
	for i := range in.Rows {
		_, dup := check.Duplicates[i]
		_, exists := check.Existing[i]
		switch {
		case p.bad[i] || dup || exists && in.OnMatch != driver.ImportUpdate:
		case exists:
			updates = append(updates, i)
		default:
			inserts = append(inserts, i)
		}
	}
	if len(inserts)+len(updates) == 0 {
		return res, driver.ErrImportNothing
	}
	name := "db.getCollection(" + strconv.Quote(t.name) + ")"
	res.Statement = name + ".insertMany([…])"
	if len(updates) > 0 {
		res.Statement += "; " + name + ".updateOne({" + strings.Join(check.Match, ", ") + "}, {$set: …})"
	}
	coll := c.db.Collection(t.name)
	var added []any
	var olds []bson.D // each updated document's filter, then $set and $unset putting it back
	fail := func(err error, rest ...[]int) (driver.ImportResult, error) {
		res.Failed = err
		for _, r := range rest {
			res.FailedRows = append(res.FailedRows, r...)
		}
		res.Undo = undoImport(name, added, olds)
		return res, err
	}

	// Updates first, one document at a time, each read as it was.
	for u, i := range updates {
		was := p.existing[i]
		var set bson.D
		for _, e := range p.docs[i] {
			if !contains(check.Match, e.Key) {
				set = append(set, e)
			}
		}
		if len(set) > 0 {
			r, err := coll.UpdateOne(ctx, bson.D{{Key: "_id", Value: was.Lookup("_id")}}, bson.D{{Key: "$set", Value: set}})
			if err != nil {
				return fail(err, updates[u:], inserts)
			}
			if r.MatchedCount == 0 {
				// Deleted since the check: add it instead.
				inserts = append(inserts, i)
				continue
			}
			var back, gone bson.D
			for _, e := range set {
				if v, err := was.LookupErr(e.Key); err == nil {
					back = append(back, bson.E{Key: e.Key, Value: v})
				} else {
					gone = append(gone, bson.E{Key: e.Key, Value: ""})
				}
			}
			olds = append(olds, bson.D{{Key: "_id", Value: was.Lookup("_id")}}, back, gone)
		}
		res.Updated = append(res.Updated, i)
	}

	// Then inserts, a batch at a time, unordered so a document another
	// session added since the check is a conflict and the rest go in.
	for at := 0; at < len(inserts); at += importBatch {
		batch := inserts[at:min(at+importBatch, len(inserts))]
		docs := make([]any, len(batch))
		for b, i := range batch {
			d := p.docs[i]
			// The _id is made here, so undo knows each one.
			if !hasField(d, "_id") {
				d = append(bson.D{{Key: "_id", Value: bson.NewObjectID()}}, d...)
				p.docs[i] = d
			}
			docs[b] = d
		}
		_, err := coll.InsertMany(ctx, docs, options.InsertMany().SetOrdered(false))
		failed := map[int]error{}
		var bulk mongo.BulkWriteException
		switch {
		case err == nil:
		case errors.As(err, &bulk) && bulk.WriteConcernError == nil:
			for _, we := range bulk.WriteErrors {
				failed[we.Index] = we
			}
		default:
			// The batch's outcome is unknown: count none of it.
			return fail(err, inserts[at:])
		}
		var stop error
		var stopped []int
		for b, i := range batch {
			e, bad := failed[b]
			switch {
			case !bad:
				res.Added = append(res.Added, i)
				for _, e := range p.docs[i] {
					if e.Key == "_id" {
						added = append(added, e.Value)
					}
				}
			case mongo.IsDuplicateKeyError(e):
				res.Conflicts = append(res.Conflicts, i)
			default:
				if stop == nil {
					stop = fmt.Errorf("row %d: %w", i+1, e)
				}
				stopped = append(stopped, i)
			}
		}
		if stop != nil {
			return fail(stop, stopped, inserts[at+len(batch):])
		}
	}
	res.Undo = undoImport(name, added, olds)
	return res, nil
}

// undoImport puts updated documents' fields back and deletes the added
// documents, a few hundred per statement.
func undoImport(name string, added []any, olds []bson.D) []string {
	out := []string{}
	for at := 0; at+2 < len(olds); at += 3 {
		update := bson.D{}
		if len(olds[at+1]) > 0 {
			update = append(update, bson.E{Key: "$set", Value: olds[at+1]})
		}
		if len(olds[at+2]) > 0 {
			update = append(update, bson.E{Key: "$unset", Value: olds[at+2]})
		}
		out = append(out, name+".updateOne("+literalOf(olds[at])+", "+literalOf(update)+")")
	}
	for at := 0; at < len(added); at += 500 {
		ids := bson.A{}
		for _, id := range added[at:min(at+500, len(added))] {
			ids = append(ids, id)
		}
		out = append(out, name+".deleteMany("+literalOf(bson.D{{Key: "_id", Value: bson.D{{Key: "$in", Value: ids}}}})+")")
	}
	return out
}

func hasField(d bson.D, k string) bool {
	for _, e := range d {
		if e.Key == k {
			return true
		}
	}
	return false
}
