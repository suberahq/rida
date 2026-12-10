package mongo

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/suberahq/rida/internal/driver"
)

// A backup of a MongoDB database is a script of mongosh statements, one a
// line: each collection dropped and made again with its own options, its
// documents inserted, then its indexes, and the views last. Values are
// written so they read back as the same BSON types: NumberLong, Double,
// NumberDecimal, ISODate, UUID, BinData, Timestamp and the rest. MongoDB
// reads each collection as it is when Rida reaches it; there is no one
// snapshot of the whole database.

// dumpDone ends a whole dump.
const dumpDone = "Dump completed"

// insertBytes is about how large one insertMany of a dump grows.
const insertBytes = 1 << 20

// shell writes a BSON value as a mongosh literal that Rida's parser, and
// mongosh, read back as the same type and value.
func shell(b []byte, v bson.RawValue) ([]byte, error) {
	switch v.Type {
	case bson.TypeNull, bson.TypeUndefined:
		return append(b, "null"...), nil
	case bson.TypeString:
		return append(b, quote(v.StringValue())...), nil
	case bson.TypeSymbol:
		return append(b, quote(v.Symbol())...), nil
	case bson.TypeBoolean:
		return strconv.AppendBool(b, v.Boolean()), nil
	case bson.TypeInt32:
		return strconv.AppendInt(b, int64(v.Int32()), 10), nil
	case bson.TypeInt64:
		return fmt.Appendf(b, "NumberLong(%q)", strconv.FormatInt(v.Int64(), 10)), nil
	case bson.TypeDouble:
		f := v.Double()
		switch {
		case math.IsNaN(f):
			return append(b, "NaN"...), nil
		case math.IsInf(f, 1):
			return append(b, "Infinity"...), nil
		case math.IsInf(f, -1):
			return append(b, `Double("-Infinity")`...), nil
		}
		s := strconv.FormatFloat(f, 'g', -1, 64)
		if !strings.ContainsAny(s, ".e") {
			s += ".0" // so it reads back as a double, not a whole number
		}
		return append(b, s...), nil
	case bson.TypeDecimal128:
		return fmt.Appendf(b, "NumberDecimal(%q)", v.Decimal128().String()), nil
	case bson.TypeObjectID:
		return fmt.Appendf(b, "ObjectId(%q)", v.ObjectID().Hex()), nil
	case bson.TypeDateTime:
		ms := v.DateTime()
		t := time.UnixMilli(ms).UTC()
		if t.Year() >= 1 && t.Year() <= 9999 {
			return fmt.Appendf(b, "ISODate(%q)", t.Format("2006-01-02T15:04:05.000Z")), nil
		}
		return fmt.Appendf(b, "new Date(%d)", ms), nil
	case bson.TypeBinary:
		sub, data := v.Binary()
		if sub == 4 && len(data) == 16 {
			h := hex.EncodeToString(data)
			return fmt.Appendf(b, "UUID(%q)", h[:8]+"-"+h[8:12]+"-"+h[12:16]+"-"+h[16:20]+"-"+h[20:]), nil
		}
		return fmt.Appendf(b, "BinData(%d, %q)", sub, base64.StdEncoding.EncodeToString(data)), nil
	case bson.TypeRegex:
		p, o := v.Regex()
		return fmt.Appendf(b, "RegExp(%s, %s)", quote(p), quote(o)), nil
	case bson.TypeTimestamp:
		t, i := v.Timestamp()
		return fmt.Appendf(b, "Timestamp(%d, %d)", t, i), nil
	case bson.TypeMinKey:
		return append(b, "MinKey()"...), nil
	case bson.TypeMaxKey:
		return append(b, "MaxKey()"...), nil
	case bson.TypeEmbeddedDocument:
		return shellDoc(b, v.Document())
	case bson.TypeArray:
		vals, err := v.Array().Values()
		if err != nil {
			return nil, err
		}
		b = append(b, '[')
		for i, e := range vals {
			if i > 0 {
				b = append(b, ", "...)
			}
			if b, err = shell(b, e); err != nil {
				return nil, err
			}
		}
		return append(b, ']'), nil
	}
	return nil, fmt.Errorf("a value of type %s cannot be written as a mongosh literal", v.Type)
}

// shellDoc writes a document with its fields in order.
func shellDoc(b []byte, d bson.Raw) ([]byte, error) {
	elems, err := d.Elements()
	if err != nil {
		return nil, err
	}
	b = append(b, '{')
	for i, e := range elems {
		if i > 0 {
			b = append(b, ", "...)
		}
		b = append(b, quote(e.Key())...)
		b = append(b, ": "...)
		if b, err = shell(b, e.Value()); err != nil {
			return nil, fmt.Errorf("field %s: %w", e.Key(), err)
		}
	}
	return append(b, '}'), nil
}

// rawCollection is a collection as listCollections gives it, its options
// whole.
type rawCollection struct {
	Name    string   `bson:"name"`
	Type    string   `bson:"type"`
	Options bson.Raw `bson:"options"`
}

func (c *mgConn) Dump(ctx context.Context, w io.Writer, o driver.DumpOptions, progress func(driver.DumpProgress)) error {
	cur, err := c.db.ListCollections(ctx, bson.D{}, options.ListCollections().SetAuthorizedCollections(true))
	if err != nil {
		return err
	}
	var all []rawCollection
	if err := cur.All(ctx, &all); err != nil {
		return err
	}
	var colls, views []rawCollection
	for _, rc := range all {
		switch {
		case strings.HasPrefix(rc.Name, "system."), rc.Type == "timeseries-bucket":
		case rc.Type == "view":
			views = append(views, rc)
		default:
			colls = append(colls, rc)
		}
	}
	byName := func(a, b rawCollection) int { return strings.Compare(a.Name, b.Name) }
	slices.SortFunc(colls, byName)
	slices.SortFunc(views, byName)
	whole := len(o.Tables) == 0
	if !whole {
		chosen := map[string]bool{}
		for _, t := range o.Tables {
			chosen[strings.TrimPrefix(t, c.dbName+".")] = true
		}
		colls = slices.DeleteFunc(colls, func(rc rawCollection) bool { return !chosen[rc.Name] })
		if len(colls) == 0 {
			return errors.New("none of the chosen collections is in the database")
		}
		views = nil
	}

	bw := bufio.NewWriterSize(w, 1<<16)
	fmt.Fprintf(bw, "// Rida dump of MongoDB database %s\n// Server version\t%s\n// Taken %s\n\n", quote(c.dbName), c.version, time.Now().UTC().Format(time.RFC3339))
	for i, rc := range colls {
		progress(driver.DumpProgress{Table: rc.Name, Done: i, Total: len(colls)})
		name := quote(rc.Name)
		fmt.Fprintf(bw, "db.getCollection(%s).drop();\n", name)
		create := []byte("db.createCollection(" + name)
		if len(rc.Options) > 5 {
			create = append(create, ", "...)
			if create, err = shellDoc(create, rc.Options); err != nil {
				return fmt.Errorf("%s: %w", rc.Name, err)
			}
		}
		bw.Write(append(create, ");\n"...))
		if o.Data && !excluded(rc.Name, o.ExcludeData) {
			if err := c.dumpDocs(ctx, bw, rc.Name, func(n int64) {
				progress(driver.DumpProgress{Table: rc.Name, Done: i, Total: len(colls), Rows: n})
			}); err != nil {
				return fmt.Errorf("%s: %w", rc.Name, err)
			}
		}
		if err := c.dumpIndexes(ctx, bw, rc.Name); err != nil {
			return fmt.Errorf("%s: %w", rc.Name, err)
		}
		bw.WriteString("\n")
		if err := bw.Flush(); err != nil {
			return err
		}
	}
	for _, name := range viewOrder(views) {
		rc := views[slices.IndexFunc(views, func(v rawCollection) bool { return v.Name == name })]
		line := []byte(fmt.Sprintf("db.getCollection(%s).drop();\ndb.createCollection(%s, ", quote(rc.Name), quote(rc.Name)))
		if line, err = shellDoc(line, rc.Options); err != nil {
			return fmt.Errorf("%s: %w", rc.Name, err)
		}
		bw.Write(append(line, ");\n"...))
	}
	fmt.Fprintf(bw, "\n// %s on %s\n", dumpDone, time.Now().UTC().Format("2006-01-02 15:04:05"))
	return bw.Flush()
}

// excluded is a collection whose documents are left out.
func excluded(name string, patterns []string) bool {
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		if ok, _ := path.Match(p, name); ok || p == name {
			return true
		}
	}
	return false
}

// viewOrder puts views after the views they are on.
func viewOrder(views []rawCollection) []string {
	on := map[string]string{}
	for _, v := range views {
		on[v.Name], _ = v.Options.Lookup("viewOn").StringValueOK()
	}
	var out []string
	done := map[string]bool{}
	var visit func(n string, depth int)
	visit = func(n string, depth int) {
		if done[n] || depth > len(views) {
			return
		}
		if _, baseIsView := on[on[n]]; baseIsView {
			visit(on[n], depth+1)
		}
		done[n] = true
		out = append(out, n)
	}
	for _, v := range views {
		visit(v.Name, 0)
	}
	return out
}

// dumpDocs writes a collection's documents as insertMany statements of
// about insertBytes each, in natural order.
func (c *mgConn) dumpDocs(ctx context.Context, w *bufio.Writer, name string, progress func(int64)) error {
	cur, err := c.db.Collection(name).Find(ctx, bson.D{}, options.Find().SetBatchSize(1000))
	if err != nil {
		return err
	}
	defer cur.Close(ctx)
	head := "db.getCollection(" + quote(name) + ").insertMany(["
	var n int64
	size := 0
	var buf []byte
	for cur.Next(ctx) {
		buf, err = shellDoc(buf[:0], cur.Current)
		if err != nil {
			return err
		}
		if size == 0 {
			w.WriteString(head)
		} else {
			w.WriteString(", ")
		}
		w.Write(buf)
		size += len(buf) + 2
		n++
		if size >= insertBytes {
			w.WriteString("]);\n")
			size = 0
			progress(n)
		}
	}
	if err := cur.Err(); err != nil {
		return err
	}
	if size > 0 {
		w.WriteString("]);\n")
	}
	progress(n)
	return nil
}

// dumpIndexes writes a collection's indexes, each spec whole but for its
// version and namespace, in one createIndexes command.
func (c *mgConn) dumpIndexes(ctx context.Context, w *bufio.Writer, name string) error {
	cur, err := c.db.Collection(name).Indexes().List(ctx)
	if err != nil {
		return err
	}
	var specs []bson.Raw
	if err := cur.All(ctx, &specs); err != nil {
		return err
	}
	var parts [][]byte
	for _, spec := range specs {
		n, _ := spec.Lookup("name").StringValueOK()
		if n == "_id_" {
			continue
		}
		if cl, ok := spec.Lookup("clustered").BooleanOK(); ok && cl {
			continue // made with the collection
		}
		elems, err := spec.Elements()
		if err != nil {
			return err
		}
		doc := bson.D{}
		for _, e := range elems {
			if k := e.Key(); k != "v" && k != "ns" {
				doc = append(doc, bson.E{Key: k, Value: e.Value()})
			}
		}
		raw, err := bson.Marshal(doc)
		if err != nil {
			return err
		}
		part, err := shellDoc(nil, raw)
		if err != nil {
			return err
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return nil
	}
	fmt.Fprintf(w, "db.runCommand({createIndexes: %s, indexes: [", quote(name))
	for i, p := range parts {
		if i > 0 {
			w.WriteString(", ")
		}
		w.Write(p)
	}
	w.WriteString("]});\n")
	return nil
}

// scriptStatements reads a script's statements, which may run over
// lines, giving each comment line's text to comment.
func scriptStatements(r io.Reader, comment func(string), each func(line int, st statement) error) error {
	br := bufio.NewReaderSize(r, 1<<16)
	var buf strings.Builder
	start, n := 0, 0
	for {
		text, err := br.ReadString('\n')
		if text != "" {
			n++
			t := strings.TrimSpace(text)
			switch {
			case buf.Len() == 0 && t == "":
			case buf.Len() == 0 && strings.HasPrefix(t, "//"):
				comment(strings.TrimSpace(strings.TrimPrefix(t, "//")))
			default:
				if buf.Len() == 0 {
					start = n
				}
				buf.WriteString(text)
				st, perr := parse(strings.TrimSpace(buf.String()))
				if perr == nil {
					buf.Reset()
					if err := each(start, st); err != nil {
						return err
					}
				} else if buf.Len() > 64<<20 {
					return fmt.Errorf("line %d: %w", start, perr)
				}
			}
		}
		if err == io.EOF {
			if buf.Len() > 0 {
				_, perr := parse(strings.TrimSpace(buf.String()))
				return fmt.Errorf("line %d: %w", start, perr)
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// refusedIn says why a statement cannot run in a restore: it would drop
// the database, or run a command other than making collections and
// indexes.
func refusedIn(st statement) string {
	if st.coll != "" {
		return ""
	}
	switch st.method {
	case "createCollection":
		return ""
	case "runCommand":
		if d, ok := first(st.args).(bson.D); ok && len(d) > 0 && (d[0].Key == "createIndexes" || d[0].Key == "create") {
			return ""
		}
		return "The script runs a database command other than making collections and indexes."
	}
	return fmt.Sprintf("The script runs db.%s(), which a restore does not.", st.method)
}

func (c *mgConn) ReadDump(ctx context.Context, r io.Reader) (driver.DumpSummary, error) {
	sum := driver.DumpSummary{Counts: map[string]int{}}
	at := map[string]int{}
	last := ""
	err := scriptStatements(r, func(t string) {
		last = t
		if v, ok := strings.CutPrefix(t, "Server version"); ok && sum.From == "" {
			sum.From = strings.TrimSpace(v)
		}
	}, func(_ int, st statement) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		last = ""
		sum.Statements++
		if why := refusedIn(st); why != "" && sum.Problem == "" {
			sum.Problem = why
		}
		switch {
		case st.coll == "" && st.method == "createCollection":
			name, _ := first(st.args).(string)
			if len(st.args) > 1 {
				if o, ok := st.args[1].(bson.D); ok && slices.ContainsFunc(o, func(e bson.E) bool { return e.Key == "viewOn" }) {
					sum.Counts["VIEW"]++
					return nil
				}
			}
			if _, ok := at[name]; !ok {
				at[name] = len(sum.Tables)
				sum.Tables = append(sum.Tables, driver.DumpTable{Name: name})
			}
			sum.Counts["TABLE"]++
		case st.method == "insertMany" || st.method == "insertOne":
			if i, ok := at[st.coll]; ok {
				if docs, ok := first(st.args).(bson.A); ok {
					sum.Tables[i].Rows += int64(len(docs))
				} else {
					sum.Tables[i].Rows++
				}
			}
		case st.coll == "" && st.method == "runCommand":
			if d, ok := first(st.args).(bson.D); ok {
				for _, e := range d {
					if ixs, ok := e.Value.(bson.A); ok && e.Key == "indexes" {
						sum.Counts["INDEX"] += len(ixs)
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return sum, err
	}
	sum.Complete = strings.HasPrefix(last, dumpDone)
	return sum, nil
}

func (c *mgConn) Load(ctx context.Context, r io.Reader, progress func(driver.LoadProgress)) error {
	c.mu.Lock()
	ro := c.readOnly
	c.mu.Unlock()
	if ro {
		return ErrWrites
	}
	var p driver.LoadProgress
	return scriptStatements(r, func(string) {}, func(line int, st statement) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if why := refusedIn(st); why != "" {
			return fmt.Errorf("line %d: %s Nothing after it ran.", line, why)
		}
		if _, err := c.run(ctx, st); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("line %d (%s) failed: %w", line, st.method, err)
		}
		p.Statements++
		p.Table = st.coll
		if st.coll == "" {
			p.Table, _ = first(st.args).(string)
		}
		progress(p)
		return nil
	})
}

func (c *mgConn) Database(context.Context) (string, error) { return c.dbName, nil }

func (c *mgConn) Size(ctx context.Context) (int64, error) {
	var s struct {
		Data  float64 `bson:"dataSize"`
		Index float64 `bson:"indexSize"`
	}
	if err := c.db.RunCommand(ctx, bson.D{{Key: "dbStats", Value: 1}}).Decode(&s); err != nil {
		return -1, err
	}
	return int64(s.Data + s.Index), nil
}

func (c *mgConn) Databases(ctx context.Context) ([]string, error) {
	return c.client.ListDatabaseNames(ctx, bson.D{})
}

// CreateDatabase: MongoDB makes a database with its first collection, so
// this only checks the name is new.
func (c *mgConn) CreateDatabase(ctx context.Context, name string) error {
	names, err := c.Databases(ctx)
	if err != nil {
		return err
	}
	if slices.Contains(names, name) {
		return fmt.Errorf("a database named %s is already there", name)
	}
	return nil
}

func (c *mgConn) DropDatabase(ctx context.Context, name string) error {
	return c.client.Database(name).Drop(ctx)
}
