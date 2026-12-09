package clickhouse

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// readVerbs are the statements a read-only query may be.
var readVerbs = map[string]bool{"SELECT": true, "WITH": true, "SHOW": true, "DESCRIBE": true, "DESC": true,
	"EXPLAIN": true, "EXISTS": true}

// QueryReadOnly runs one statement that only reads, with the server's
// readonly setting, which no statement can turn off, and a time limit
// the server keeps too.
func (c *chConn) QueryReadOnly(ctx context.Context, query string, args []any, maxRows int, timeout time.Duration) (cols []driver.Column, rows [][]*string, truncated bool, err error) {
	if v := verb(query); !readVerbs[v] {
		return nil, nil, false, fmt.Errorf("only a statement that reads may run here, not %s", v)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	settings := url.Values{"max_execution_time": {strconv.Itoa(max(1, int(math.Ceil(timeout.Seconds()))))}}
	st, err := c.query(ctx, query, settings, true, args...)
	if err != nil {
		return nil, nil, false, err
	}
	defer st.Close()
	cols = st.Columns()
	for st.Next() {
		if len(rows) == maxRows {
			truncated = true
			break
		}
		row := make([]*string, len(cols))
		for i, v := range st.Row() {
			if v != nil {
				s := string(v)
				row[i] = &s
			}
		}
		rows = append(rows, row)
	}
	return cols, rows, truncated, st.Err()
}

// Lookup reads rows matching sel, read-only, for pickers.
func (c *chConn) Lookup(ctx context.Context, sel driver.Select) ([]driver.Column, [][]*string, error) {
	q, args, err := dialect{}.SelectRows(sel)
	if err != nil {
		return nil, nil, err
	}
	cols, rows, _, err := c.QueryReadOnly(ctx, q, args, max(sel.Limit, 1), 5*time.Second)
	return cols, rows, err
}

// Routine describes a user-defined function: a lambda whose arguments
// take any type. ClickHouse records neither what it uses nor its calls.
func (c *chConn) Routine(ctx context.Context, o driver.Object) (driver.RoutineInfo, error) {
	info := driver.RoutineInfo{Args: []driver.RoutineArg{}, DependsOn: []driver.RoutineRef{}, UsedBy: []driver.RoutineRef{},
		Grants: []driver.Grant{}, Volatility: "volatile", Security: "invoker",
		StatsNote:   "ClickHouse does not count how often a function runs.",
		DependsNote: "ClickHouse does not record what a function uses; read its source to see.",
		UsedByNote:  "ClickHouse does not record what calls a function."}
	if o.Kind != driver.KindFunction {
		return info, fmt.Errorf("there is no function %s", o.Name)
	}
	f, err := c.function(ctx, o.Name)
	if err != nil {
		return info, err
	}
	for _, a := range f.args {
		info.Args = append(info.Args, driver.RoutineArg{Name: a, Mode: "in"})
	}
	info.Callable = true
	return info, nil
}

// TryRoutine runs a function with the given arguments, read-only. Its
// arguments have no types, so one that reads as a number is sent as one.
func (c *chConn) TryRoutine(ctx context.Context, o driver.Object, args []*string, maxRows int) (driver.TryResult, error) {
	info, err := c.Routine(ctx, o)
	if err != nil {
		return driver.TryResult{}, err
	}
	if len(args) > len(info.Args) {
		return driver.TryResult{}, fmt.Errorf("%s takes %d arguments", o.Name, len(info.Args))
	}
	marks := make([]string, len(info.Args))
	vals := make([]any, len(info.Args))
	for i := range info.Args {
		marks[i] = "?"
		if i < len(args) && args[i] != nil {
			vals[i] = guess(*args[i])
		}
	}
	d := dialect{}
	q := "SELECT " + d.QuoteIdent(o.Name) + "(" + strings.Join(marks, ", ") + ") AS " + d.QuoteIdent(o.Name)
	start := time.Now()
	cols, rows, truncated, err := c.QueryReadOnly(ctx, q, vals, maxRows, 10*time.Second)
	if err != nil {
		return driver.TryResult{}, err
	}
	return driver.TryResult{Columns: cols, Rows: rows, Truncated: truncated, ElapsedMs: float64(time.Since(start).Microseconds()) / 1000}, nil
}

// guess is a typed argument's value: a number when it reads as one.
func guess(s string) any {
	t := strings.TrimSpace(s)
	if n, err := strconv.ParseInt(t, 10, 64); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(t, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		return f
	}
	return s
}

var (
	_ driver.ReadOnlyConn = (*chConn)(nil)
	_ driver.LookupConn   = (*chConn)(nil)
)
