package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// readVerbs are the statements a read-only query may be.
var readVerbs = map[string]bool{"SELECT": true, "WITH": true, "SHOW": true, "DESCRIBE": true, "DESC": true,
	"EXPLAIN": true, "TABLE": true, "VALUES": true}

// writesFile reports whether a statement writes a file on the server,
// which a read-only transaction does not stop.
func writesFile(query string) bool {
	u := strings.ToUpper(query)
	return strings.Contains(u, "OUTFILE") || strings.Contains(u, "DUMPFILE")
}

// SetReadOnly makes the session's later transactions read-only, or not.
// A statement outside a transaction is one too, so writes are refused
// with it on.
func (c *mysqlConn) SetReadOnly(ctx context.Context, on bool) error {
	mode := "READ WRITE"
	if on {
		mode = "READ ONLY"
	}
	return c.exec(ctx, "SET SESSION TRANSACTION "+mode)
}

// readOnly runs fn in a read-only transaction that is rolled back, with
// the session's later transactions read-only meanwhile.
func (c *mysqlConn) readOnly(ctx context.Context, fn func(ctx context.Context) error) (err error) {
	if c.InTransaction() {
		return driver.ErrInTransaction
	}
	if err := c.SetReadOnly(ctx, true); err != nil {
		return err
	}
	defer func() {
		if rerr := c.SetReadOnly(context.WithoutCancel(ctx), false); rerr != nil && err == nil {
			err = rerr
		}
	}()
	if err := c.exec(ctx, "START TRANSACTION READ ONLY"); err != nil {
		return err
	}
	defer c.exec(context.WithoutCancel(ctx), "ROLLBACK")
	return fn(ctx)
}

// QueryReadOnly runs one statement that only reads, in a read-only
// transaction that is rolled back, keeping at most maxRows rows.
func (c *mysqlConn) QueryReadOnly(ctx context.Context, query string, args []any, maxRows int, timeout time.Duration) (cols []driver.Column, rows [][]*string, truncated bool, err error) {
	if v := verb(query); !readVerbs[v] || writesFile(query) {
		return nil, nil, false, fmt.Errorf("only a statement that reads may run here, not %s", v)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err = c.readOnly(ctx, func(ctx context.Context) error {
		st, err := c.Query(ctx, query, args...)
		if err != nil {
			return err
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
		return st.Err()
	})
	return cols, rows, truncated, err
}

// Lookup reads rows matching sel, read-only, for pickers.
func (c *mysqlConn) Lookup(ctx context.Context, sel driver.Select) ([]driver.Column, [][]*string, error) {
	q, args, err := dialect{}.SelectRows(sel)
	if err != nil {
		return nil, nil, err
	}
	cols, rows, _, err := c.QueryReadOnly(ctx, q, args, max(sel.Limit, 1), 5*time.Second)
	return cols, rows, err
}

// guardSavepoint is the savepoint a guard takes inside the user's own
// transaction.
const guardSavepoint = "rida_guard"

// Guard begins a transaction for a write, or a savepoint inside the
// session's own transaction. A timeout stops the statement running when
// it passes.
func (c *mysqlConn) Guard(ctx context.Context, timeout time.Duration) (driver.Guarded, error) {
	if c.InTransaction() {
		if err := c.exec(ctx, "SAVEPOINT "+guardSavepoint); err != nil {
			return nil, err
		}
		return &guard{c: c}, nil
	}
	if err := c.exec(ctx, "START TRANSACTION"); err != nil {
		return nil, err
	}
	g := &guard{c: c, own: true}
	if timeout > 0 {
		g.timer = time.AfterFunc(timeout, c.kill)
	}
	return g, nil
}

type guard struct {
	c *mysqlConn
	// own is true for a transaction the guard began, false for a
	// savepoint in the user's.
	own   bool
	timer *time.Timer
	mu    sync.Mutex
	ended bool
}

func (g *guard) end() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ended {
		return false
	}
	g.ended = true
	if g.timer != nil {
		g.timer.Stop()
	}
	return true
}

func (g *guard) Commit(ctx context.Context) error {
	if !g.end() {
		return errors.New("the write already ended")
	}
	if !g.own {
		return g.c.exec(ctx, "RELEASE SAVEPOINT "+guardSavepoint)
	}
	return g.c.exec(ctx, "COMMIT")
}

func (g *guard) Rollback(ctx context.Context) error {
	if !g.end() {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	if !g.own {
		if err := g.c.exec(ctx, "ROLLBACK TO SAVEPOINT "+guardSavepoint); err != nil {
			return err
		}
		return g.c.exec(ctx, "RELEASE SAVEPOINT "+guardSavepoint)
	}
	return g.c.exec(ctx, "ROLLBACK")
}

// Routine describes a function or procedure: its arguments, what it
// returns and who it runs as. MySQL records neither what a routine uses
// nor how often it runs.
func (c *mysqlConn) Routine(ctx context.Context, o driver.Object) (driver.RoutineInfo, error) {
	info := driver.RoutineInfo{Args: []driver.RoutineArg{}, DependsOn: []driver.RoutineRef{}, UsedBy: []driver.RoutineRef{},
		Grants: []driver.Grant{}, StatsNote: "MySQL does not count how often a routine runs.",
		DependsNote: "MySQL does not record what a routine uses; read its source to see.",
		UsedByNote:  "MySQL does not record what calls a routine."}
	var returns sql.NullString
	var deterministic, security, definer string
	err := c.queryRow(ctx, `SELECT DTD_IDENTIFIER, IS_DETERMINISTIC, SECURITY_TYPE, DEFINER FROM information_schema.ROUTINES
		WHERE ROUTINE_SCHEMA = ? AND ROUTINE_NAME = ?`, []any{o.Schema, o.Name}, &returns, &deterministic, &security, &definer)
	if errors.Is(err, sql.ErrNoRows) {
		return info, fmt.Errorf("there is no routine %s.%s", o.Schema, o.Name)
	}
	if err != nil {
		return info, err
	}
	info.Returns, info.Security, info.Owner = returns.String, strings.ToLower(security), definer
	info.Volatility = "volatile"
	if deterministic == "YES" {
		info.Volatility = "immutable"
	}
	rows, err := c.queryRows(ctx, `SELECT COALESCE(PARAMETER_NAME, ''), DTD_IDENTIFIER, COALESCE(PARAMETER_MODE, 'IN')
		FROM information_schema.PARAMETERS WHERE SPECIFIC_SCHEMA = ? AND SPECIFIC_NAME = ? AND ORDINAL_POSITION > 0
		ORDER BY ORDINAL_POSITION`, o.Schema, o.Name)
	if err != nil {
		return info, err
	}
	defer rows.Close()
	for rows.Next() {
		var a driver.RoutineArg
		if err := rows.Scan(&a.Name, &a.Type, &a.Mode); err != nil {
			return info, err
		}
		a.Mode = strings.ToLower(a.Mode)
		info.Args = append(info.Args, a)
	}
	info.Callable = o.Kind == driver.KindFunction && !slices.ContainsFunc(info.Args, func(a driver.RoutineArg) bool { return a.Mode != "in" })
	return info, rows.Err()
}

// TryRoutine runs a function with the given arguments, read-only and
// rolled back.
func (c *mysqlConn) TryRoutine(ctx context.Context, o driver.Object, args []*string, maxRows int) (driver.TryResult, error) {
	info, err := c.Routine(ctx, o)
	if err != nil {
		return driver.TryResult{}, err
	}
	if !info.Callable {
		return driver.TryResult{}, driver.ErrNotCallable
	}
	if len(args) > len(info.Args) {
		return driver.TryResult{}, fmt.Errorf("%s takes %d arguments", o.Name, len(info.Args))
	}
	marks := make([]string, len(info.Args))
	vals := make([]any, len(info.Args))
	for i, a := range info.Args {
		marks[i] = dialect{}.Cast("?", a.Type)
		if i < len(args) && args[i] != nil {
			vals[i] = *args[i]
		}
	}
	q := "SELECT " + dialect{}.table(o.Schema, o.Name) + "(" + strings.Join(marks, ", ") + ") AS " + dialect{}.QuoteIdent(o.Name)
	start := time.Now()
	cols, rows, truncated, err := c.QueryReadOnly(ctx, q, vals, maxRows, 10*time.Second)
	if err != nil {
		return driver.TryResult{}, err
	}
	return driver.TryResult{Columns: cols, Rows: rows, Truncated: truncated, ElapsedMs: float64(time.Since(start).Microseconds()) / 1000}, nil
}

var (
	_ driver.GuardConn    = (*mysqlConn)(nil)
	_ driver.ReadOnlyConn = (*mysqlConn)(nil)
	_ driver.LookupConn   = (*mysqlConn)(nil)
)
