package weaviate

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// dialect writes the GraphQL queries Rida builds itself.
type dialect struct{}

// QuoteIdent leaves a name as it is: GraphQL has no quoted names, and
// Weaviate's names are letters, digits and underscores.
func (dialect) QuoteIdent(name string) string { return name }

// Placeholder is $n, which the connection writes as a literal of the
// type its value key takes.
func (dialect) Placeholder(n int) string { return "$" + strconv.Itoa(n) }

// Cast leaves the placeholder as it is: the value key says the type.
func (dialect) Cast(placeholder, _ string) string { return placeholder }

// maxResults is as many objects as Weaviate returns for one query unless
// it is set up otherwise; without a limit it returns ten.
const maxResults = 10000

// SelectRows reads a collection's objects with Get.
func (dialect) SelectRows(sel driver.Select) (string, []any, error) {
	if sel.Name == "" {
		return "", nil, fmt.Errorf("%w: no collection", driver.ErrBadFilter)
	}
	where, args, err := whereClause(sel.Filters)
	if err != nil {
		return "", nil, err
	}
	limit := sel.Limit
	if limit <= 0 || limit > maxResults {
		limit = maxResults
	}
	coll, tenant := splitName(sel.Name)
	parts := []string{"limit: " + strconv.Itoa(limit)}
	if tenant != "" {
		parts = append([]string{"tenant: " + quote(tenant)}, parts...)
	}
	if where != "" {
		parts = append(parts, where)
	}
	marker := selectMarker + "(" + strings.Join(sel.Columns, " ") + ")"
	if n := sel.Near; n != nil {
		// Weaviate cannot sort what a vector search finds: it comes
		// nearest first, with its distance.
		switch {
		case n.Key != "":
			parts = append(parts, "nearObject: {id: "+quote(n.Key)+"}")
		case strings.TrimSpace(n.Text) != "":
			parts = append(parts, "nearText: {concepts: ["+quote(n.Text)+"]}")
		default:
			return "", nil, fmt.Errorf("%w: nothing to search for", driver.ErrBadFilter)
		}
		q := "{ Get { " + coll + "(" + strings.Join(parts, ", ") + ") { " + marker + " _additional { distance } } } }"
		return q, args, nil
	}
	var keys []string
	sorted := map[string]bool{}
	add := func(col string, desc bool) {
		if sorted[col] {
			return
		}
		sorted[col] = true
		order := "asc"
		if desc {
			order = "desc"
		}
		keys = append(keys, "{path: ["+quote(col)+"], order: "+order+"}")
	}
	for _, k := range sel.Sort {
		if k.Column == "" {
			return "", nil, fmt.Errorf("%w: sort without a column", driver.ErrBadFilter)
		}
		add(k.Column, k.Desc)
	}
	for _, col := range sel.OrderBy {
		add(col, false)
	}
	if len(keys) > 0 {
		parts = append(parts, "sort: ["+strings.Join(keys, ", ")+"]")
	}
	q := "{ Get { " + coll + "(" + strings.Join(parts, ", ") + ") { " + marker + " } } }"
	return q, args, nil
}

// operators are Weaviate's names for Rida's comparisons.
var operators = map[driver.FilterOp]string{
	driver.OpEq: "Equal", driver.OpNe: "NotEqual",
	driver.OpLt: "LessThan", driver.OpLe: "LessThanEqual",
	driver.OpGt: "GreaterThan", driver.OpGe: "GreaterThanEqual",
}

// whereClause writes filters as a where argument, with their values as
// $n placeholders the connection binds by each property's type.
func whereClause(filters []driver.Filter) (string, []any, error) {
	var args []any
	param := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	var groups [][]string
	for i, f := range filters {
		if f.Column == "" {
			return "", nil, fmt.Errorf("%w: no column", driver.ErrBadFilter)
		}
		col := f.Column
		if col == "_id" {
			col = "id"
		}
		path := "path: [" + quote(col) + "]"
		var cond string
		switch f.Op {
		case driver.OpEq, driver.OpNe, driver.OpLt, driver.OpLe, driver.OpGt, driver.OpGe:
			cond = "{" + path + ", operator: " + operators[f.Op] + ", valueRida: " + param(f.Value) + "}"
		case driver.OpContains:
			// Like matches * as any text; Weaviate has no way to write a
			// literal *, so one in the value matches anything too.
			cond = "{" + path + ", operator: Like, valueText: " + param("*"+f.Value+"*") + "}"
		case driver.OpIsNull, driver.OpNotNull:
			cond = "{" + path + ", operator: IsNull, valueBoolean: " + strconv.FormatBool(f.Op == driver.OpIsNull) + "}"
		case driver.OpInLast:
			since, err := since(f.Value, time.Now())
			if err != nil {
				return "", nil, err
			}
			cond = "{" + path + ", operator: GreaterThan, valueDate: " + param(since.UTC().Format(time.RFC3339)) + "}"
		default:
			return "", nil, fmt.Errorf("%w: unknown operator %q", driver.ErrBadFilter, f.Op)
		}
		if i == 0 || f.Or {
			groups = append(groups, nil)
		}
		groups[len(groups)-1] = append(groups[len(groups)-1], cond)
	}
	if len(groups) == 0 {
		return "", nil, nil
	}
	and := func(g []string) string {
		if len(g) == 1 {
			return g[0]
		}
		return "{operator: And, operands: [" + strings.Join(g, ", ") + "]}"
	}
	if len(groups) == 1 {
		return "where: " + and(groups[0]), args, nil
	}
	ors := make([]string, len(groups))
	for i, g := range groups {
		ors[i] = and(g)
	}
	return "where: {operator: Or, operands: [" + strings.Join(ors, ", ") + "]}", args, nil
}

// since is the time an interval such as "7 days" before now.
func since(s string, now time.Time) (time.Time, error) {
	f := strings.Fields(strings.ToLower(s))
	if len(f) != 2 {
		return time.Time{}, fmt.Errorf("%w: interval %q", driver.ErrBadFilter, s)
	}
	n, err := strconv.Atoi(f[0])
	if err != nil || n < 0 {
		return time.Time{}, fmt.Errorf("%w: interval %q", driver.ErrBadFilter, s)
	}
	switch strings.TrimSuffix(f[1], "s") {
	case "second":
		return now.Add(-time.Duration(n) * time.Second), nil
	case "minute":
		return now.Add(-time.Duration(n) * time.Minute), nil
	case "hour":
		return now.Add(-time.Duration(n) * time.Hour), nil
	case "day":
		return now.AddDate(0, 0, -n), nil
	case "week":
		return now.AddDate(0, 0, -7*n), nil
	case "month":
		return now.AddDate(0, -n, 0), nil
	case "year":
		return now.AddDate(-n, 0, 0), nil
	}
	return time.Time{}, fmt.Errorf("%w: interval unit %q", driver.ErrBadFilter, f[1])
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
