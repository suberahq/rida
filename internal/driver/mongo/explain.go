package mongo

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/suberahq/rida/internal/driver"
)

// MongoDB neither costs a plan nor estimates its rows. It names the plan
// it chose, and when the statement runs, each stage's documents and
// time. MongoDB 8 runs many plans in its slot-based engine, whose stages
// are not the plan's; they name the plan step they serve, planNodeId,
// and are measured against it.

// scanMin is how many documents a collection read whole must have before
// the plan check points it out, as are sortMin documents sorted in memory
// and wasteMin documents read and dropped after an index.
const (
	scanMin  = 1000
	sortMin  = 1000
	wasteMin = 1000
)

const planChecks = "Large collections read whole while the statement filters them, large sorts done in memory, and index scans that leave most documents read for nothing."

// explainable are the methods MongoDB's explain command plans.
const explainable = "finds, aggregations, counts, distinct, updates and deletes"

// command is the database command a statement runs, for explain.
func command(st statement) (bson.D, error) {
	arg := func(i int) any {
		if i < len(st.args) && st.args[i] != nil {
			return st.args[i]
		}
		return bson.D{}
	}
	coll := st.coll
	switch st.method {
	case "find", "findOne":
		cmd := bson.D{{Key: "find", Value: coll}, {Key: "filter", Value: arg(0)}}
		if len(st.args) > 1 && st.args[1] != nil {
			cmd = append(cmd, bson.E{Key: "projection", Value: st.args[1]})
		}
		if st.method == "findOne" {
			cmd = append(cmd, bson.E{Key: "limit", Value: 1}, bson.E{Key: "singleBatch", Value: true})
		}
		for _, ch := range st.chain {
			switch ch.name {
			case "sort", "skip", "hint":
				cmd = append(cmd, bson.E{Key: ch.name, Value: first(ch.args)})
			case "limit":
				cmd = append(cmd, bson.E{Key: "limit", Value: first(ch.args)})
			case "projection", "project":
				cmd = append(cmd, bson.E{Key: "projection", Value: first(ch.args)})
			case "count", "itcount", "size":
				return bson.D{{Key: "count", Value: coll}, {Key: "query", Value: arg(0)}}, nil
			case "toArray", "pretty", "batchSize":
			default:
				return nil, fmt.Errorf("Rida does not run .%s() on find", ch.name)
			}
		}
		return cmd, nil
	case "aggregate":
		pipeline, ok := arg(0).(bson.A)
		if !ok {
			return nil, fmt.Errorf("aggregate takes a pipeline: a list of stages, such as [{$match: {…}}, {$group: {…}}]")
		}
		return bson.D{{Key: "aggregate", Value: coll}, {Key: "pipeline", Value: pipeline}, {Key: "cursor", Value: bson.D{}}}, nil
	case "countDocuments", "count":
		return bson.D{{Key: "count", Value: coll}, {Key: "query", Value: arg(0)}}, nil
	case "distinct":
		return bson.D{{Key: "distinct", Value: coll}, {Key: "key", Value: first(st.args)}, {Key: "query", Value: arg(1)}}, nil
	case "updateOne", "updateMany", "replaceOne":
		return bson.D{{Key: "update", Value: coll}, {Key: "updates", Value: bson.A{bson.D{
			{Key: "q", Value: arg(0)}, {Key: "u", Value: arg(1)}, {Key: "multi", Value: st.method == "updateMany"}}}}}, nil
	case "deleteOne", "deleteMany":
		limit := 0
		if st.method == "deleteOne" {
			limit = 1
		}
		return bson.D{{Key: "delete", Value: coll}, {Key: "deletes", Value: bson.A{bson.D{{Key: "q", Value: arg(0)}, {Key: "limit", Value: limit}}}}}, nil
	}
	return nil, nil
}

// Explain plans a statement with the explain command, and runs one that
// reads to measure each stage.
func (c *mgConn) Explain(ctx context.Context, text string, args []any, analyze bool, timeout time.Duration) (driver.Plan, error) {
	p := driver.Plan{NoShares: true, Unit: "documents", Checks: planChecks, Findings: []driver.PlanFinding{}}
	st, err := parse(strings.TrimSpace(text))
	if err != nil {
		return p, err
	}
	if st, err = c.bind(ctx, st, args); err != nil {
		return p, err
	}
	var cmd bson.D
	if st.coll != "" {
		if cmd, err = command(st); err != nil {
			return p, err
		}
	}
	if cmd == nil {
		name := st.method
		if st.coll == "" {
			name = "db." + name
		}
		p.Root = node(name, name)
		p.NotRun = "MongoDB plans only " + explainable + ", so there are no steps to show for " + name + "."
		return p, nil
	}
	verbosity := "queryPlanner"
	if analyze {
		if writes(st) {
			p.NotRun = "Rida plans a statement that writes without running it, so the steps show no documents or times."
		} else {
			verbosity, p.Analyzed = "executionStats", true
		}
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	var out bson.Raw
	if err := c.db.RunCommand(ctx, bson.D{{Key: "explain", Value: cmd}, {Key: "verbosity", Value: verbosity}}).Decode(&out); err != nil {
		return p, err
	}
	p.Raw = rawText(out)

	ex := explained{coll: st.coll, analyzed: p.Analyzed}
	if stages, ok := out.Lookup("stages").ArrayOK(); ok {
		p.Root = ex.pipeline(stages)
	} else {
		p.Root = ex.cursor(out)
	}
	if p.Analyzed {
		p.ExecutionMs = ex.ms
		p.RowsRead = ex.docs
		p.PlanningMs = ex.planningMs
	}
	// MongoDB times its stages in whole milliseconds, mostly 0, so the
	// steps are listed with what each returned rather than shared out.
	if p.Analyzed {
		walk(&p.Root, func(n *driver.PlanNode) {
			var notes []string
			if n.Rows >= 0 {
				notes = append(notes, count(n.Rows)+" returned")
			}
			if n.Removed > 0 {
				notes = append(notes, count(n.Removed)+" read and dropped")
			}
			if n.SelfMs >= 1 {
				notes = append(notes, fmtMs(n.SelfMs))
			}
			n.Notes = append(notes, n.Notes...)
		})
	}
	p.Findings = c.findings(ctx, st, &p)
	return p, nil
}

func walk(n *driver.PlanNode, f func(*driver.PlanNode)) {
	f(n)
	for i := range n.Children {
		walk(&n.Children[i], f)
	}
}

func node(op, label string) driver.PlanNode {
	return driver.PlanNode{Op: op, Label: label, EstRows: -1, Rows: -1, Loops: -1, Removed: -1, TotalMs: -1, SelfMs: -1,
		Notes: []string{}, Children: []driver.PlanNode{}}
}

// rawText is the explain output, without the server's details.
func rawText(out bson.Raw) string {
	var d bson.D
	if bson.Unmarshal(out, &d) != nil {
		return ""
	}
	keep := d[:0]
	for _, e := range d {
		switch e.Key {
		case "serverInfo", "serverParameters", "$clusterTime", "operationTime", "ok", "command":
			continue
		}
		keep = append(keep, e)
	}
	b, err := bson.MarshalExtJSONIndent(keep, false, false, "", "  ")
	if err != nil {
		return ""
	}
	return string(b)
}

// explained reads one explain output.
type explained struct {
	coll       string
	analyzed   bool
	ms, docs   float64
	planningMs float64
}

// stepStats are one plan step's measures.
type stepStats struct {
	rows, ms, docs, keys float64
	usedDisk             bool
}

// cursor reads a queryPlanner and executionStats pair: a find's, or a
// pipeline's first stage.
func (e *explained) cursor(d bson.Raw) driver.PlanNode {
	qp, _ := d.Lookup("queryPlanner").DocumentOK()
	wp, _ := qp.Lookup("winningPlan").DocumentOK()
	if inner, ok := wp.Lookup("queryPlan").DocumentOK(); ok {
		wp = inner
	}
	if ms, ok := number(qp, "optimizationTimeMillis"); ok {
		e.planningMs += ms
	}
	measured := map[int64]*stepStats{}
	var classic bson.Raw
	if es, ok := d.Lookup("executionStats").DocumentOK(); ok && e.analyzed {
		if ms, ok := number(es, "executionTimeMillis"); ok {
			e.ms += ms
		}
		if n, ok := number(es, "totalDocsExamined"); ok {
			e.docs += n
		}
		stages, _ := es.Lookup("executionStages").DocumentOK()
		if _, sbe := stages.Lookup("planNodeId").AsInt64OK(); sbe || len(stages) == 0 {
			measure(stages, measured, map[int64]bool{})
		} else {
			// The classic engine measures the plan's own stages.
			classic = stages
		}
	}
	if classic != nil {
		return e.step(classic, nil, true)
	}
	return e.step(wp, measured, false)
}

// measure gathers the slot-based engine's stages by the plan step they
// serve: the first, topmost, gives its output and time; reads add up.
func measure(s bson.Raw, out map[int64]*stepStats, seen map[int64]bool) {
	if s == nil {
		return
	}
	id, _ := s.Lookup("planNodeId").AsInt64OK()
	m := out[id]
	if m == nil {
		m = &stepStats{}
		out[id] = m
	}
	if !seen[id] {
		seen[id] = true
		m.rows, _ = number(s, "nReturned")
		m.ms, _ = number(s, "executionTimeMillisEstimate")
	}
	if n, ok := number(s, "numReads"); ok {
		if strings.HasPrefix(str(s, "stage"), "ix") {
			m.keys += n
		} else {
			m.docs += n
		}
	}
	m.usedDisk = m.usedDisk || boolean(s, "usedDisk")
	for _, c := range children(s) {
		measure(c, out, seen)
	}
}

func children(s bson.Raw) []bson.Raw {
	var out []bson.Raw
	for _, k := range []string{"inputStage", "outerStage", "innerStage", "thenStage", "elseStage"} {
		if c, ok := s.Lookup(k).DocumentOK(); ok {
			out = append(out, c)
		}
	}
	if arr, ok := s.Lookup("inputStages").ArrayOK(); ok {
		vals, _ := arr.Values()
		for _, v := range vals {
			if c, ok := v.DocumentOK(); ok {
				out = append(out, c)
			}
		}
	}
	return out
}

// step reads one stage of the plan and those below it. Classic stages
// carry their own measures; otherwise they come from measured.
func (e *explained) step(s bson.Raw, measured map[int64]*stepStats, classic bool) driver.PlanNode {
	op := str(s, "stage")
	n := node(op, op)
	var m stepStats
	have := false
	if classic {
		m.rows, have = number(s, "nReturned")
		m.ms, _ = number(s, "executionTimeMillisEstimate")
		m.docs, _ = number(s, "docsExamined")
		m.keys, _ = number(s, "keysExamined")
		m.usedDisk = boolean(s, "usedDisk")
	} else if id, ok := s.Lookup("planNodeId").AsInt64OK(); ok && measured[id] != nil {
		m, have = *measured[id], true
	}
	e.describe(&n, s)
	var below float64
	for _, c := range children(s) {
		child := e.step(c, measured, classic)
		if child.TotalMs > 0 {
			below += child.TotalMs
		}
		n.Children = append(n.Children, child)
	}
	if have && e.analyzed {
		n.Rows, n.TotalMs = m.rows, m.ms
		if counted, ok := number(s, "nCounted"); ok && op == "COUNT" {
			n.Rows = counted
		}
		n.SelfMs = max(0, m.ms-below)
		if (op == "COLLSCAN" || op == "FETCH") && m.docs > 0 {
			n.Removed = max(0, m.docs-m.rows)
		}
		if m.keys > 0 {
			n.Notes = append(n.Notes, fmt.Sprintf("%s index keys read", count(m.keys)))
		}
		if m.usedDisk {
			n.Notes = append(n.Notes, "spilled to disk")
		}
	}
	return n
}

// describe names a stage for people.
func (e *explained) describe(n *driver.PlanNode, s bson.Raw) {
	index := str(s, "indexName")
	switch n.Op {
	case "COLLSCAN":
		n.Label, n.Relation = "Collection scan on "+e.coll, e.coll
		n.Cond = jsonOf(s, "filter")
		n.Detail = "reads every document"
		if n.Cond != "" {
			n.Detail += ", keeps those matching the filter"
		}
	case "IXSCAN", "EXPRESS_IXSCAN":
		n.Label, n.Relation, n.Index = "Index scan on "+e.coll+" using "+index, e.coll, index
		n.Cond = bounds(s)
		if boolean(s, "isMultiKey") {
			n.Notes = append(n.Notes, "multikey: an array field, one key for each element")
		}
	case "COUNT_SCAN":
		n.Label, n.Relation, n.Index = "Count with index "+index+" on "+e.coll, e.coll, index
		n.Cond = jsonOf(s, "indexBounds")
	case "DISTINCT_SCAN":
		n.Label, n.Relation, n.Index = "Distinct values from index "+index+" on "+e.coll, e.coll, index
		n.Cond = bounds(s)
	case "IDHACK", "EXPRESS_IDHACK", "EXPRESS_CLUSTERED_IXSCAN":
		n.Label, n.Relation, n.Index = "Look up by _id in "+e.coll, e.coll, "_id_"
	case "FETCH":
		n.Label, n.Relation = "Fetch documents from "+e.coll, e.coll
		if n.Cond = jsonOf(s, "filter"); n.Cond != "" {
			n.Detail = "keeps those matching the rest of the filter"
		}
	case "SORT":
		n.Label = "Sort by " + jsonOf(s, "sortPattern")
		n.Detail = "in memory"
		if l, ok := number(s, "limitAmount"); ok {
			n.Detail += ", keeping the first " + count(l)
		}
	case "SORT_KEY_GENERATOR":
		n.Label = "Read sort keys"
	case "LIMIT":
		l, _ := number(s, "limitAmount")
		n.Label = "Limit to " + count(l)
	case "SKIP":
		l, _ := number(s, "skipAmount")
		n.Label = "Skip " + count(l)
	case "PROJECTION_SIMPLE", "PROJECTION_DEFAULT", "PROJECTION_COVERED":
		n.Label = "Keep fields " + jsonOf(s, "transformBy")
		if n.Op == "PROJECTION_COVERED" {
			n.Detail = "from the index alone, without reading documents"
		}
	case "GROUP":
		n.Label = "Group"
	case "EQ_LOOKUP":
		from := str(s, "foreignCollection")
		if _, c, ok := strings.Cut(from, "."); ok {
			from = c
		}
		n.Label, n.Relation = "Look up in "+from, from
		n.Cond = str(s, "localField") + " = " + from + "." + str(s, "foreignField")
		n.Detail = strings.ToLower(str(s, "strategy"))
		if ix := str(s, "indexName"); ix != "" {
			n.Index = ix
		}
	case "OR", "SORT_MERGE":
		n.Label = "Combine index scans"
	case "AND_HASH", "AND_SORTED":
		n.Label = "Intersect index scans"
	case "SHARDING_FILTER":
		n.Label = "Leave out documents another shard owns"
	case "UPDATE", "EXPRESS_UPDATE":
		n.Label, n.Relation = "Update documents in "+e.coll, e.coll
	case "DELETE", "EXPRESS_DELETE", "BATCHED_DELETE":
		n.Label, n.Relation = "Delete documents from "+e.coll, e.coll
	case "COUNT":
		n.Label = "Count"
	case "EOF":
		n.Label, n.Detail = "Nothing to read", "the collection does not exist, or the filter matches nothing by its form"
	default:
		n.Label = strings.ReplaceAll(n.Op, "_", " ")
	}
}

// pipeline reads an aggregation that MongoDB ran partly outside its query
// engine: the first stage reads the collection, each later one takes the
// one before it.
func (e *explained) pipeline(stages bson.RawArray) driver.PlanNode {
	vals, _ := stages.Values()
	var cur *driver.PlanNode
	for _, v := range vals {
		s, ok := v.DocumentOK()
		if !ok {
			continue
		}
		elems, _ := s.Elements()
		if len(elems) == 0 {
			continue
		}
		name := elems[0].Key()
		var n driver.PlanNode
		if name == "$cursor" {
			inner, _ := elems[0].Value().DocumentOK()
			n = e.cursor(inner)
		} else {
			n = node(name, name)
			n.Detail = jsonOf(s, name)
			if name == "$lookup" {
				if l, ok := s.Lookup(name).DocumentOK(); ok {
					n.Relation = str(l, "from")
					n.Label = "Look up in " + n.Relation
				}
			}
			if name == "$sort" {
				if spec, ok := s.Lookup(name).DocumentOK(); ok {
					n.Label, n.Detail = "Sort by "+jsonOf(spec, "sortKey"), "in memory"
				}
			}
			if boolean(s, "usedDisk") {
				n.Notes = append(n.Notes, "spilled to disk")
			}
		}
		if e.analyzed {
			if r, ok := number(s, "nReturned"); ok {
				n.Rows = r
			}
			if ms, ok := number(s, "executionTimeMillisEstimate"); ok {
				// A stage's time includes the stages before it.
				n.TotalMs = ms
				n.SelfMs = ms
				if cur != nil && cur.TotalMs > 0 {
					n.SelfMs = max(0, ms-cur.TotalMs)
				}
			}
		}
		if cur != nil {
			n.Children = append(n.Children, *cur)
		}
		cur = &n
	}
	if cur == nil {
		return node("aggregate", "aggregate")
	}
	return *cur
}

// findings are the plan check's: large collections read whole while
// filtered, large sorts in memory, and indexes that narrow little.
func (c *mgConn) findings(ctx context.Context, st statement, p *driver.Plan) []driver.PlanFinding {
	out := []driver.PlanFinding{}
	filter := filterOf(st)
	sortKeys := sortOf(st)
	var size float64 = -1
	collSize := func() float64 {
		if size < 0 {
			size = 0
			if n, err := c.db.Collection(st.coll).EstimatedDocumentCount(ctx); err == nil {
				size = float64(n)
			}
		}
		return size
	}
	seen := map[string]bool{}
	add := func(f driver.PlanFinding) {
		if !seen[f.Title+f.SQL] {
			seen[f.Title+f.SQL] = true
			out = append(out, f)
		}
	}
	walk(&p.Root, func(n *driver.PlanNode) {
		switch {
		case n.Op == "COLLSCAN" && n.Cond != "":
			docs := n.Rows + max(n.Removed, 0)
			if !p.Analyzed {
				docs = collSize()
			}
			// Measured, a filter that keeps most documents gains little
			// from an index.
			if docs < scanMin || (p.Analyzed && n.Removed < n.Rows) {
				return
			}
			f := driver.PlanFinding{Severity: "warn", Title: "Collection read whole: " + n.Relation,
				Detail: fmt.Sprintf("Every one of %s documents is read to find those matching the filter.", count(docs))}
			if keys := indexKeys(filter, sortKeys); len(keys) > 0 {
				f.Detail += " An index on the filtered fields reads only the matching ones."
				f.SQL = createIndex(n.Relation, keys)
			}
			add(f)
		case (n.Op == "SORT" || n.Op == "$sort") && p.Analyzed:
			in := float64(-1)
			if len(n.Children) > 0 {
				in = n.Children[0].Rows
			}
			disk := false
			for _, note := range n.Notes {
				disk = disk || note == "spilled to disk"
			}
			if in < sortMin && !disk {
				return
			}
			f := driver.PlanFinding{Severity: "warn", Title: "Sorted in memory",
				Detail: fmt.Sprintf("%s documents are sorted after they are read.", count(max(in, 0)))}
			if disk {
				f.Detail += " The sort outgrew its memory and spilled to disk."
			}
			if len(sortKeys) > 0 {
				f.Detail += " An index in the sort's order returns them already sorted."
				f.SQL = createIndex(st.coll, indexKeys(equalities(filter), sortKeys))
			}
			add(f)
		case n.Op == "FETCH" && p.Analyzed && n.Removed >= wasteMin && n.Removed > 9*max(n.Rows, 0):
			f := driver.PlanFinding{Severity: "info", Title: "Index narrows little",
				Detail: fmt.Sprintf("%s documents are read after the index and dropped by the rest of the filter, for %s kept.",
					count(n.Removed), count(max(n.Rows, 0)))}
			if keys := indexKeys(filter, sortKeys); len(keys) > 0 {
				f.Detail += " An index with more of the filter's fields reads fewer."
				f.SQL = createIndex(n.Relation, keys)
			}
			add(f)
		}
	})
	return out
}

// filterOf is a statement's filter, nil when it has none.
func filterOf(st statement) bson.D {
	var f any
	switch st.method {
	case "find", "findOne", "countDocuments", "count", "updateOne", "updateMany", "replaceOne", "deleteOne", "deleteMany":
		f = first(st.args)
	case "distinct":
		if len(st.args) > 1 {
			f = st.args[1]
		}
	case "aggregate":
		if p, ok := first(st.args).(bson.A); ok && len(p) > 0 {
			if s, ok := p[0].(bson.D); ok && len(s) == 1 && s[0].Key == "$match" {
				f = s[0].Value
			}
		}
	}
	d, _ := f.(bson.D)
	return d
}

// sortOf is a statement's sort, nil when it has none.
func sortOf(st statement) bson.D {
	for _, ch := range st.chain {
		if ch.name == "sort" {
			d, _ := first(ch.args).(bson.D)
			return d
		}
	}
	// A pipeline's sort reads an index only straight after its $match:
	// after $group or $project it sorts fields the pipeline made.
	if p, ok := first(st.args).(bson.A); ok && st.method == "aggregate" {
		for _, s := range p {
			s, ok := s.(bson.D)
			if !ok || len(s) != 1 {
				return nil
			}
			switch s[0].Key {
			case "$match":
				continue
			case "$sort":
				d, _ := s[0].Value.(bson.D)
				return d
			}
			return nil
		}
	}
	return nil
}

type field struct {
	name  string
	order any
	eq    bool
}

// fields are a filter's fields, through $and, and whether each is
// matched by equality.
func fields(f bson.D) []field {
	var out []field
	for _, e := range f {
		if e.Key == "$and" {
			if arr, ok := e.Value.(bson.A); ok {
				for _, a := range arr {
					if d, ok := a.(bson.D); ok {
						out = append(out, fields(d)...)
					}
				}
			}
			continue
		}
		if strings.HasPrefix(e.Key, "$") {
			continue
		}
		eq := true
		if d, ok := e.Value.(bson.D); ok && len(d) > 0 && strings.HasPrefix(d[0].Key, "$") {
			eq = len(d) == 1 && (d[0].Key == "$eq" || d[0].Key == "$in")
		}
		out = append(out, field{name: e.Key, order: 1, eq: eq})
	}
	return out
}

func equalities(f bson.D) bson.D {
	var out bson.D
	for _, e := range f {
		for _, fl := range fields(bson.D{e}) {
			if fl.eq {
				out = append(out, e)
			}
		}
	}
	return out
}

// indexKeys orders an index's keys as MongoDB uses them best: fields
// matched by equality, then the sort, then ranges.
func indexKeys(filter, sortKeys bson.D) bson.D {
	fs := fields(filter)
	var out bson.D
	have := map[string]bool{}
	put := func(name string, order any) {
		if !have[name] {
			have[name] = true
			out = append(out, bson.E{Key: name, Value: order})
		}
	}
	for _, f := range fs {
		if f.eq {
			put(f.name, 1)
		}
	}
	for _, s := range sortKeys {
		put(s.Key, s.Value)
	}
	for _, f := range fs {
		put(f.name, 1)
	}
	if len(out) > 32 {
		out = out[:32]
	}
	return out
}

func createIndex(coll string, keys bson.D) string {
	if len(keys) == 0 {
		return ""
	}
	parts := make([]string, len(keys))
	for i, k := range keys {
		n, _ := toInt64(k.Value)
		if n == 0 {
			n = 1
		}
		parts[i] = strconv.Quote(k.Key) + ": " + strconv.FormatInt(n, 10)
	}
	return fmt.Sprintf("db.getCollection(%s).createIndex({%s})", strconv.Quote(coll), strings.Join(parts, ", "))
}

func str(d bson.Raw, k string) string {
	s, _ := d.Lookup(k).StringValueOK()
	return s
}

func boolean(d bson.Raw, k string) bool {
	b, _ := d.Lookup(k).BooleanOK()
	return b
}

func number(d bson.Raw, k string) (float64, bool) {
	v := d.Lookup(k)
	if i, ok := v.Int32OK(); ok {
		return float64(i), true
	}
	if i, ok := v.Int64OK(); ok {
		return float64(i), true
	}
	if f, ok := v.DoubleOK(); ok {
		return f, true
	}
	return 0, false
}

// jsonOf is a value of the plan as JSON, empty when absent or empty.
func jsonOf(d bson.Raw, k string) string {
	v := d.Lookup(k)
	var val any
	if err := v.Unmarshal(&val); err != nil || val == nil {
		return ""
	}
	if doc, ok := v.DocumentOK(); ok {
		var dd bson.D
		if bson.Unmarshal(doc, &dd) != nil || len(dd) == 0 {
			return ""
		}
		b, err := bson.MarshalExtJSON(dd, false, false)
		if err != nil {
			return ""
		}
		return string(b)
	}
	return fmt.Sprint(val)
}

// bounds are an index scan's bounds, field by field.
func bounds(s bson.Raw) string {
	d, ok := s.Lookup("indexBounds").DocumentOK()
	if !ok {
		return ""
	}
	elems, _ := d.Elements()
	parts := make([]string, 0, len(elems))
	for _, e := range elems {
		arr, ok := e.Value().ArrayOK()
		if !ok {
			continue
		}
		vals, _ := arr.Values()
		var bs []string
		for _, v := range vals {
			if s, ok := v.StringValueOK(); ok {
				bs = append(bs, s)
			}
		}
		parts = append(parts, e.Key()+" "+strings.Join(bs, " or "))
	}
	return strings.Join(parts, ", ")
}

func fmtMs(ms float64) string {
	if ms >= 1000 {
		return strconv.FormatFloat(ms/1000, 'f', 1, 64) + " s"
	}
	return strconv.FormatFloat(ms, 'f', 0, 64) + " ms"
}

func count(n float64) string {
	s := strconv.FormatFloat(n, 'f', 0, 64)
	for i := len(s) - 3; i > 0 && s[i-1] != '-'; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

var _ driver.ExplainConn = (*mgConn)(nil)
