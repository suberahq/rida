package mysql

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/suberahq/rida/internal/driver"
)

// MariaDB writes its plan as JSON: EXPLAIN FORMAT=JSON with the
// optimizer's estimates, ANALYZE FORMAT=JSON with what running it measured
// as r_ fields beside them. Tables sit inside blocks that sort, buffer,
// join or materialize them. mariaPlan reads it into the steps MySQL's
// tree gives: a table read with a condition is a filter over a scan, so
// the rows a scan reads and the rows the filter keeps are both there, and
// the same findings apply.

// mariaPlan reads a MariaDB JSON plan.
func mariaPlan(raw, sql string, analyzed bool) (driver.Plan, error) {
	var top map[string]any
	if err := json.Unmarshal([]byte(raw), &top); err != nil {
		return driver.Plan{}, fmt.Errorf("read the plan: %v", err)
	}
	qb, ok := top["query_block"].(map[string]any)
	if !ok {
		return driver.Plan{}, errors.New("the server returned no plan")
	}
	r := mariaReader{names: aliases(sql), analyzed: analyzed}
	steps := r.content(qb)
	if len(steps) == 0 {
		return driver.Plan{}, errors.New("the server returned no plan")
	}
	root := steps[0]
	if len(steps) > 1 {
		root = r.wrap("Plan", "Plan", steps)
	}
	if ms, ok := num(qb, "r_total_time_ms"); ok && analyzed {
		root.TotalMs = max(root.TotalMs, ms)
	}
	if c, ok := num(qb, "cost"); ok {
		root.TotalCost = max(root.TotalCost, c)
	}
	p := driver.Plan{Root: root, Analyzed: analyzed, Raw: raw, Findings: []driver.PlanFinding{}}
	if opt, ok := top["query_optimization"].(map[string]any); ok && analyzed {
		p.PlanningMs, _ = num(opt, "r_total_time_ms")
	}
	finish(&p)
	walk(&p.Root, func(n *driver.PlanNode) { n.Detail = detail(*n, analyzed) })
	return p, nil
}

// mariaReader reads one plan.
type mariaReader struct {
	names    map[string]string
	analyzed bool
}

// num is a number field of a plan object.
func num(m map[string]any, k string) (float64, bool) {
	f, ok := m[k].(float64)
	return f, ok
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

// wrap is a step made of others: its cost and time are theirs, unless the
// plan gives its own.
func (r mariaReader) wrap(op, label string, children []driver.PlanNode) driver.PlanNode {
	n := driver.PlanNode{Op: op, Label: label, Notes: []string{}, Children: children}
	if n.Children == nil {
		n.Children = []driver.PlanNode{}
	}
	for _, ch := range children {
		n.TotalCost += ch.TotalCost
		n.TotalMs += ch.TotalMs
	}
	return n
}

// timed takes a block's own time, when it measured one.
func (r mariaReader) timed(n driver.PlanNode, m map[string]any) driver.PlanNode {
	if ms, ok := num(m, "r_total_time_ms"); ok && r.analyzed {
		n.TotalMs = max(n.TotalMs, ms)
	}
	return n
}

// content reads the steps inside a block, in the order MariaDB runs them.
func (r mariaReader) content(m map[string]any) []driver.PlanNode {
	var out []driver.PlanNode
	if msg := str(m, "message"); msg != "" {
		out = append(out, driver.PlanNode{Op: "Note", Label: msg, Notes: []string{}, Children: []driver.PlanNode{}})
	}
	if t, ok := m["table"].(map[string]any); ok {
		out = append(out, r.table(t))
	}
	if v, ok := m["nested_loop"].([]any); ok {
		out = append(out, r.list(v, "Nested loop join")...)
	}
	if v, ok := m["duplicates_removal"]; ok {
		var inner []driver.PlanNode
		switch x := v.(type) {
		case []any:
			inner = r.list(x, "Nested loop join")
		case map[string]any:
			inner = r.content(x)
		}
		out = append(out, r.wrap("Remove duplicates", "Remove duplicates", inner))
	}
	for _, k := range []string{"block-nl-join", "block_nl_join"} {
		if b, ok := m[k].(map[string]any); ok {
			label := "Join buffer"
			if jt := str(b, "join_type"); jt != "" {
				label += " (" + jt + ")"
			}
			n := r.wrap("Join buffer", label, r.content(b))
			n.Cond = str(b, "attached_condition")
			if n.Cond != "" {
				n.Label += ": " + n.Cond
			}
			out = append(out, n)
		}
	}
	if f, ok := m["filesort"].(map[string]any); ok {
		n := r.wrap("Sort", "Sort", r.content(f))
		if key := str(f, "sort_key"); key != "" {
			n.Label, n.Cond = "Sort: "+key, key
		}
		if rows, ok := num(f, "r_output_rows"); ok && r.analyzed {
			n.Rows, n.Loops = rows, 1
		}
		out = append(out, r.timed(n, f))
	}
	if t, ok := m["temporary_table"].(map[string]any); ok {
		out = append(out, r.timed(r.wrap("Temporary table", "Temporary table", r.content(t)), t))
	}
	if w, ok := m["window_functions_computation"].(map[string]any); ok {
		out = append(out, r.timed(r.wrap("Window functions", "Window functions", r.content(w)), w))
	}
	if s, ok := m["read_sorted_file"].(map[string]any); ok {
		out = append(out, r.content(s)...)
	}
	if u, ok := m["union_result"].(map[string]any); ok {
		var parts []driver.PlanNode
		specs, _ := u["query_specifications"].([]any)
		for _, s := range specs {
			if sm, ok := s.(map[string]any); ok {
				parts = append(parts, r.content(sm)...)
			}
		}
		label := "Union"
		if name := str(u, "table_name"); name != "" {
			label += " into " + name
		}
		out = append(out, r.timed(r.wrap("Union", label, parts), u))
	}
	if q, ok := m["query_block"].(map[string]any); ok {
		steps := r.content(q)
		if len(steps) == 1 {
			out = append(out, r.timed(steps[0], q))
		} else if len(steps) > 1 {
			out = append(out, r.timed(r.wrap("Query block", "Query block", steps), q))
		}
	}
	// A subquery's results kept by the values it depends on.
	for _, k := range []string{"subquery_cache", "expression_cache"} {
		if cache, ok := m[k].(map[string]any); ok {
			steps := r.content(cache)
			if hit, ok := num(cache, "r_hit_ratio"); ok && r.analyzed && len(steps) > 0 {
				steps[0].Notes = append(steps[0].Notes, fmt.Sprintf("%.0f%% of runs answered from the cache", hit))
			}
			out = append(out, steps...)
		}
	}
	for _, k := range []string{"subqueries", "attached_subqueries"} {
		subs, _ := m[k].([]any)
		for _, s := range subs {
			if sm, ok := s.(map[string]any); ok {
				out = append(out, r.wrap("Subquery", "Subquery", r.content(sm)))
			}
		}
	}
	if h := str(m, "having_condition"); h != "" && len(out) > 0 {
		out[len(out)-1].Notes = append(out[len(out)-1].Notes, "having "+h)
	}
	return out
}

// list reads a nested_loop's tables: one is itself, more are joined in
// order.
func (r mariaReader) list(items []any, op string) []driver.PlanNode {
	var steps []driver.PlanNode
	for _, it := range items {
		if m, ok := it.(map[string]any); ok {
			steps = append(steps, r.content(m)...)
		}
	}
	if len(steps) <= 1 {
		return steps
	}
	return []driver.PlanNode{r.wrap(op, op, steps)}
}

// table reads one table's access: a scan or lookup, under a filter when a
// condition drops rows, under an update or delete when it writes.
func (r mariaReader) table(t map[string]any) driver.PlanNode {
	name := str(t, "table_name")
	if msg := str(t, "message"); msg != "" && str(t, "access_type") == "" {
		label := msg
		if name != "" {
			label = name + ": " + msg
		}
		return driver.PlanNode{Op: "Note", Label: label, Notes: []string{}, Children: []driver.PlanNode{}}
	}
	scan := driver.PlanNode{Op: mariaAccess(str(t, "access_type")), Index: str(t, "key"), Notes: []string{}, Children: []driver.PlanNode{}}
	scan.Relation = name
	if real, ok := r.names[name]; ok {
		scan.Relation = real
	}
	scan.Label = scan.Op + " on " + name
	if scan.Index != "" {
		scan.Label += " using " + scan.Index
	}
	if strings.HasPrefix(name, "<") {
		scan.Relation = ""
	}
	est, _ := num(t, "rows")
	scan.EstRows = est
	scan.TotalCost, _ = num(t, "cost")
	filtered, fok := num(t, "filtered")
	if !fok {
		filtered = 100
	}
	var got, kept, loops float64
	if r.analyzed {
		loops, _ = num(t, "r_loops")
		got, _ = num(t, "r_rows")
		kept = got
		if rf, ok := num(t, "r_filtered"); ok {
			kept = got * rf / 100
		}
		scan.Rows, scan.Loops = got, loops
		tableMs, _ := num(t, "r_table_time_ms")
		scan.TotalMs = tableMs
		if loops == 0 {
			scan.Notes = append(scan.Notes, "never ran")
		}
	}
	for _, k := range []string{"materialized", "derived"} {
		if d, ok := t[k].(map[string]any); ok {
			scan.Children = append(scan.Children, r.wrap("Materialize", "Materialize", r.content(d)))
		}
	}
	if subs, ok := t["attached_subqueries"].([]any); ok {
		scan.Children = append(scan.Children, r.content(map[string]any{"subqueries": subs})...)
	}
	for _, ch := range scan.Children {
		scan.TotalMs += ch.TotalMs
	}
	n := scan
	if cond := str(t, "attached_condition"); cond != "" {
		n = driver.PlanNode{Op: "Filter", Label: "Filter: " + cond, Cond: cond, EstRows: est * filtered / 100,
			TotalCost: scan.TotalCost, Notes: []string{}, Children: []driver.PlanNode{scan}}
		if r.analyzed {
			other, _ := num(t, "r_other_time_ms")
			n.Rows, n.Loops, n.TotalMs = kept, loops, scan.TotalMs+other
		}
	} else if r.analyzed {
		other, _ := num(t, "r_other_time_ms")
		n.TotalMs += other
	}
	for _, w := range []struct{ key, op string }{{"update", "Update"}, {"delete", "Delete"}} {
		if _, ok := t[w.key]; ok {
			target := scan.Relation
			if target == "" {
				target = name
			}
			return r.wrap(w.op, w.op+" "+target, []driver.PlanNode{n})
		}
	}
	return n
}

// mariaAccess names an access type as MySQL's tree does.
func mariaAccess(access string) string {
	switch access {
	case "index_merge":
		return "Index merge"
	case "hash_ALL", "hash_index", "hash_range":
		return "Hash join scan"
	case "index_subquery", "unique_subquery":
		return "Index lookup"
	}
	return accessOp(access)
}
