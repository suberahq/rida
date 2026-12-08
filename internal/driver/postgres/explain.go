package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/suberahq/rida/internal/driver"
)

var leadingExplain = regexp.MustCompile(`(?is)^\s*(?:(?:--[^\n]*\n|/\*.*?\*/)\s*)*explain\b`)

func (c *pgConn) Explain(ctx context.Context, sql string, args []any, analyze bool, timeout time.Duration) (driver.Plan, error) {
	if leadingExplain.MatchString(sql) {
		return driver.Plan{}, errors.New("this is already an EXPLAIN; run it to see its plan")
	}
	limit := fmt.Sprintf("%dms", timeout.Milliseconds())
	run := func(opts string) (string, error) {
		_, rows, _, err := c.readOnly(ctx, limit, "EXPLAIN ("+opts+") "+sql, args, 0)
		if err != nil {
			return "", err
		}
		if len(rows) != 1 || len(rows[0]) != 1 || rows[0][0] == nil {
			return "", errors.New("the server returned no plan")
		}
		return *rows[0][0], nil
	}
	notRun := ""
	raw, err := "", error(nil)
	if analyze {
		raw, err = run("ANALYZE, BUFFERS, VERBOSE, FORMAT JSON")
		// A statement that writes cannot run in a read-only transaction;
		// its plan is still worth seeing.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "25006" {
			analyze, err = false, nil
			notRun = "It changes data, so it was planned without running; times and rows are estimates."
		}
	}
	if !analyze && err == nil {
		raw, err = run("VERBOSE, FORMAT JSON")
	}
	if err != nil {
		return driver.Plan{}, err
	}
	p, err := parsePlan(raw, analyze)
	if err != nil {
		return driver.Plan{}, err
	}
	p.NotRun = notRun
	return p, nil
}

// pgPlan is a node of PostgreSQL's JSON plan.
type pgPlan struct {
	NodeType      string   `json:"Node Type"`
	Operation     string   `json:"Operation"`
	Strategy      string   `json:"Strategy"`
	JoinType      string   `json:"Join Type"`
	Relation      string   `json:"Relation Name"`
	Schema        string   `json:"Schema"`
	Alias         string   `json:"Alias"`
	Index         string   `json:"Index Name"`
	CTE           string   `json:"CTE Name"`
	Function      string   `json:"Function Name"`
	Subplan       string   `json:"Subplan Name"`
	Parallel      bool     `json:"Parallel Aware"`
	TotalCost     float64  `json:"Total Cost"`
	PlanRows      float64  `json:"Plan Rows"`
	ActualTime    float64  `json:"Actual Total Time"`
	ActualRows    float64  `json:"Actual Rows"`
	ActualLoops   float64  `json:"Actual Loops"`
	RemovedFilter float64  `json:"Rows Removed by Filter"`
	RemovedJoin   float64  `json:"Rows Removed by Join Filter"`
	RemovedCheck  float64  `json:"Rows Removed by Index Recheck"`
	Filter        string   `json:"Filter"`
	IndexCond     string   `json:"Index Cond"`
	HashCond      string   `json:"Hash Cond"`
	MergeCond     string   `json:"Merge Cond"`
	JoinFilter    string   `json:"Join Filter"`
	SortKey       []string `json:"Sort Key"`
	GroupKey      []string `json:"Group Key"`
	SortMethod    string   `json:"Sort Method"`
	SortSpace     float64  `json:"Sort Space Used"`
	SortSpaceType string   `json:"Sort Space Type"`
	HashBatches   float64  `json:"Hash Batches"`
	Workers       float64  `json:"Workers Launched"`
	Plans         []pgPlan `json:"Plans"`
}

func parsePlan(raw string, analyzed bool) (driver.Plan, error) {
	var top []struct {
		Plan      pgPlan  `json:"Plan"`
		Planning  float64 `json:"Planning Time"`
		Execution float64 `json:"Execution Time"`
	}
	if err := json.Unmarshal([]byte(raw), &top); err != nil || len(top) == 0 {
		return driver.Plan{}, fmt.Errorf("read the plan: %v", err)
	}
	p := driver.Plan{
		Analyzed: analyzed, PlanningMs: top[0].Planning, ExecutionMs: top[0].Execution,
		TotalCost: top[0].Plan.TotalCost, Raw: raw, Findings: []driver.PlanFinding{},
	}
	p.Root = convert(top[0].Plan, analyzed)
	// Shares are of the sum of every step's own part, so they add up to
	// one even where parallel workers make times overlap.
	var sum float64
	walk(&p.Root, func(n *driver.PlanNode) {
		if analyzed {
			sum += n.SelfMs
		} else {
			sum += n.Share // the step's own cost, until divided below
		}
	})
	best := -1.0
	walk(&p.Root, func(n *driver.PlanNode) {
		own := n.Share
		if analyzed {
			own = n.SelfMs
		}
		n.Share = 0
		if sum > 0 {
			n.Share = own / sum
		}
		if n.Share > best {
			best, p.Slowest = n.Share, n.Label
		}
		if analyzed && isScan(n.Op) {
			p.RowsRead += n.Rows*n.Loops + n.Removed
		}
	})
	p.Findings = findings(p.Root, analyzed)
	return p, nil
}

func walk(n *driver.PlanNode, f func(*driver.PlanNode)) {
	f(n)
	for i := range n.Children {
		walk(&n.Children[i], f)
	}
}

func isScan(op string) bool { return strings.HasSuffix(op, "Scan") }

func convert(pn pgPlan, analyzed bool) driver.PlanNode {
	// A write's step is ModifyTable; its operation says which.
	if pn.NodeType == "ModifyTable" && pn.Operation != "" {
		pn.NodeType = pn.Operation
	}
	loops := pn.ActualLoops
	if loops == 0 {
		loops = 1
	}
	n := driver.PlanNode{
		Op: pn.NodeType, Relation: pn.Relation, Schema: pn.Schema, Index: pn.Index,
		EstRows: pn.PlanRows, Rows: pn.ActualRows, Loops: loops, TotalCost: pn.TotalCost,
		Removed:  (pn.RemovedFilter + pn.RemovedJoin + pn.RemovedCheck) * loops,
		Cond:     firstNonEmpty(pn.IndexCond, pn.HashCond, pn.MergeCond, pn.Filter, pn.JoinFilter),
		TotalMs:  pn.ActualTime * loops,
		Notes:    []string{},
		Children: []driver.PlanNode{},
	}
	var childMs, childCost float64
	for _, c := range pn.Plans {
		cn := convert(c, analyzed)
		childMs += cn.TotalMs
		childCost += cn.TotalCost
		n.Children = append(n.Children, cn)
	}
	n.SelfMs = max(0, n.TotalMs-childMs)
	n.Share = max(0, pn.TotalCost-childCost) // own cost, made a share later
	n.Label, n.Detail = describe(pn, analyzed, loops)
	if pn.SortSpaceType == "Disk" {
		n.Notes = append(n.Notes, fmt.Sprintf("sorted on disk, %s", kb(pn.SortSpace)))
	}
	if pn.HashBatches > 1 {
		n.Notes = append(n.Notes, fmt.Sprintf("hashed in %.0f batches", pn.HashBatches))
	}
	if pn.Workers > 0 {
		n.Notes = append(n.Notes, fmt.Sprintf("%.0f parallel workers", pn.Workers))
	}
	if loops > 1 && analyzed {
		n.Notes = append(n.Notes, fmt.Sprintf("ran %s times", count(loops)))
	}
	return n
}

func describe(pn pgPlan, analyzed bool, loops float64) (label, detail string) {
	op := pn.NodeType
	switch {
	case op == "Aggregate" && pn.Strategy == "Hashed":
		op = "HashAggregate"
	case op == "Aggregate" && pn.Strategy == "Sorted":
		op = "GroupAggregate"
	}
	label = op
	name := pn.Relation
	if pn.Alias != "" && pn.Alias != pn.Relation && pn.Relation != "" {
		name += " " + pn.Alias
	}
	switch {
	case pn.Index != "" && name != "":
		label += " using " + pn.Index + " on " + name
	case pn.Index != "":
		label += " using " + pn.Index
	case name != "":
		label += " on " + name
	case pn.CTE != "":
		label += " on " + pn.CTE
	case pn.Function != "":
		label += " on " + pn.Function
	case pn.Alias != "" && strings.Contains(op, "Scan"):
		label += " on " + pn.Alias
	}
	if pn.JoinType != "" && pn.JoinType != "Inner" {
		label += " (" + strings.ToLower(pn.JoinType) + ")"
	}
	if pn.Subplan != "" {
		label += " · " + pn.Subplan
	}

	var parts []string
	rows := pn.ActualRows * loops
	// A write returns no rows unless it has RETURNING; its count says nothing.
	write := slices.Contains([]string{"Insert", "Update", "Delete", "Merge"}, pn.NodeType)
	switch {
	case write && rows == 0 && pn.PlanRows == 0:
	case analyzed && (pn.RemovedFilter > 0 || pn.RemovedCheck > 0):
		read := rows + (pn.RemovedFilter+pn.RemovedCheck)*loops
		parts = append(parts, fmt.Sprintf("%s rows read, %s kept", count(read), count(rows)))
	case analyzed:
		parts = append(parts, rowsOf(rows, "row"))
	default:
		parts = append(parts, "about "+rowsOf(pn.PlanRows*loops, "row"))
	}
	switch {
	case len(pn.SortKey) > 0:
		parts = append(parts, "by "+strings.Join(pn.SortKey, ", "))
	case len(pn.GroupKey) > 0:
		parts = append(parts, "group by "+strings.Join(pn.GroupKey, ", "))
	case pn.HashCond != "":
		parts = append(parts, tidyExpr(pn.HashCond))
	case pn.MergeCond != "":
		parts = append(parts, tidyExpr(pn.MergeCond))
	case pn.IndexCond != "":
		parts = append(parts, tidyExpr(pn.IndexCond))
	case pn.Filter != "":
		parts = append(parts, "where "+tidyExpr(pn.Filter))
	}
	return label, strings.Join(parts, " · ")
}

// findings are the things in a plan worth a look; measured plans only,
// since estimates cannot say what a scan really read.
func findings(root driver.PlanNode, analyzed bool) []driver.PlanFinding {
	out := []driver.PlanFinding{}
	if !analyzed {
		return out
	}
	seen := map[string]bool{}
	walk(&root, func(n *driver.PlanNode) {
		read := n.Rows*n.Loops + n.Removed
		switch {
		case n.Op == "Seq Scan" && n.Removed >= 10000 && n.Removed/read >= 0.9 && !seen["scan:"+n.Relation]:
			seen["scan:"+n.Relation] = true
			f := driver.PlanFinding{
				Severity: "warn",
				Title:    "Full table scan on " + n.Relation,
				Detail: fmt.Sprintf("It reads %s rows to keep %s, discarding %.1f%%.",
					count(read), count(n.Rows*n.Loops), 100*n.Removed/read),
			}
			if cols := indexColumns(n); len(cols) > 0 {
				f.Detail += " No index fits the filter on " + strings.Join(cols, ", ") + "."
				f.SQL = indexSQL(n, cols)
			}
			out = append(out, f)
		case isScan(n.Op) && n.Relation != "" && misestimated(n.EstRows*n.Loops, n.Rows*n.Loops) && !seen["est:"+n.Relation]:
			seen["est:"+n.Relation] = true
			out = append(out, driver.PlanFinding{
				Severity: "info",
				Title:    "Row estimate off on " + n.Relation,
				Detail: fmt.Sprintf("The planner expected %s rows and got %s, so it may have picked a poor plan. Fresh statistics help.",
					count(n.EstRows*n.Loops), count(n.Rows*n.Loops)),
				SQL: "ANALYZE " + qualified(n) + ";",
			})
		}
		for _, note := range n.Notes {
			if strings.HasPrefix(note, "sorted on disk") || strings.HasPrefix(note, "hashed in") {
				out = append(out, driver.PlanFinding{
					Severity: "info",
					Title:    "Spilled to disk in " + n.Label,
					Detail:   "It " + note + ": it did not fit in work_mem. Raising work_mem for the session can keep it in memory.",
				})
			}
		}
	})
	return out
}

func misestimated(est, got float64) bool {
	hi, lo := max(est, got), max(min(est, got), 1)
	return hi >= 1000 && hi/lo >= 10
}

var (
	condCol = regexp.MustCompile(`(?:^|[\s(])(?:"?[\w$]+"?\.)?("?[A-Za-z_][\w$]*"?)\s*(=|>=|<=|>|<)\s`)
	casts   = regexp.MustCompile(`\)::[\w ]+`)
)

// indexColumns are the columns a scan's filter compares, equalities first
// and one range after, as an index on them would be laid out.
func indexColumns(n *driver.PlanNode) []string {
	var eq, rng []string
	for _, m := range condCol.FindAllStringSubmatch(casts.ReplaceAllString(n.Cond, ")"), -1) {
		col := m[1]
		if strings.Contains(n.Cond, col+"(") {
			continue
		}
		if m[2] == "=" {
			if !slices.Contains(eq, col) {
				eq = append(eq, col)
			}
		} else if !slices.Contains(rng, col) && !slices.Contains(eq, col) {
			rng = append(rng, col)
		}
	}
	cols := eq
	if len(rng) > 0 {
		cols = append(cols, rng[0])
	}
	if len(cols) > 3 {
		cols = cols[:3]
	}
	return cols
}

func indexSQL(n *driver.PlanNode, cols []string) string {
	name := n.Relation + "_" + strings.Join(cols, "_") + "_idx"
	name = strings.ReplaceAll(name, `"`, "")
	if len(name) > 63 {
		name = name[:63]
	}
	return fmt.Sprintf("CREATE INDEX CONCURRENTLY %s\nON %s (%s);", quoteIdent(name), qualified(n), strings.Join(cols, ", "))
}

func qualified(n *driver.PlanNode) string {
	if n.Schema != "" {
		return quoteIdent(n.Schema) + "." + quoteIdent(n.Relation)
	}
	return quoteIdent(n.Relation)
}

func quoteIdent(s string) string {
	if plainIdent.MatchString(s) {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

func count(f float64) string {
	n := int64(f + 0.5)
	s := fmt.Sprint(n)
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func rowsOf(f float64, word string) string {
	if int64(f+0.5) == 1 {
		return "1 " + word
	}
	return count(f) + " " + word + "s"
}

func kb(f float64) string {
	if f >= 1024 {
		return fmt.Sprintf("%.1f MB", f/1024)
	}
	return fmt.Sprintf("%.0f kB", f)
}
