package mssql

import (
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	mssql "github.com/microsoft/go-mssqldb"

	"github.com/suberahq/rida/internal/driver"
)

// bigScan is the number of rows from which reading most of a table to
// keep a few is worth a finding.
const bigScan = 10000

var leadingShowplan = regexp.MustCompile(`(?i)^\s*SET\s+(SHOWPLAN|STATISTICS)\b`)

// Explain shows SQL Server's plan for sql, as the XML showplan it writes.
// Planned only, the statement runs after its parameters are declared, so
// they are planned as variables of their types, not for their values.
// Analyzed, a statement that reads runs in a transaction that is rolled
// back, and each step's rows and time are measured.
func (c *msConn) Explain(ctx context.Context, query string, args []any, analyze bool, timeout time.Duration) (driver.Plan, error) {
	if leadingShowplan.MatchString(stripComments(query)) {
		return driver.Plan{}, errors.New("this already asks for a plan; run it to see the plan")
	}
	if c.InTransaction() {
		return driver.Plan{}, driver.ErrInTransaction
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	notRun := ""
	if analyze && onlyReads(query) != nil {
		analyze = false
		notRun = "It changes data, or does more than read, so it was planned without running; rows are estimates."
	}
	var docs []string
	var err error
	if analyze {
		docs, err = c.measuredPlan(ctx, query, args)
	} else {
		docs, err = c.estimatedPlan(ctx, query, args)
	}
	if err != nil {
		return driver.Plan{}, err
	}
	p, err := showplan(docs, analyze)
	if err != nil {
		return driver.Plan{}, err
	}
	p.NotRun = notRun
	return p, nil
}

// estimatedPlan plans a statement without running it. The library sends
// a statement with parameters as a call, which SHOWPLAN does not plan, so
// the parameters are declared in the batch instead.
func (c *msConn) estimatedPlan(ctx context.Context, query string, args []any) ([]string, error) {
	if err := c.exec(ctx, "SET SHOWPLAN_XML ON"); err != nil {
		return nil, err
	}
	defer func() { _ = c.exec(context.WithoutCancel(ctx), "SET SHOWPLAN_XML OFF") }()
	batch := query
	if len(args) > 0 {
		batch = declare(args) + "\n" + query
	}
	return c.plans(ctx, batch, nil)
}

// measuredPlan runs a statement that reads, in a transaction rolled back
// after it, with each step measured.
func (c *msConn) measuredPlan(ctx context.Context, query string, args []any) ([]string, error) {
	if err := c.exec(ctx, "BEGIN TRANSACTION"); err != nil {
		return nil, err
	}
	defer func() { _ = c.exec(context.WithoutCancel(ctx), "IF @@TRANCOUNT > 0 ROLLBACK TRANSACTION") }()
	if err := c.exec(ctx, "SET STATISTICS XML ON"); err != nil {
		return nil, err
	}
	defer func() { _ = c.exec(context.WithoutCancel(ctx), "SET STATISTICS XML OFF") }()
	return c.plans(ctx, query, args)
}

// plans runs a batch and keeps the showplans among its result sets,
// reading past the statement's own rows.
func (c *msConn) plans(ctx context.Context, batch string, args []any) ([]string, error) {
	rows, err := c.conn.QueryContext(ctx, batch, args...)
	if err != nil {
		return nil, c.fail(ctx, err)
	}
	defer rows.Close()
	var docs []string
	for {
		cols, err := rows.Columns()
		if err != nil {
			return nil, c.fail(ctx, err)
		}
		isPlan := len(cols) == 1 && strings.Contains(cols[0], "Showplan")
		for rows.Next() {
			if !isPlan {
				continue
			}
			var doc sql.NullString
			if err := rows.Scan(&doc); err != nil {
				return nil, c.fail(ctx, err)
			}
			docs = append(docs, doc.String)
		}
		if !rows.NextResultSet() {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, c.fail(ctx, err)
	}
	if len(docs) == 0 {
		return nil, errors.New("SQL Server gave no plan for this")
	}
	return docs, nil
}

// declare declares a statement's parameters, @p1 on, by the types the
// library would send them as.
func declare(args []any) string {
	parts := make([]string, len(args))
	for i, a := range args {
		parts[i] = fmt.Sprintf("@p%d %s", i+1, argType(a))
	}
	return "DECLARE " + strings.Join(parts, ", ") + ";"
}

func argType(a any) string {
	switch v := a.(type) {
	case int, int8, int16, int32, int64, uint8, uint16, uint32:
		return "bigint"
	case float32, float64:
		return "float"
	case bool:
		return "bit"
	case []byte:
		return "varbinary(max)"
	case time.Time:
		return "datetimeoffset(7)"
	case mssql.VarChar:
		return "varchar(8000)"
	case mssql.VarCharMax:
		return "varchar(max)"
	case mssql.NVarCharMax:
		return "nvarchar(max)"
	case mssql.UniqueIdentifier:
		return "uniqueidentifier"
	case string:
		if len(v) > 4000 {
			return "nvarchar(max)"
		}
	}
	return "nvarchar(4000)"
}

// xnode is any element of a showplan.
type xnode struct {
	XMLName xml.Name
	Attrs   []xml.Attr `xml:",any,attr"`
	Nodes   []xnode    `xml:",any"`
}

func (x *xnode) attr(name string) string {
	for _, a := range x.Attrs {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

func (x *xnode) num(name string) float64 {
	f, _ := strconv.ParseFloat(x.attr(name), 64)
	return f
}

// find calls f on each element below x, depth first, without going into
// the elements f returns false for.
func (x *xnode) find(f func(*xnode) bool) {
	for i := range x.Nodes {
		if f(&x.Nodes[i]) {
			x.Nodes[i].find(f)
		}
	}
}

// own lists the elements named name below a step, not those of the steps
// below it.
func (x *xnode) own(name string) []*xnode {
	var out []*xnode
	x.find(func(n *xnode) bool {
		if n.XMLName.Local == "RelOp" {
			return false
		}
		if n.XMLName.Local == name {
			out = append(out, n)
		}
		return true
	})
	return out
}

// showplan reads SQL Server's XML plans into one plan: a statement's steps,
// or, for several statements, each under the batch.
func showplan(docs []string, analyzed bool) (driver.Plan, error) {
	p := driver.Plan{Analyzed: analyzed, Findings: []driver.PlanFinding{}, Raw: strings.Join(docs, "\n")}
	var stmts []driver.PlanNode
	var finds []driver.PlanFinding
	for _, doc := range docs {
		var root xnode
		if err := xml.Unmarshal([]byte(doc), &root); err != nil {
			return p, fmt.Errorf("SQL Server's plan could not be read: %w", err)
		}
		root.find(func(st *xnode) bool {
			if st.XMLName.Local != "StmtSimple" {
				return true
			}
			var plan *xnode
			for i := range st.Nodes {
				if st.Nodes[i].XMLName.Local == "QueryPlan" {
					plan = &st.Nodes[i]
				}
			}
			if plan == nil {
				return false
			}
			for i := range plan.Nodes {
				if plan.Nodes[i].XMLName.Local == "RelOp" {
					stmts = append(stmts, step(&plan.Nodes[i], analyzed))
				}
			}
			p.TotalCost += st.num("StatementSubTreeCost")
			p.PlanningMs += plan.num("CompileTime")
			for _, ts := range plan.own("QueryTimeStats") {
				p.ExecutionMs += ts.num("ElapsedTime")
			}
			finds = append(finds, planWarnings(plan)...)
			return false
		})
	}
	switch len(stmts) {
	case 0:
		return p, errors.New("SQL Server's plan has no steps")
	case 1:
		p.Root = stmts[0]
	default:
		p.Root = driver.PlanNode{Op: "Batch", Label: fmt.Sprintf("%d statements", len(stmts)), Notes: []string{}, Children: stmts}
		for _, s := range stmts {
			p.Root.TotalCost += s.TotalCost
			p.Root.TotalMs += s.TotalMs
		}
	}
	finish(&p)
	p.Findings = append(finds, p.Findings...)
	return p, nil
}

var (
	// qualified is a column written with its database, schema and table,
	// and the alias it is read as: [db].[sales].[orders].[note] as [o].[note].
	qualified = regexp.MustCompile(`(?:\[[^\]]*\]\.)+(\[[^\]]+\])(?: as (?:\[[^\]]*\]\.)*\[[^\]]+\])?`)
	bracketed = regexp.MustCompile(`\[([A-Za-z_@#][\w@#$]*)\]`)
	// condCol finds a column a condition compares, and how.
	condCol = regexp.MustCompile(`(?i)(?:^|[\s(])([A-Za-z_][\w$]*)\s*(=|>=|<=|>|<|\bLIKE\b)`)
)

// indexColumns are the columns a condition compares, equalities first and
// one range after, as an index on them would be laid out.
func indexColumns(cond string) []string {
	var eq, rng []string
	seen := map[string]bool{}
	for _, m := range condCol.FindAllStringSubmatch(cond, -1) {
		col := m[1]
		if seen[col] || strings.HasPrefix(col, "Expr") {
			continue
		}
		seen[col] = true
		if m[2] == "=" {
			eq = append(eq, col)
		} else {
			rng = append(rng, col)
		}
	}
	if len(rng) > 0 {
		eq = append(eq, rng[0])
	}
	return eq
}

// tidy writes a condition as people write it: note IS NULL, not
// [db].[sales].[orders].[note] as [o].[note] IS NULL.
func tidy(s string) string {
	return bracketed.ReplaceAllString(qualified.ReplaceAllString(s, "$1"), "$1")
}

func unbracket(s string) string { return strings.TrimSuffix(strings.TrimPrefix(s, "["), "]") }

// step reads a RelOp and the steps below it.
func step(x *xnode, analyzed bool) driver.PlanNode {
	n := driver.PlanNode{Notes: []string{}, Children: []driver.PlanNode{}}
	physical, logical := x.attr("PhysicalOp"), x.attr("LogicalOp")
	n.Op, n.Label = physical, physical
	switch logical {
	case "Insert", "Update", "Delete", "Merge":
		// What a write changes is the rows fed to it.
		n.Op = logical
	}
	if logical != "" && logical != physical && !strings.HasSuffix(physical, " "+logical) {
		n.Label += " (" + logical + ")"
	}
	if objs := x.own("Object"); len(objs) > 0 && objs[0].attr("Table") != "" {
		o := objs[0]
		n.Schema, n.Relation, n.Index = unbracket(o.attr("Schema")), unbracket(o.attr("Table")), unbracket(o.attr("Index"))
		n.Label += " on " + n.Relation
		if n.Schema != "" && n.Schema != "dbo" {
			n.Label = strings.TrimSuffix(n.Label, n.Relation) + n.Schema + "." + n.Relation
		}
		if !strings.Contains(physical, "Index") && !strings.Contains(physical, "Lookup") {
			n.Index = ""
		}
	}
	n.Cond = cond(x)
	n.EstRows = x.num("EstimateRows")
	n.TotalCost = x.num("EstimatedTotalSubtreeCost")
	if analyzed {
		var read float64
		counted := false
		for _, rt := range x.own("RunTimeCountersPerThread") {
			counted = true
			n.Rows += rt.num("ActualRows")
			n.Loops += rt.num("ActualExecutions")
			read += rt.num("ActualRowsRead")
			n.TotalMs = max(n.TotalMs, rt.num("ActualElapsedms"))
		}
		if counted && n.Loops == 0 {
			n.Notes = append(n.Notes, "never ran")
		}
		if read > n.Rows {
			n.Removed = read - n.Rows
		}
		if n.Loops > 0 {
			n.Rows /= n.Loops
		}
	}
	for _, w := range x.own("Warnings") {
		for _, k := range w.Nodes {
			switch k.XMLName.Local {
			case "SpillToTempDb":
				n.Notes = append(n.Notes, "spilled to tempdb")
			case "NoJoinPredicate":
				n.Notes = append(n.Notes, "no join condition")
			case "ColumnsWithNoStatistics":
				n.Notes = append(n.Notes, "columns without statistics")
			}
		}
	}
	x.find(func(c *xnode) bool {
		if c.XMLName.Local == "RelOp" {
			n.Children = append(n.Children, step(c, analyzed))
			return false
		}
		return true
	})
	n.Detail = detail(n, analyzed)
	return n
}

// cond is what a step seeks or keeps: its seek keys, then its predicate.
func cond(x *xnode) string {
	var parts []string
	for _, sp := range x.own("SeekPredicateNew") {
		sp.find(func(k *xnode) bool {
			if k.XMLName.Local != "Prefix" && k.XMLName.Local != "StartRange" && k.XMLName.Local != "EndRange" {
				return true
			}
			var cols, vals []string
			k.find(func(e *xnode) bool {
				switch e.XMLName.Local {
				case "ColumnReference":
					if len(vals) == 0 && e.attr("Column") != "" {
						cols = append(cols, e.attr("Column"))
					}
					return false
				case "ScalarOperator":
					vals = append(vals, tidy(e.attr("ScalarString")))
					return false
				}
				return true
			})
			op := map[string]string{"EQ": "=", "GT": ">", "GE": ">=", "LT": "<", "LE": "<="}[k.attr("ScanType")]
			if op == "" {
				op = "="
			}
			for i, col := range cols {
				if i < len(vals) {
					parts = append(parts, col+" "+op+" "+vals[i])
				}
			}
			return false
		})
	}
	for _, pr := range x.own("Predicate") {
		for _, so := range pr.Nodes {
			if so.XMLName.Local == "ScalarOperator" && so.attr("ScalarString") != "" {
				parts = append(parts, tidy(so.attr("ScalarString")))
			}
		}
	}
	return strings.Join(parts, " AND ")
}

// detail says what a step does in a few words.
func detail(n driver.PlanNode, analyzed bool) string {
	var parts []string
	if analyzed && n.Loops > 0 {
		parts = append(parts, rowsWord(n.Rows*n.Loops))
		if n.Loops > 1 {
			parts = append(parts, fmt.Sprintf("%s loops", count(n.Loops)))
		}
	} else if n.EstRows > 0 {
		parts = append(parts, "about "+rowsWord(n.EstRows))
	}
	if n.Index != "" {
		parts = append(parts, "index "+n.Index)
	}
	return strings.Join(parts, " · ")
}

// planWarnings are the indexes SQL Server says it misses, and the
// conversions it says may keep an index from being used.
func planWarnings(plan *xnode) []driver.PlanFinding {
	var out []driver.PlanFinding
	for _, mi := range plan.own("MissingIndexGroup") {
		impact := mi.num("Impact")
		for _, idx := range mi.own("MissingIndex") {
			schema, table := unbracket(idx.attr("Schema")), unbracket(idx.attr("Table"))
			var keys, include []string
			for _, g := range idx.own("ColumnGroup") {
				for _, col := range g.own("Column") {
					name := unbracket(col.attr("Name"))
					if g.attr("Usage") == "INCLUDE" {
						include = append(include, name)
					} else {
						keys = append(keys, name)
					}
				}
			}
			if len(keys) == 0 {
				continue
			}
			f := driver.PlanFinding{
				Severity: "warn",
				Title:    "Missing index on " + schema + "." + table,
				Detail: fmt.Sprintf("SQL Server expects an index on %s to make this about %.0f%% cheaper.",
					strings.Join(keys, ", "), impact),
				SQL: indexSQL(schema, table, keys, include),
			}
			if len(include) > 0 {
				f.Detail = fmt.Sprintf("SQL Server expects an index on %s, including %s, to make this about %.0f%% cheaper.",
					strings.Join(keys, ", "), strings.Join(include, ", "), impact)
			}
			out = append(out, f)
		}
	}
	for _, w := range plan.own("Warnings") {
		for _, k := range w.Nodes {
			if k.XMLName.Local == "PlanAffectingConvert" && k.attr("ConvertIssue") == "Seek Plan" {
				out = append(out, driver.PlanFinding{
					Severity: "info",
					Title:    "A conversion may keep an index from being used",
					Detail:   "SQL Server converts " + tidy(k.attr("Expression")) + " to compare it, so it may scan instead of seeking. Compare values of the column's own type.",
				})
			}
		}
	}
	return out
}

func indexSQL(schema, table string, keys, include []string) string {
	d := dialect{}
	quote := func(cols []string) string {
		q := make([]string, len(cols))
		for i, c := range cols {
			q[i] = d.QuoteIdent(c)
		}
		return strings.Join(q, ", ")
	}
	name := table + "_" + strings.Join(keys, "_")
	if len(name) > 128 {
		name = name[:128]
	}
	s := fmt.Sprintf("CREATE INDEX %s ON %s (%s)", d.QuoteIdent(name), d.table(schema, table), quote(keys))
	if len(include) > 0 {
		s += " INCLUDE (" + quote(include) + ")"
	}
	return s + ";"
}

// finish works out each step's own time or cost, its share, the slowest
// step, the rows read and the findings.
func finish(p *driver.Plan) {
	var sum float64
	walk(&p.Root, func(n *driver.PlanNode) {
		var children, childCost float64
		for _, ch := range n.Children {
			children += ch.TotalMs
			childCost += ch.TotalCost
		}
		n.SelfMs = max(n.TotalMs-children, 0)
		own := max(n.TotalCost-childCost, 0)
		if p.Analyzed && p.Root.TotalMs > 0 {
			own = n.SelfMs
		}
		n.Share = own // divided below
		sum += own
		if p.Analyzed && reads(n.Op) {
			p.RowsRead += n.Rows*n.Loops + n.Removed
		}
	})
	if p.TotalCost == 0 {
		p.TotalCost = p.Root.TotalCost
	}
	if p.Analyzed && p.ExecutionMs == 0 {
		p.ExecutionMs = p.Root.TotalMs
	}
	best := -1.0
	walk(&p.Root, func(n *driver.PlanNode) {
		if sum > 0 {
			n.Share /= sum
		} else {
			n.Share = 0
		}
		if n.Share > best {
			best, p.Slowest = n.Share, n.Label
		}
	})
	p.Findings = findings(p.Root, p.Analyzed)
}

// reads reports whether a step reads rows from a table or index.
func reads(op string) bool {
	op = strings.ToLower(op)
	return strings.Contains(op, "scan") || strings.Contains(op, "seek") || strings.Contains(op, "lookup")
}

func walk(n *driver.PlanNode, f func(*driver.PlanNode)) {
	f(n)
	for i := range n.Children {
		walk(&n.Children[i], f)
	}
}

// findings are what a measured plan shows worth a look: a scan that reads
// most of a big table to keep a few rows, a step that spilled, and row
// estimates far off.
func findings(root driver.PlanNode, analyzed bool) []driver.PlanFinding {
	out := []driver.PlanFinding{}
	seen := map[string]bool{}
	walk(&root, func(n *driver.PlanNode) {
		table := n.Relation
		if n.Schema != "" {
			table = n.Schema + "." + n.Relation
		}
		for _, note := range n.Notes {
			if note == "spilled to tempdb" && !seen["spill:"+n.Label] {
				seen["spill:"+n.Label] = true
				out = append(out, driver.PlanFinding{Severity: "warn", Title: n.Label + " spilled to tempdb",
					Detail: "It needed more memory than it was granted and wrote to tempdb, which is slow. Fresh statistics give a better grant."})
			}
			if note == "no join condition" && !seen["join"] {
				seen["join"] = true
				out = append(out, driver.PlanFinding{Severity: "warn", Title: "A join without a condition",
					Detail: "Every row of one side meets every row of the other. Check the join's ON clause."})
			}
		}
		if !analyzed || !reads(n.Op) || n.Relation == "" {
			return
		}
		kept := n.Rows * n.Loops
		read := kept + n.Removed
		if strings.Contains(n.Op, "Scan") && read >= bigScan && n.Removed/read >= 0.9 && !seen["scan:"+table] {
			seen["scan:"+table] = true
			f := driver.PlanFinding{
				Severity: "warn",
				Title:    "Full scan on " + table,
				Detail:   fmt.Sprintf("It reads %s rows to keep %s, discarding %.1f%%.", count(read), count(kept), 100*n.Removed/read),
			}
			if cols := indexColumns(n.Cond); len(cols) > 0 {
				f.Detail += " No index fits the filter on " + strings.Join(cols, ", ") + "."
				f.SQL = indexSQL(n.Schema, n.Relation, cols, nil)
			}
			out = append(out, f)
		}
		if misestimated(n.EstRows*n.Loops, kept) && !seen["est:"+table] {
			seen["est:"+table] = true
			out = append(out, driver.PlanFinding{
				Severity: "info",
				Title:    "Row estimate off on " + table,
				Detail: fmt.Sprintf("SQL Server expected %s rows and got %s, so it may have picked a poor plan. Fresh statistics help.",
					count(n.EstRows*n.Loops), count(kept)),
				SQL: "UPDATE STATISTICS " + dialect{}.table(n.Schema, n.Relation) + ";",
			})
		}
	})
	return out
}

func misestimated(est, got float64) bool {
	hi, lo := max(est, got), max(min(est, got), 1)
	return hi >= 1000 && hi/lo >= 10
}

// count writes a number of rows or loops, rounded, with separators.
func count(f float64) string {
	n := strconv.FormatInt(int64(f+0.5), 10)
	for i := len(n) - 3; i > 0; i -= 3 {
		n = n[:i] + "," + n[i:]
	}
	return n
}

func rowsWord(f float64) string {
	if int64(f+0.5) == 1 {
		return "1 row"
	}
	return count(f) + " rows"
}

var _ driver.ExplainConn = (*msConn)(nil)
