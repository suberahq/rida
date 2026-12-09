package mysql

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/suberahq/rida/internal/driver"
)

// dialect writes SQL the way MySQL reads it.
type dialect struct{}

// QuoteIdent quotes a name in backticks, doubling any inside.
func (dialect) QuoteIdent(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

// Placeholder is ?: MySQL's markers are not numbered.
func (dialect) Placeholder(int) string { return "?" }

func (dialect) Cast(placeholder, typ string) string {
	return "CAST(" + placeholder + " AS " + castType(typ) + ")"
}

// castType is the type CAST takes for a column type: CAST knows fewer
// names than columns do.
func castType(typ string) string {
	t := strings.ToLower(strings.TrimSpace(typ))
	base, _, _ := strings.Cut(t, "(")
	switch strings.TrimSpace(strings.TrimSuffix(base, " unsigned")) {
	case "tinyint", "smallint", "mediumint", "int", "integer", "bigint":
		if strings.Contains(t, "unsigned") {
			return "UNSIGNED"
		}
		return "SIGNED"
	case "decimal", "numeric":
		return strings.ToUpper(t)
	case "float", "double", "real":
		return "DOUBLE"
	case "date":
		return "DATE"
	case "datetime", "timestamp":
		return "DATETIME(6)"
	case "time":
		return "TIME(6)"
	case "json":
		return "JSON"
	case "binary", "varbinary", "blob", "tinyblob", "mediumblob", "longblob":
		return "BINARY"
	}
	return "CHAR"
}

// table is schema.name, quoted.
func (d dialect) table(schema, name string) string {
	if schema == "" {
		return d.QuoteIdent(name)
	}
	return d.QuoteIdent(schema) + "." + d.QuoteIdent(name)
}

// SelectRows reads a table's rows. Values are always bound.
func (d dialect) SelectRows(sel driver.Select) (string, []any, error) {
	var b strings.Builder
	var args []any
	b.WriteString("SELECT ")
	if len(sel.Columns) == 0 {
		b.WriteString("*")
	}
	for i, col := range sel.Columns {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(d.QuoteIdent(col))
	}
	b.WriteString(" FROM " + d.table(sel.Schema, sel.Name))

	var groups [][]string
	for i, f := range sel.Filters {
		if f.Column == "" {
			return "", nil, fmt.Errorf("%w: no column", driver.ErrBadFilter)
		}
		col := d.QuoteIdent(f.Column)
		param := func(v any) string {
			args = append(args, v)
			return "?"
		}
		var cond string
		switch f.Op {
		case driver.OpEq, driver.OpNe, driver.OpLt, driver.OpLe, driver.OpGt, driver.OpGe:
			// A text value compares as MySQL converts it for the column.
			cond = col + " " + string(f.Op) + " " + param(f.Value)
		case driver.OpContains:
			// LOCATE rather than LIKE, so % and _ in the value are literal.
			cond = "LOCATE(LOWER(" + param(f.Value) + "), LOWER(CAST(" + col + " AS CHAR))) > 0"
		case driver.OpIsNull:
			cond = col + " IS NULL"
		case driver.OpNotNull:
			cond = col + " IS NOT NULL"
		case driver.OpInLast:
			n, unit, err := interval(f.Value)
			if err != nil {
				return "", nil, err
			}
			cond = col + " > NOW() - INTERVAL " + strconv.Itoa(n) + " " + unit
		default:
			return "", nil, fmt.Errorf("%w: unknown operator %q", driver.ErrBadFilter, f.Op)
		}
		if i == 0 || f.Or {
			groups = append(groups, nil)
		}
		groups[len(groups)-1] = append(groups[len(groups)-1], cond)
	}
	for i, g := range groups {
		if i == 0 {
			b.WriteString(" WHERE ")
		} else {
			b.WriteString(" OR ")
		}
		if len(groups) > 1 && len(g) > 1 {
			b.WriteString("(" + strings.Join(g, " AND ") + ")")
		} else {
			b.WriteString(strings.Join(g, " AND "))
		}
	}

	var order []string
	sorted := map[string]bool{}
	for _, k := range sel.Sort {
		if k.Column == "" {
			return "", nil, fmt.Errorf("%w: sort without a column", driver.ErrBadFilter)
		}
		if sorted[k.Column] {
			continue
		}
		sorted[k.Column] = true
		o := d.QuoteIdent(k.Column)
		if k.Desc {
			o += " DESC"
		}
		order = append(order, o)
	}
	for _, col := range sel.OrderBy {
		if !sorted[col] {
			sorted[col] = true
			order = append(order, d.QuoteIdent(col))
		}
	}
	if len(order) > 0 {
		b.WriteString(" ORDER BY " + strings.Join(order, ", "))
	}
	b.WriteString(" LIMIT " + strconv.Itoa(sel.Limit))
	return b.String(), args, nil
}

// interval reads "7 days" as 7 and MySQL's unit, DAY. The number is
// checked, so it is safe to write into the statement.
func interval(s string) (int, string, error) {
	f := strings.Fields(strings.ToLower(s))
	if len(f) != 2 {
		return 0, "", fmt.Errorf("%w: interval %q", driver.ErrBadFilter, s)
	}
	n, err := strconv.Atoi(f[0])
	if err != nil || n < 0 {
		return 0, "", fmt.Errorf("%w: interval %q", driver.ErrBadFilter, s)
	}
	switch unit := strings.TrimSuffix(f[1], "s"); unit {
	case "second", "minute", "hour", "day", "week", "month", "year":
		return n, strings.ToUpper(unit), nil
	}
	return 0, "", fmt.Errorf("%w: interval unit %q", driver.ErrBadFilter, f[1])
}
