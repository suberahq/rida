package mysql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

var (
	leadingExplain = regexp.MustCompile(`(?i)^\s*(EXPLAIN|DESCRIBE|DESC)\b`)
	// aliasRe finds the tables a statement names, with their aliases.
	aliasRe = regexp.MustCompile("(?i)\\b(?:FROM|JOIN|UPDATE|INTO)\\s+((?:`[^`]+`|[A-Za-z_][\\w$]*)(?:\\.(?:`[^`]+`|[A-Za-z_][\\w$]*))?)(?:\\s+(?:AS\\s+)?(`[^`]+`|[A-Za-z_][\\w$]*))?")
	// meta is where a tree line's numbers begin.
	metaRe   = regexp.MustCompile(`\s{2}\((?:cost=|actual time=|never executed)`)
	costRe   = regexp.MustCompile(`\(cost=([0-9.e+-]+)(?: rows=([0-9.e+-]+))?\)`)
	actualRe = regexp.MustCompile(`\(actual time=([0-9.e+-]+)\.\.([0-9.e+-]+) rows=([0-9.e+-]+) loops=([0-9.e+-]+)\)`)
	onRe     = regexp.MustCompile("^(.*?) on (`?[\\w$<>]+`?)(?: using (`?[\\w$]+`?))?(?:\\s+(?:over\\s+)?(\\(.*\\)))?")
	condCol  = regexp.MustCompile("(?:^|[\\s(])(?:`?[\\w$]+`?\\.)?`?([A-Za-z_][\\w$]*)`?\\s*(=|>=|<=|>|<|like)\\s")
)

// bigScan is the number of rows from which reading most of a table to
// keep a few is worth a finding.
const bigScan = 10000

// Explain shows MySQL's plan for sql. MySQL 8 writes it as a tree of
// steps, each with its cost and, when run with EXPLAIN ANALYZE, its time.
// A single-table UPDATE or DELETE has no tree; it is read from the JSON
// plan, which gives the rows it examines but no cost, so its cost is the
// rows it examines.
func (c *mysqlConn) Explain(ctx context.Context, sql string, args []any, analyze bool, timeout time.Duration) (driver.Plan, error) {
	if leadingExplain.MatchString(stripComments(sql)) {
		return driver.Plan{}, errors.New("this is already an EXPLAIN; run it to see its plan")
	}
	if c.InTransaction() {
		return driver.Plan{}, driver.ErrInTransaction
	}
	if c.mariadb {
		return c.mariaExplain(ctx, sql, args, analyze, timeout)
	}
	if strings.HasPrefix(c.version, "5.") {
		return driver.Plan{}, fmt.Errorf("Rida reads MySQL's plans from version 8.0.18; this server is %s", c.version)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	notRun := ""
	if analyze && !readVerbs[verb(sql)] {
		analyze = false
		notRun = "It changes data, so it was planned without running; times and rows are estimates."
	}
	if analyze {
		var raw string
		err := c.readOnly(ctx, func(ctx context.Context) error {
			return c.queryRow(ctx, "EXPLAIN ANALYZE "+sql, args, &raw)
		})
		if err != nil {
			return driver.Plan{}, err
		}
		return treePlan(raw, sql, true)
	}
	var raw string
	if err := c.queryRow(ctx, "EXPLAIN FORMAT=TREE "+sql, args, &raw); err != nil {
		return driver.Plan{}, err
	}
	var p driver.Plan
	var err error
	if strings.Contains(raw, "not executable by iterator executor") {
		var js string
		if err := c.queryRow(ctx, "EXPLAIN FORMAT=JSON "+sql, args, &js); err != nil {
			return driver.Plan{}, err
		}
		p, err = jsonPlan(js, sql)
	} else {
		p, err = treePlan(raw, sql, false)
	}
	if err != nil {
		return driver.Plan{}, err
	}
	p.NotRun = notRun
	return p, nil
}

// mariaExplain shows MariaDB's plan, from its JSON; with analyze it runs
// a statement that only reads, in a read-only transaction, with ANALYZE.
func (c *mysqlConn) mariaExplain(ctx context.Context, sql string, args []any, analyze bool, timeout time.Duration) (driver.Plan, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	notRun := ""
	if analyze && !readVerbs[verb(sql)] {
		analyze = false
		notRun = "It changes data, so it was planned without running; times and rows are estimates."
	}
	var raw string
	var err error
	if analyze {
		err = c.readOnly(ctx, func(ctx context.Context) error {
			return c.queryRow(ctx, "ANALYZE FORMAT=JSON "+sql, args, &raw)
		})
	} else {
		err = c.queryRow(ctx, "EXPLAIN FORMAT=JSON "+sql, args, &raw)
	}
	if err != nil {
		return driver.Plan{}, err
	}
	p, err := mariaPlan(raw, sql, analyze)
	if err != nil {
		return driver.Plan{}, err
	}
	p.NotRun = notRun
	return p, nil
}

// aliases maps each alias a statement gives a table, and each table's own
// name, to the table.
func aliases(sql string) map[string]string {
	out := map[string]string{}
	for _, m := range aliasRe.FindAllStringSubmatch(sql, -1) {
		table := m[1]
		if i := strings.LastIndexByte(table, '.'); i >= 0 {
			table = table[i+1:]
		}
		table = strings.Trim(table, "`")
		if keyword(table) {
			continue
		}
		out[table] = table
		if a := strings.Trim(m[2], "`"); a != "" && !keyword(a) {
			out[a] = table
		}
	}
	return out
}

func keyword(w string) bool {
	switch strings.ToUpper(w) {
	case "SELECT", "WHERE", "ON", "USING", "SET", "VALUES", "JOIN", "LEFT", "RIGHT", "INNER", "OUTER", "CROSS",
		"NATURAL", "GROUP", "ORDER", "LIMIT", "HAVING", "UNION", "STRAIGHT_JOIN", "LATERAL", "WINDOW", "FOR", "LOCK":
		return true
	}
	return false
}

// treePlan reads MySQL's tree: one step a line, "-> " after four spaces
// for each level.
func treePlan(raw, sql string, analyzed bool) (driver.Plan, error) {
	names := aliases(sql)
	type frame struct {
		depth int
		node  *driver.PlanNode
	}
	root := &driver.PlanNode{}
	stack := []frame{{-1, root}}
	for _, line := range strings.Split(raw, "\n") {
		i := strings.Index(line, "-> ")
		if i < 0 {
			continue
		}
		depth := i / 4
		n := step(line[i+3:], names, analyzed)
		for len(stack) > 1 && stack[len(stack)-1].depth >= depth {
			stack = stack[:len(stack)-1]
		}
		parent := stack[len(stack)-1].node
		parent.Children = append(parent.Children, n)
		stack = append(stack, frame{depth, &parent.Children[len(parent.Children)-1]})
	}
	if len(root.Children) == 0 {
		return driver.Plan{}, errors.New("the server returned no plan")
	}
	top := root.Children[0]
	if len(root.Children) > 1 {
		top = driver.PlanNode{Op: "Plan", Label: "Plan", Children: root.Children}
	}
	p := driver.Plan{Analyzed: analyzed, Raw: raw, Findings: []driver.PlanFinding{}}
	p.Root = top
	finish(&p)
	return p, nil
}

// step reads one line of the tree.
func step(line string, names map[string]string, analyzed bool) driver.PlanNode {
	n := driver.PlanNode{Notes: []string{}, Children: []driver.PlanNode{}}
	label := line
	if loc := metaRe.FindStringIndex(line); loc != nil {
		label = line[:loc[0]]
	}
	n.Label = strings.TrimSpace(label)
	if m := costRe.FindStringSubmatch(line); m != nil {
		n.TotalCost, _ = strconv.ParseFloat(m[1], 64)
		n.EstRows, _ = strconv.ParseFloat(m[2], 64)
	}
	if m := actualRe.FindStringSubmatch(line); m != nil {
		last, _ := strconv.ParseFloat(m[2], 64)
		n.Rows, _ = strconv.ParseFloat(m[3], 64)
		n.Loops, _ = strconv.ParseFloat(m[4], 64)
		n.TotalMs = last * n.Loops
	} else if analyzed && strings.Contains(line, "(never executed)") {
		n.Notes = append(n.Notes, "never ran")
	}
	n.Op = n.Label
	switch {
	case strings.HasPrefix(n.Label, "Update "):
		n.Op = "Update"
	case strings.HasPrefix(n.Label, "Delete from "):
		n.Op = "Delete"
	case strings.HasPrefix(n.Label, "Insert into "):
		n.Op = "Insert"
	default:
		if op, rest, ok := strings.Cut(n.Label, ": "); ok && !strings.Contains(op, " on ") {
			n.Op, n.Cond = op, rest
		} else if m := onRe.FindStringSubmatch(n.Label); m != nil {
			n.Op = m[1]
			alias := strings.Trim(m[2], "`")
			n.Relation = alias
			if t, ok := names[alias]; ok {
				n.Relation = t
			}
			n.Index = strings.Trim(m[3], "`")
			n.Cond = m[4]
		} else if op, rest, ok := strings.Cut(n.Label, " ("); ok {
			n.Op, n.Cond = op, "("+rest
		}
	}
	n.Detail = detail(n, analyzed)
	return n
}

// detail says what a step does in a few words.
func detail(n driver.PlanNode, analyzed bool) string {
	var parts []string
	if analyzed && n.Loops > 0 {
		parts = append(parts, rows(n.Rows*n.Loops))
		if n.Loops > 1 {
			parts = append(parts, fmt.Sprintf("%s loops", count(n.Loops)))
		}
	} else if n.EstRows > 0 {
		parts = append(parts, "about "+rows(n.EstRows))
	}
	if n.Index != "" {
		parts = append(parts, "index "+n.Index)
	}
	return strings.Join(parts, " · ")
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
		if p.Analyzed {
			own = n.SelfMs
		}
		n.Share = own // divided below
		sum += own
		p.TotalCost = max(p.TotalCost, n.TotalCost)
		if p.Analyzed && reads(n.Op) {
			p.RowsRead += n.Rows * n.Loops
		}
		// A filter's rows dropped are its input's rows it did not keep.
		if p.Analyzed && n.Op == "Filter" && len(n.Children) == 1 {
			in := n.Children[0].Rows * n.Children[0].Loops
			n.Removed = max(in-n.Rows*n.Loops, 0)
		}
	})
	if p.Analyzed {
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
	return strings.Contains(op, "scan") || strings.Contains(op, "lookup")
}

func walk(n *driver.PlanNode, f func(*driver.PlanNode)) {
	f(n)
	for i := range n.Children {
		walk(&n.Children[i], f)
	}
}

func findings(root driver.PlanNode, analyzed bool) []driver.PlanFinding {
	out := []driver.PlanFinding{}
	if !analyzed {
		return out
	}
	seen := map[string]bool{}
	walk(&root, func(n *driver.PlanNode) {
		// A filter that drops most of a whole table it read.
		if n.Op == "Filter" && len(n.Children) == 1 && n.Children[0].Op == "Table scan" && n.Children[0].Relation != "" {
			scan := n.Children[0]
			read := scan.Rows * scan.Loops
			if read >= bigScan && n.Removed/read >= 0.9 && !seen["scan:"+scan.Relation] {
				seen["scan:"+scan.Relation] = true
				f := driver.PlanFinding{
					Severity: "warn",
					Title:    "Full table scan on " + scan.Relation,
					Detail: fmt.Sprintf("It reads %s rows to keep %s, discarding %.1f%%.",
						count(read), count(n.Rows*n.Loops), 100*n.Removed/read),
				}
				if cols := indexColumns(n.Cond); len(cols) > 0 {
					f.Detail += " No index fits the filter on " + strings.Join(cols, ", ") + "."
					f.SQL = indexSQL(scan.Relation, cols)
				}
				out = append(out, f)
			}
		}
		if reads(n.Op) && n.Relation != "" && !strings.HasPrefix(n.Relation, "<") && misestimated(n.EstRows*n.Loops, n.Rows*n.Loops) && !seen["est:"+n.Relation] {
			seen["est:"+n.Relation] = true
			out = append(out, driver.PlanFinding{
				Severity: "info",
				Title:    "Row estimate off on " + n.Relation,
				Detail: fmt.Sprintf("The optimizer expected %s rows and got %s, so it may have picked a poor plan. Fresh statistics help.",
					count(n.EstRows*n.Loops), count(n.Rows*n.Loops)),
				SQL: "ANALYZE TABLE " + dialect{}.QuoteIdent(n.Relation) + ";",
			})
		}
	})
	return out
}

func misestimated(est, got float64) bool {
	hi, lo := max(est, got), max(min(est, got), 1)
	return hi >= 1000 && hi/lo >= 10
}

// indexColumns are the columns a filter compares, equalities first and
// one range after, as an index on them would be laid out.
func indexColumns(cond string) []string {
	var eq, rng []string
	seen := map[string]bool{}
	for _, m := range condCol.FindAllStringSubmatch(cond, -1) {
		col := m[1]
		if seen[col] || keyword(col) {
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

func indexSQL(table string, cols []string) string {
	d := dialect{}
	quoted := make([]string, len(cols))
	for i, c := range cols {
		quoted[i] = d.QuoteIdent(c)
	}
	name := table + "_" + strings.Join(cols, "_")
	if len(name) > 64 {
		name = name[:64]
	}
	return fmt.Sprintf("CREATE INDEX %s ON %s (%s);", d.QuoteIdent(name), d.QuoteIdent(table), strings.Join(quoted, ", "))
}

// jsonTable is a table of MySQL's JSON plan.
type jsonTable struct {
	Name     string   `json:"table_name"`
	Access   string   `json:"access_type"`
	Key      string   `json:"key"`
	Examined float64  `json:"rows_examined_per_scan"`
	Filtered string   `json:"filtered"`
	Cond     string   `json:"attached_condition"`
	Update   bool     `json:"update"`
	Delete   bool     `json:"delete"`
	Message  string   `json:"message"`
	Keys     []string `json:"used_key_parts"`
}

// jsonPlan reads the JSON plan of a single-table write.
func jsonPlan(raw, sql string) (driver.Plan, error) {
	var top struct {
		Block struct {
			Cost struct {
				Query string `json:"query_cost"`
			} `json:"cost_info"`
			Table   jsonTable `json:"table"`
			Message string    `json:"message"`
		} `json:"query_block"`
	}
	if err := json.Unmarshal([]byte(raw), &top); err != nil {
		return driver.Plan{}, fmt.Errorf("read the plan: %v", err)
	}
	t := top.Block.Table
	filtered := 100.0
	if f, err := strconv.ParseFloat(t.Filtered, 64); err == nil {
		filtered = f
	}
	scan := driver.PlanNode{Op: accessOp(t.Access), Relation: t.Name, Index: t.Key, Cond: t.Cond,
		EstRows: t.Examined * filtered / 100, Notes: []string{}, Children: []driver.PlanNode{}}
	scan.Label = scan.Op + " on " + t.Name
	if t.Key != "" {
		scan.Label += " using " + t.Key
	}
	op := "Update"
	if t.Delete || verb(sql) == "DELETE" {
		op = "Delete"
	}
	root := driver.PlanNode{Op: op, Label: op + " " + t.Name, Relation: t.Name, EstRows: scan.EstRows,
		Notes: []string{}, Children: []driver.PlanNode{scan}}
	if t.Name == "" {
		msg := firstNonEmpty(t.Message, top.Block.Message, "no rows to change")
		root = driver.PlanNode{Op: op, Label: op + ": " + msg, Notes: []string{}, Children: []driver.PlanNode{}}
	}
	p := driver.Plan{Root: root, Raw: raw, Findings: []driver.PlanFinding{}}
	p.TotalCost = t.Examined
	if c, err := strconv.ParseFloat(top.Block.Cost.Query, 64); err == nil {
		p.TotalCost = c
	}
	p.Root.TotalCost = p.TotalCost
	if len(p.Root.Children) > 0 {
		p.Root.Children[0].TotalCost = p.TotalCost
		p.Root.Children[0].Detail = detail(p.Root.Children[0], false)
	}
	p.Root.Detail = detail(p.Root, false)
	p.Slowest = p.Root.Label
	if len(p.Root.Children) > 0 {
		p.Root.Children[0].Share = 1
		p.Slowest = p.Root.Children[0].Label
	}
	return p, nil
}

// accessOp names a JSON plan's access type as the tree does.
func accessOp(access string) string {
	switch access {
	case "ALL":
		return "Table scan"
	case "index":
		return "Index scan"
	case "range":
		return "Index range scan"
	case "ref", "ref_or_null", "fulltext":
		return "Index lookup"
	case "eq_ref", "const", "system":
		return "Single-row index lookup"
	}
	return firstNonEmpty(access, "Read")
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

// count writes a number of rows or loops, rounded, with separators.
func count(f float64) string {
	n := strconv.FormatInt(int64(f+0.5), 10)
	for i := len(n) - 3; i > 0; i -= 3 {
		n = n[:i] + "," + n[i:]
	}
	return n
}

func rows(f float64) string {
	if int64(f+0.5) == 1 {
		return "1 row"
	}
	return count(f) + " rows"
}

var _ driver.ExplainConn = (*mysqlConn)(nil)
