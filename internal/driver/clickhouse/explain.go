package clickhouse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// ClickHouse neither costs nor times a plan's steps. What it shows is how
// far each table's partition key, primary key and skipping indexes narrow
// what is read: parts, and granules of rows within them. A statement that
// reads runs to measure the whole: its time and the rows it read.

// wholeMin is how many granules, about 8,192 rows each, a table read
// whole must have before the plan check points it out.
const wholeMin = 100

// planChecks says what the plan check looks for.
const planChecks = "No large table read whole while the statement filters it."

// Explain plans a statement with EXPLAIN, and runs one that reads to
// measure it.
func (c *chConn) Explain(ctx context.Context, sql string, args []any, analyze bool, timeout time.Duration) (driver.Plan, error) {
	p := driver.Plan{NoShares: true, Checks: planChecks, Findings: []driver.PlanFinding{}}
	q, err := bind(sql, args)
	if err != nil {
		return p, err
	}
	q = strings.TrimRight(strings.TrimSpace(q), ";")
	if v := verb(q); v != "SELECT" && v != "WITH" {
		// ClickHouse plans only SELECT.
		p.Root = driver.PlanNode{Op: v, Label: v, EstRows: -1, Rows: -1, Loops: -1, Removed: -1, TotalMs: -1, SelfMs: -1,
			Notes: []string{}, Children: []driver.PlanNode{}}
		p.NotRun = "ClickHouse plans only SELECT statements, so there are no steps to show for " + v + "."
		return p, nil
	}
	rows, err := c.all(ctx, "EXPLAIN json = 1, indexes = 1, actions = 1, description = 1 "+q)
	if err != nil {
		return p, err
	}
	var text strings.Builder
	for _, r := range rows {
		if len(r) > 0 && r[0] != nil {
			text.WriteString(*r[0])
		}
	}
	var doc []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(text.String()), &doc); err != nil || len(doc) == 0 {
		return p, fmt.Errorf("could not read ClickHouse's plan: %v", err)
	}
	var reads []*readStep
	if top := flatten(doc[0].Plan, &reads); len(top) == 1 {
		p.Root = top[0]
	} else {
		p.Root = step(doc[0].Plan, &reads)
	}
	// Reads were found children first; point each at its step in the tree.
	i := 0
	var walk func(n *driver.PlanNode)
	walk = func(n *driver.PlanNode) {
		for j := range n.Children {
			walk(&n.Children[j])
		}
		if n.Relation != "" && i < len(reads) {
			reads[i].node = n
			i++
		}
	}
	walk(&p.Root)

	// The plan as ClickHouse users know it: the steps with their indexes.
	if lines, err := c.all(ctx, "EXPLAIN indexes = 1 "+q); err == nil {
		var raw strings.Builder
		for _, l := range lines {
			if len(l) > 0 && l[0] != nil {
				raw.WriteString(*l[0] + "\n")
			}
		}
		p.Raw = raw.String()
	}
	// How many rows each table read would take, after the indexes.
	if est, err := c.all(ctx, "EXPLAIN ESTIMATE "+q); err == nil {
		for _, r := range est {
			if len(r) < 4 || r[0] == nil || r[1] == nil || r[3] == nil {
				continue
			}
			n, _ := strconv.ParseFloat(*r[3], 64)
			for _, rs := range reads {
				if rs.node != nil && rs.node.Schema == *r[0] && rs.node.Relation == *r[1] {
					rs.node.EstRows = n
					rs.node.Detail += ", about " + count(n) + " rows"
				}
			}
		}
	}
	for _, rs := range reads {
		if rs.node == nil {
			continue
		}
		if f, ok := c.wholeRead(ctx, rs); ok {
			p.Findings = append(p.Findings, f)
		}
	}

	if analyze {
		if err := c.measure(ctx, q, timeout, &p); err != nil {
			return p, err
		}
	}
	return p, nil
}

// readStep is a table read in the plan, with the filter applied to it.
type readStep struct {
	node *driver.PlanNode
	// initial and selected are the table's granules before and after its
	// indexes.
	initial, selected float64
	filter            string
}

// tableRef strips the analyzer's "__table1." from a column.
var tableRef = regexp.MustCompile(`__table\d+\.`)

// typeSuffix strips a constant's type: 5_UInt8 is 5.
var typeSuffix = regexp.MustCompile(`(\d|')_[A-Z][A-Za-z0-9]*`)

func tidy(s string) string {
	return strings.ReplaceAll(typeSuffix.ReplaceAllString(tableRef.ReplaceAllString(s, ""), "$1"), `\'`, `'`)
}

// step reads one step of EXPLAIN json and the steps below it. Expression
// steps only name and compute columns, and are left out.
func step(m map[string]any, reads *[]*readStep) driver.PlanNode {
	var children []driver.PlanNode
	if plans, ok := m["Plans"].([]any); ok {
		for _, sub := range plans {
			if sm, ok := sub.(map[string]any); ok {
				children = append(children, flatten(sm, reads)...)
			}
		}
	}
	if children == nil {
		children = []driver.PlanNode{}
	}
	op, _ := m["Node Type"].(string)
	desc, _ := m["Description"].(string)
	n := driver.PlanNode{Op: op, Label: op, Detail: desc, EstRows: -1, Rows: -1, Loops: -1, Removed: -1,
		TotalMs: -1, SelfMs: -1, Notes: []string{}, Children: children}
	switch {
	case strings.HasPrefix(op, "ReadFrom"):
		n.Detail = ""
		if schema, table, ok := strings.Cut(desc, "."); ok && op == "ReadFromMergeTree" {
			n.Schema, n.Relation = schema, table
			n.Label = "Read " + table
		} else {
			n.Label = "Read " + strings.TrimPrefix(op, "ReadFrom")
			if desc != "" {
				n.Label = "Read " + desc
			}
		}
		rs := &readStep{}
		if pw, ok := m["Prewhere info"].(map[string]any); ok {
			if f, ok := pw["Prewhere filter"].(map[string]any); ok {
				rs.filter, _ = f["Prewhere filter column"].(string)
			}
		}
		indexes(m, &n, rs)
		if rs.filter != "" {
			n.Cond = tidy(rs.filter)
		}
		if n.Relation != "" {
			*reads = append(*reads, rs)
		}
	case op == "Filter":
		n.Label = "Filter"
		if f, ok := m["Filter Column"].(string); ok {
			n.Cond = tidy(f)
			n.Detail = "keeps rows where " + n.Cond
		}
	case op == "Aggregating" || op == "MergingAggregated":
		n.Label = "Aggregate"
		if keys := strs(m["Keys"]); len(keys) > 0 {
			n.Detail = "by " + tidy(strings.Join(keys, ", "))
		} else {
			n.Detail = "the whole result"
		}
	case op == "Sorting" || op == "MergingSorted" || op == "PartialSorting":
		n.Label = "Sort"
	case op == "Limit":
		n.Label = "Limit"
	case op == "Join" || op == "JoinLogical" || op == "FilledJoin":
		n.Label = "Join"
		if cl, ok := m["Clauses"].(string); ok {
			n.Cond = tidy(cl)
			n.Detail = "on " + n.Cond
		}
		if kind, ok := m["Type"].(string); ok && kind != "" {
			n.Label = upper(strings.ToLower(kind)) + " join"
		}
	case op == "Distinct":
		n.Label = "Distinct"
	case op == "Union":
		n.Label = "Union"
	case op == "CreatingSets" || op == "CreatingSet":
		n.Label = "Build sets"
	}
	return n
}

// flatten is a step, or an Expression step's own steps in its place.
func flatten(m map[string]any, reads *[]*readStep) []driver.PlanNode {
	n := step(m, reads)
	if n.Op == "Expression" && len(n.Children) > 0 {
		return n.Children
	}
	return []driver.PlanNode{n}
}

// indexes notes how each index narrowed a table read.
func indexes(m map[string]any, n *driver.PlanNode, rs *readStep) {
	list, _ := m["Indexes"].([]any)
	if len(list) == 0 {
		if g, ok := m["Granules"].(float64); ok {
			n.Detail = fmt.Sprintf("%s granules", count(g))
		}
		return
	}
	var parts, initialParts float64
	for i, x := range list {
		idx, ok := x.(map[string]any)
		if !ok {
			continue
		}
		kind, _ := idx["Type"].(string)
		ig, _ := idx["Initial Granules"].(float64)
		sg, _ := idx["Selected Granules"].(float64)
		ip, _ := idx["Initial Parts"].(float64)
		sp, _ := idx["Selected Parts"].(float64)
		if i == 0 {
			rs.initial, initialParts = ig, ip
		}
		rs.selected, parts = sg, sp
		name := map[string]string{"MinMax": "partition min-max", "Partition": "partition key", "PrimaryKey": "primary key"}[kind]
		if kind == "Skip" {
			iname, _ := idx["Name"].(string)
			name = "skipping index " + iname
		}
		if name == "" {
			name = strings.ToLower(kind)
		}
		if keys := strs(idx["Keys"]); len(keys) > 0 {
			name += " (" + strings.Join(keys, ", ") + ")"
		}
		if sg < ig || sp < ip {
			n.Notes = append(n.Notes, fmt.Sprintf("%s: %s of %s granules", name, count(sg), count(ig)))
			if n.Index == "" && kind != "MinMax" {
				n.Index = name
			}
		}
	}
	n.Detail = fmt.Sprintf("%s of %s granules in %s of %s parts", count(rs.selected), count(rs.initial), count(parts), count(initialParts))
	if rs.selected == rs.initial {
		n.Detail = fmt.Sprintf("all %s granules, in %s parts", count(rs.initial), count(parts))
	}
}

func strs(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, x := range list {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// wholeRead is a finding for a large table read whole while the statement
// filters it, with a skipping index on a filtered column to review.
func (c *chConn) wholeRead(ctx context.Context, rs *readStep) (driver.PlanFinding, bool) {
	n := rs.node
	if rs.filter == "" || rs.initial < wholeMin || rs.selected < rs.initial {
		return driver.PlanFinding{}, false
	}
	rows, err := c.all(ctx, `SELECT primary_key, partition_key FROM system.tables WHERE database = ? AND name = ?`, n.Schema, n.Relation)
	if err != nil || len(rows) == 0 || len(rows[0]) < 2 {
		return driver.PlanFinding{}, false
	}
	key, part := deref(rows[0][0]), deref(rows[0][1])
	cols, err := c.all(ctx, `SELECT name, type FROM system.columns WHERE database = ? AND table = ?`, n.Schema, n.Relation)
	if err != nil {
		return driver.PlanFinding{}, false
	}
	types := map[string]string{}
	for _, r := range cols {
		if len(r) == 2 && r[0] != nil && r[1] != nil {
			types[*r[0]] = *r[1]
		}
	}
	inKey := map[string]bool{}
	for _, k := range strings.Split(key, ",") {
		inKey[strings.Trim(strings.TrimSpace(k), "`")] = true
	}
	var filtered []string
	seen := map[string]bool{}
	for _, w := range identifier.FindAllString(tableRef.ReplaceAllString(rs.filter, ""), -1) {
		if _, ok := types[w]; ok && !seen[w] {
			seen[w] = true
			filtered = append(filtered, w)
		}
	}
	if len(filtered) == 0 {
		return driver.PlanFinding{}, false
	}
	read := fmt.Sprintf("all %s granules", count(rs.initial))
	if n.EstRows > 0 {
		read += ", about " + count(n.EstRows) + " rows,"
	}
	on := strings.Join(filtered, ", ")
	var why string
	switch {
	case key == "":
		why = fmt.Sprintf("The table has no primary key to narrow the filter on %s", on)
	case part != "":
		why = fmt.Sprintf("Neither its partition key (%s) nor its primary key (%s) narrows the filter on %s", part, key, on)
	default:
		why = fmt.Sprintf("Its primary key (%s) does not narrow the filter on %s", key, on)
	}
	f := driver.PlanFinding{Severity: "warn", Title: "Reads all of " + n.Relation,
		Detail: why + ", so " + read + " are read. Filtering on the key's leading columns lets ClickHouse skip granules."}
	for _, col := range filtered {
		if inKey[col] {
			continue
		}
		kind := "minmax"
		if t := types[col]; strings.Contains(t, "String") || strings.Contains(t, "UUID") || strings.Contains(t, "Enum") {
			kind = "bloom_filter"
		}
		d := dialect{}
		name := n.Relation + "_" + col + "_idx"
		f.SQL = fmt.Sprintf("-- A skipping index lets ClickHouse pass over granules whose %s cannot match.\n"+
			"-- It helps only when like values sit together in the table's order; EXPLAIN again after adding it.\n"+
			"ALTER TABLE %s ADD INDEX %s %s TYPE %s GRANULARITY 4;\n"+
			"-- New parts get the index; this builds it for the parts already written.\n"+
			"ALTER TABLE %s MATERIALIZE INDEX %s;\n",
			col, d.table(n.Schema, n.Relation), d.QuoteIdent(name), d.QuoteIdent(col), kind, d.table(n.Schema, n.Relation), d.QuoteIdent(name))
		break
	}
	return f, true
}

var identifier = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func upper(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// measure runs a statement that reads, read-only and discarding its rows,
// and reads what it did from the server's summary of it.
func (c *chConn) measure(ctx context.Context, q string, timeout time.Duration, p *driver.Plan) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	settings := url.Values{"wait_end_of_query": {"1"},
		"max_execution_time": {strconv.Itoa(max(1, int(math.Ceil(timeout.Seconds()))))}}
	start := time.Now()
	st, err := c.query(ctx, q, settings, true)
	if err != nil {
		return err
	}
	var returned float64
	for st.Next() {
		returned++
	}
	err = st.Err()
	st.Close()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("the statement ran longer than %s", timeout)
		}
		return err
	}
	p.Analyzed = true
	p.ExecutionMs = float64(time.Since(start).Microseconds()) / 1000
	p.Root.Rows = returned
	var sum struct {
		ReadRows  string `json:"read_rows"`
		ElapsedNs string `json:"elapsed_ns"`
	}
	if rs, ok := st.(*rowStream); ok && rs.resp != nil &&
		json.Unmarshal([]byte(rs.resp.Header.Get("X-ClickHouse-Summary")), &sum) == nil {
		if n, err := strconv.ParseFloat(sum.ReadRows, 64); err == nil {
			p.RowsRead = n
		}
		if ns, err := strconv.ParseFloat(sum.ElapsedNs, 64); err == nil && ns > 0 {
			p.ExecutionMs = ns / 1e6
		}
	}
	return nil
}

func count(f float64) string {
	s := strconv.FormatFloat(math.Round(f), 'f', 0, 64)
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return b.String()
}

var _ driver.ExplainConn = (*chConn)(nil)
