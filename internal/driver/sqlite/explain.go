package sqlite

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// bigTable is the row count from which reading a whole table, or sorting
// what it gives, is worth a note.
const bigTable = 10000

var (
	leadingExplain = regexp.MustCompile(`(?i)^\s*EXPLAIN\b`)
	// fromRe finds the tables a statement names, with their aliases.
	fromRe = regexp.MustCompile(`(?i)\b(?:FROM|JOIN|UPDATE|INTO)\s+("(?:[^"]|"")+"|[A-Za-z_][\w$]*)(?:\s+(?:AS\s+)?("(?:[^"]|"")+"|[A-Za-z_][\w$]*))?`)
	stepRe = regexp.MustCompile(`^(SCAN|SEARCH)\s+(\S+)(?:\s+(.*))?$`)
	autoRe = regexp.MustCompile(`USING AUTOMATIC (?:PARTIAL )?COVERING INDEX \((.*)\)`)
	colRe  = regexp.MustCompile(`([A-Za-z_][\w$]*)\s*(?:=|>|<|>=|<=)\s*\?`)
)

// planRow is a row of EXPLAIN QUERY PLAN.
type planRow struct {
	id, parent int
	detail     string
}

// Explain shows SQLite's plan for sql: the steps it takes, in the order it
// takes them. SQLite times no step, so the plan has no shares. With
// analyze, a statement that only reads also runs, read-only, to time it.
func (c *sqliteConn) Explain(ctx context.Context, sql string, args []any, analyze bool, timeout time.Duration) (driver.Plan, error) {
	if leadingExplain.MatchString(stripComments(sql)) {
		return driver.Plan{}, errors.New("this is already an EXPLAIN; run it to see its plan")
	}
	if c.InTransaction() {
		return driver.Plan{}, driver.ErrInTransaction
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	rows, err := c.conn.QueryContext(ctx, "EXPLAIN QUERY PLAN "+sql, args...)
	if err != nil {
		return driver.Plan{}, err
	}
	var steps []planRow
	for rows.Next() {
		var r planRow
		var unused int
		if err := rows.Scan(&r.id, &r.parent, &unused, &r.detail); err != nil {
			rows.Close()
			return driver.Plan{}, err
		}
		steps = append(steps, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return driver.Plan{}, err
	}
	if len(steps) == 0 {
		return driver.Plan{}, errors.New("SQLite returned no plan")
	}

	p := driver.Plan{NoShares: true, Findings: []driver.PlanFinding{}}
	aliases := tableAliases(sql)
	sizes := map[string]int64{}
	estimates := c.estimates(ctx)
	size := func(table string) int64 {
		if n, ok := sizes[table]; ok {
			return n
		}
		n, ok := estimates[table]
		if !ok {
			// Without ANALYZE's numbers, count, briefly.
			cctx, cancel := context.WithTimeout(ctx, countTimeout)
			defer cancel()
			if err := c.conn.QueryRowContext(cctx, "SELECT count(*) FROM "+dialect{}.QuoteIdent(table)).Scan(&n); err != nil {
				n = -1
			}
		}
		sizes[table] = n
		return n
	}

	children := map[int][]planRow{}
	for _, r := range steps {
		children[r.parent] = append(children[r.parent], r)
	}
	var raw strings.Builder
	var build func(r planRow, depth, at int, siblings []planRow) driver.PlanNode
	build = func(r planRow, depth, at int, siblings []planRow) driver.PlanNode {
		fmt.Fprintf(&raw, "%s%s\n", strings.Repeat("   ", depth), r.detail)
		n := driver.PlanNode{Op: r.detail, Label: r.detail, Notes: []string{}, Children: []driver.PlanNode{}}
		if m := stepRe.FindStringSubmatch(r.detail); m != nil {
			n.Op, n.Label, n.Detail = m[1], m[1]+" "+m[2], strings.ToLower(m[3])
			table := aliases[strings.Trim(m[2], `"`)]
			if table == "" {
				table = strings.Trim(m[2], `"`)
			}
			if c.isTable(ctx, table) {
				n.Relation, n.Schema = table, Main
				if table != strings.Trim(m[2], `"`) {
					n.Label += " (" + table + ")"
				}
			}
			if i := strings.Index(m[3], "INDEX "); i >= 0 {
				n.Index = strings.Fields(m[3][i+len("INDEX "):] + " ")[0]
			}
			plain := m[1] == "SCAN" && m[3] == ""
			if plain && n.Relation != "" {
				n.Notes = append(n.Notes, "reads every row")
				// A scan after another loop at its level runs once for each
				// row that loop gives.
				inner := false
				for _, s := range siblings[:at] {
					if strings.HasPrefix(s.detail, "SCAN ") || strings.HasPrefix(s.detail, "SEARCH ") {
						inner = true
					}
				}
				rowsN := size(n.Relation)
				switch {
				case inner:
					p.Findings = append(p.Findings, driver.PlanFinding{
						Severity: "warn",
						Title:    "Reads all of " + n.Relation + " for each row before it",
						Detail:   fmt.Sprintf("Nothing lets SQLite look up the matching rows of %s, so it reads all%s of its rows once for every row of the loop before it. An index on the columns %s is joined by lets it search instead.", n.Relation, rowCount(rowsN), n.Relation),
					})
				case rowsN >= bigTable && hasWhere(sql):
					p.Findings = append(p.Findings, driver.PlanFinding{
						Severity: "info",
						Title:    "Reads every row of " + n.Relation,
						Detail:   fmt.Sprintf("No index fits how this statement picks rows from %s, so SQLite reads all%s of them. An index on the column it filters by lets SQLite search instead.", n.Relation, rowCount(rowsN)),
					})
				}
			}
			if a := autoRe.FindStringSubmatch(r.detail); a != nil && n.Relation != "" {
				n.Notes = append(n.Notes, "temporary index")
				var cols []string
				for _, cm := range colRe.FindAllStringSubmatch(a[1], -1) {
					cols = append(cols, cm[1])
				}
				f := driver.PlanFinding{
					Severity: "warn",
					Title:    "Builds a temporary index on " + n.Relation + " every time",
					Detail:   fmt.Sprintf("No index on %s fits this join, so SQLite builds one each time the statement runs and throws it away. A lasting index does that work once.", n.Relation),
				}
				if len(cols) > 0 {
					q := dialect{}.QuoteIdent
					quoted := make([]string, len(cols))
					for i, col := range cols {
						quoted[i] = q(col)
					}
					f.SQL = fmt.Sprintf("CREATE INDEX %s ON %s (%s);", q(n.Relation+"_"+strings.Join(cols, "_")+"_idx"), q(n.Relation), strings.Join(quoted, ", "))
				}
				p.Findings = append(p.Findings, f)
			}
		} else if strings.HasPrefix(r.detail, "USE TEMP B-TREE FOR ") {
			n.Op = "USE TEMP B-TREE"
			n.Label = "Sort for " + strings.TrimPrefix(r.detail, "USE TEMP B-TREE FOR ")
			n.Notes = append(n.Notes, "sorts itself")
		}
		kids := children[r.id]
		for i, k := range kids {
			n.Children = append(n.Children, build(k, depth+1, i, kids))
		}
		return n
	}
	top := children[0]
	if len(top) == 1 && len(children[top[0].id]) == 0 {
		p.Root = build(top[0], 0, 0, top)
	} else {
		p.Root = driver.PlanNode{Op: "QUERY PLAN", Label: "The statement", Notes: []string{}}
		for i, r := range top {
			p.Root.Children = append(p.Root.Children, build(r, 0, i, top))
		}
	}
	p.Raw = strings.TrimRight(raw.String(), "\n")
	p.Slowest = "Not timed by SQLite"

	// A sort of many rows is worth a note.
	var biggest int64
	for _, n := range sizes {
		biggest = max(biggest, n)
	}
	if strings.Contains(p.Raw, "USE TEMP B-TREE FOR ORDER BY") && biggest >= bigTable {
		p.Findings = append(p.Findings, driver.PlanFinding{
			Severity: "info",
			Title:    "Sorts the rows itself",
			Detail:   "No index gives the rows in the ORDER BY's order, so SQLite sorts them after reading them all. An index on those columns lets it read them in order, and stop early with a LIMIT.",
		})
	}

	if !analyze {
		return p, nil
	}
	switch verb(sql) {
	case "SELECT", "WITH", "VALUES":
	default:
		p.NotRun = "It changes data, so it was planned without running."
		return p, nil
	}
	start := time.Now()
	n, err := c.countReadOnly(ctx, sql, args)
	if err != nil {
		if ctx.Err() != nil {
			return driver.Plan{}, fmt.Errorf("it ran longer than %s, so it was stopped", timeout)
		}
		if strings.Contains(err.Error(), "attempt to write a readonly database") {
			p.NotRun = "It changes data, so it was planned without running."
			return p, nil
		}
		return driver.Plan{}, err
	}
	p.Analyzed = true
	p.ExecutionMs = float64(time.Since(start).Microseconds()) / 1000
	p.Root.Rows = float64(n)
	return p, nil
}

// countReadOnly runs a statement with writes refused, in a transaction
// that is rolled back, and counts its rows.
func (c *sqliteConn) countReadOnly(ctx context.Context, sql string, args []any) (n int64, err error) {
	if err := c.SetReadOnly(ctx, true); err != nil {
		return 0, err
	}
	defer func() {
		if rerr := c.SetReadOnly(context.WithoutCancel(ctx), false); rerr != nil && err == nil {
			err = rerr
		}
	}()
	if _, err := c.conn.ExecContext(ctx, "BEGIN"); err != nil {
		return 0, err
	}
	defer c.conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
	rows, err := c.conn.QueryContext(ctx, sql, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for rows.Next() {
		n++
	}
	return n, rows.Err()
}

// isTable reports whether name is a table of the database.
func (c *sqliteConn) isTable(ctx context.Context, name string) bool {
	var one int
	return c.conn.QueryRowContext(ctx, "SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = ?1", name).Scan(&one) == nil
}

// tableAliases maps the names a statement gives its tables to the tables.
func tableAliases(sql string) map[string]string {
	out := map[string]string{}
	unquote := func(s string) string {
		if strings.HasPrefix(s, `"`) {
			return strings.ReplaceAll(s[1:len(s)-1], `""`, `"`)
		}
		return s
	}
	for _, m := range fromRe.FindAllStringSubmatch(sql, -1) {
		table := unquote(m[1])
		out[table] = table
		if alias := unquote(m[2]); alias != "" && !keyword(alias) {
			out[alias] = table
		}
	}
	return out
}

// keyword reports whether a word after a table name starts the next clause
// rather than naming an alias.
func keyword(w string) bool {
	switch strings.ToUpper(w) {
	case "WHERE", "JOIN", "LEFT", "RIGHT", "FULL", "INNER", "OUTER", "CROSS", "NATURAL", "ON", "USING",
		"GROUP", "ORDER", "LIMIT", "HAVING", "WINDOW", "UNION", "EXCEPT", "INTERSECT", "SET", "VALUES",
		"DEFAULT", "SELECT", "RETURNING", "AS", "INDEXED", "NOT":
		return true
	}
	return false
}

func hasWhere(sql string) bool { return regexp.MustCompile(`(?i)\bWHERE\b`).MatchString(sql) }

// rowCount writes " 12,345" for a known count, nothing otherwise.
func rowCount(n int64) string {
	if n < 0 {
		return ""
	}
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return " " + s
}
