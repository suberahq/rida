package redis

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/suberahq/rida/internal/driver"
)

// dialect writes the grid's reads as BROWSE commands, Rida's own, which
// the connection runs by reading keys.
type dialect struct{}

// QuoteIdent quotes a name as redis-cli reads it.
func (dialect) QuoteIdent(name string) string { return quote(name) }

func (dialect) Placeholder(n int) string { return "$" + strconv.Itoa(n) }

// Cast: values are compared by what they read as, so need no type.
func (dialect) Cast(placeholder, _ string) string { return placeholder }

// quote writes s in double quotes, escaping what redis-cli would read.
func quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch ch := s[i]; ch {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteByte(ch)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if ch < 0x20 || ch == 0x7f {
				fmt.Fprintf(&b, `\x%02x`, ch)
			} else {
				b.WriteByte(ch)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

var browseOps = map[driver.FilterOp]string{
	driver.OpEq: "=", driver.OpNe: "<>", driver.OpLt: "<", driver.OpLe: "<=", driver.OpGt: ">", driver.OpGe: ">=",
	driver.OpContains: "CONTAINS", driver.OpInLast: "IN LAST",
}

// SelectRows reads a pattern's keys: BROWSE "customer:*" FIELDS …
// WHERE … SORT … LIMIT n, with filter values as $n arguments.
func (dialect) SelectRows(sel driver.Select) (string, []any, error) {
	if sel.Name == "" {
		return "", nil, fmt.Errorf("%w: no pattern", driver.ErrBadFilter)
	}
	var b strings.Builder
	b.WriteString("BROWSE " + quote(sel.Name))
	if len(sel.Columns) > 0 {
		b.WriteString(" FIELDS")
		for _, c := range sel.Columns {
			b.WriteString(" " + quote(c))
		}
	}
	var args []any
	for i, f := range sel.Filters {
		if f.Column == "" {
			return "", nil, fmt.Errorf("%w: a filter without a column", driver.ErrBadFilter)
		}
		switch {
		case i == 0:
			b.WriteString(" WHERE ")
		case f.Or:
			b.WriteString(" OR ")
		default:
			b.WriteString(" AND ")
		}
		b.WriteString(quote(f.Column))
		switch f.Op {
		case driver.OpIsNull:
			b.WriteString(" IS NULL")
			continue
		case driver.OpNotNull:
			b.WriteString(" IS NOT NULL")
			continue
		}
		op, ok := browseOps[f.Op]
		if !ok {
			return "", nil, fmt.Errorf("%w: %q", driver.ErrBadFilter, f.Op)
		}
		args = append(args, f.Value)
		b.WriteString(" " + op + " $" + strconv.Itoa(len(args)))
	}
	var keys []string
	seen := map[string]bool{}
	for _, k := range sel.Sort {
		if k.Column == "" {
			return "", nil, fmt.Errorf("%w: sort without a column", driver.ErrBadFilter)
		}
		if !seen[k.Column] {
			seen[k.Column] = true
			dir := ""
			if k.Desc {
				dir = " DESC"
			}
			keys = append(keys, quote(k.Column)+dir)
		}
	}
	for _, c := range sel.OrderBy {
		if !seen[c] {
			seen[c] = true
			keys = append(keys, quote(c))
		}
	}
	if len(keys) > 0 {
		b.WriteString(" SORT " + strings.Join(keys, " "))
	}
	if sel.Limit > 0 {
		b.WriteString(" LIMIT " + strconv.Itoa(sel.Limit))
	}
	return b.String(), args, nil
}
