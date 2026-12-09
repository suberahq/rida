package mssql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// SetReadOnly makes the session refuse statements that write, or allows
// them again. SQL Server has no read-only session, so Rida keeps it:
// with it on, a batch may only read, and runs in a transaction that is
// rolled back.
func (c *msConn) SetReadOnly(_ context.Context, on bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readOnly = on
	return nil
}

// QueryReadOnly runs one statement that only reads, in a transaction that
// is rolled back, keeping at most maxRows rows.
func (c *msConn) QueryReadOnly(ctx context.Context, query string, args []any, maxRows int, timeout time.Duration) (cols []driver.Column, rows [][]*string, truncated bool, err error) {
	if err := onlyReads(query); err != nil {
		return nil, nil, false, err
	}
	if c.InTransaction() {
		return nil, nil, false, driver.ErrInTransaction
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := c.exec(ctx, "BEGIN TRANSACTION"); err != nil {
		return nil, nil, false, err
	}
	st, err := c.query(ctx, query, args, true, false)
	if err != nil {
		_ = c.exec(context.WithoutCancel(ctx), "IF @@TRANCOUNT > 0 ROLLBACK TRANSACTION")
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
	st.Close()
	return cols, rows, truncated, st.Err()
}

// Lookup reads rows matching sel, read-only, for pickers.
func (c *msConn) Lookup(ctx context.Context, sel driver.Select) ([]driver.Column, [][]*string, error) {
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
func (c *msConn) Guard(ctx context.Context, timeout time.Duration) (driver.Guarded, error) {
	if c.InTransaction() {
		if err := c.exec(ctx, "SAVE TRANSACTION "+guardSavepoint); err != nil {
			return nil, err
		}
		return &guard{c: c}, nil
	}
	if err := c.exec(ctx, "BEGIN TRANSACTION"); err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.inTx = true
	c.mu.Unlock()
	g := &guard{c: c, own: true}
	if timeout > 0 {
		g.timer = time.AfterFunc(timeout, c.kill)
	}
	return g, nil
}

type guard struct {
	c *msConn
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
	defer g.c.follow(ctx)
	if !g.own {
		// A savepoint needs no release.
		return nil
	}
	// A statement that failed badly enough ends the transaction itself.
	var n int
	if err := g.c.queryRow(ctx, "SELECT XACT_STATE()", nil, &n); err != nil {
		return err
	}
	if n != 1 {
		_ = g.c.exec(context.WithoutCancel(ctx), "IF @@TRANCOUNT > 0 ROLLBACK TRANSACTION")
		return errors.New("the transaction ended on an error, so the write was rolled back")
	}
	return g.c.exec(ctx, "COMMIT TRANSACTION")
}

func (g *guard) Rollback(ctx context.Context) error {
	if !g.end() {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	defer g.c.follow(ctx)
	if !g.own {
		// A transaction that can no longer commit can only be rolled
		// back whole.
		return g.c.exec(ctx, "IF XACT_STATE() = 1 ROLLBACK TRANSACTION "+guardSavepoint+
			" ELSE IF XACT_STATE() = -1 ROLLBACK TRANSACTION")
	}
	return g.c.exec(ctx, "IF @@TRANCOUNT > 0 ROLLBACK TRANSACTION")
}

// Routine describes a function or procedure: its arguments, what it
// returns, who it runs as, what it uses and what uses it.
func (c *msConn) Routine(ctx context.Context, o driver.Object) (driver.RoutineInfo, error) {
	info := driver.RoutineInfo{Args: []driver.RoutineArg{}, DependsOn: []driver.RoutineRef{}, UsedBy: []driver.RoutineRef{}, Grants: []driver.Grant{},
		DependsNote: "SQL Server records the names a routine's source uses; one it builds at run time, in dynamic SQL, is missed.",
		UsedByNote:  "SQL Server records the views and routines whose source names this one; dynamic SQL and callers outside the database are missed."}
	name := dialect{}.table(o.Schema, o.Name)
	var typ, owner string
	var deterministic sql.NullInt64
	var executeAs sql.NullInt64
	err := c.queryRow(ctx, `SELECT RTRIM(o.type), ISNULL(USER_NAME(OBJECTPROPERTY(o.object_id, 'OwnerId')), ''),
			OBJECTPROPERTY(o.object_id, 'IsDeterministic'), m.execute_as_principal_id
		FROM sys.objects o LEFT JOIN sys.sql_modules m ON m.object_id = o.object_id WHERE o.object_id = OBJECT_ID(@p1)`,
		[]any{name}, &typ, &owner, &deterministic, &executeAs)
	if errors.Is(err, sql.ErrNoRows) {
		return info, fmt.Errorf("there is no routine %s.%s", o.Schema, o.Name)
	}
	if err != nil {
		return info, err
	}
	info.Owner = owner
	info.Security = "invoker"
	if executeAs.Valid {
		info.Security = "definer"
	}
	info.Volatility = "volatile"
	if deterministic.Int64 == 1 {
		info.Volatility = "immutable"
	}
	rows, err := c.queryRows(ctx, `SELECT p.parameter_id, p.name, TYPE_NAME(p.user_type_id), p.max_length, p.precision, p.scale, p.is_output, p.has_default_value
		FROM sys.parameters p WHERE p.object_id = OBJECT_ID(@p1) ORDER BY p.parameter_id`, name)
	if err != nil {
		return info, err
	}
	for rows.Next() {
		var id int
		var pname, ptype string
		var ml int16
		var prec, scale uint8
		var out, dflt bool
		if err := rows.Scan(&id, &pname, &ptype, &ml, &prec, &scale, &out, &dflt); err != nil {
			rows.Close()
			return info, err
		}
		t := colType(ptype, ml, prec, scale)
		if id == 0 {
			info.Returns = t
			continue
		}
		a := driver.RoutineArg{Name: pname, Type: t, Mode: "in", HasDefault: dflt}
		if out {
			a.Mode = "inout"
		}
		info.Args = append(info.Args, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return info, err
	}
	if typ == "IF" || typ == "TF" || typ == "FT" {
		info.Returns = "TABLE"
	}
	info.Callable = (typ == "FN" || typ == "IF" || typ == "TF") && !strings.Contains(strings.Join(argTypes(info.Args), ","), "table")

	// What it uses, and what uses it, as recorded.
	refs := func(q string, add func(driver.RoutineRef)) {
		rows, err := c.queryRows(ctx, q, name)
		if err != nil {
			return
		}
		defer rows.Close()
		for rows.Next() {
			var r driver.RoutineRef
			var kind string
			if rows.Scan(&r.Schema, &r.Name, &kind) == nil {
				r.Kind = kindWords(kind)
				add(r)
			}
		}
	}
	refs(`SELECT DISTINCT ISNULL(d.referenced_schema_name, OBJECT_SCHEMA_NAME(d.referenced_id)), d.referenced_entity_name, ISNULL(RTRIM(r.type), '')
		FROM sys.sql_expression_dependencies d LEFT JOIN sys.objects r ON r.object_id = d.referenced_id
		WHERE d.referencing_id = OBJECT_ID(@p1) AND d.referenced_class = 1 ORDER BY 1, 2`,
		func(r driver.RoutineRef) { info.DependsOn = append(info.DependsOn, r) })
	refs(`SELECT DISTINCT OBJECT_SCHEMA_NAME(d.referencing_id), OBJECT_NAME(d.referencing_id), RTRIM(r.type)
		FROM sys.sql_expression_dependencies d JOIN sys.objects r ON r.object_id = d.referencing_id
		WHERE d.referenced_id = OBJECT_ID(@p1) ORDER BY 1, 2`,
		func(r driver.RoutineRef) { info.UsedBy = append(info.UsedBy, r) })

	// Who may run it.
	grows, err := c.queryRows(ctx, `SELECT USER_NAME(p.grantee_principal_id), p.permission_name, USER_NAME(p.grantor_principal_id), p.state
		FROM sys.database_permissions p WHERE p.class = 1 AND p.major_id = OBJECT_ID(@p1) AND p.state IN ('G', 'W')
		ORDER BY 1, 2`, name)
	if err == nil {
		for grows.Next() {
			var g driver.Grant
			var state string
			if grows.Scan(&g.Grantee, &g.Privilege, &g.Grantor, &state) == nil {
				g.Grantable = state == "W"
				if strings.EqualFold(g.Grantee, "public") {
					g.Grantee = "PUBLIC"
				}
				info.Grants = append(info.Grants, g)
			}
		}
		grows.Close()
	}

	// How often it ran, while its plan was cached, when the user may see
	// the server's state.
	view := "sys.dm_exec_function_stats"
	if o.Kind == driver.KindProcedure {
		view = "sys.dm_exec_procedure_stats"
	}
	var calls, totalUs sql.NullInt64
	err = c.queryRow(ctx, `SELECT SUM(execution_count), SUM(total_elapsed_time) FROM `+view+
		` WHERE database_id = DB_ID() AND object_id = OBJECT_ID(@p1)`, []any{name}, &calls, &totalUs)
	switch {
	case err != nil:
		info.StatsNote = "Counting calls needs VIEW SERVER STATE."
	case !calls.Valid:
		info.StatsNote = "SQL Server counts calls while a routine's plan is cached; this one has none now."
	default:
		info.Stats = &driver.CallStats{Calls: calls.Int64, TotalMs: float64(totalUs.Int64) / 1000, SelfMs: float64(totalUs.Int64) / 1000}
	}
	return info, nil
}

func argTypes(args []driver.RoutineArg) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = strings.ToLower(a.Type)
	}
	return out
}

// kindWords names a sys.objects type as RoutineRef.Kind does.
func kindWords(t string) string {
	switch t {
	case "U":
		return "table"
	case "V":
		return "view"
	case "FN", "IF", "TF", "FS", "FT":
		return "function"
	case "P", "PC":
		return "procedure"
	case "TR":
		return "trigger"
	case "SO":
		return "sequence"
	case "SN":
		return "synonym"
	}
	return "table"
}

// TryRoutine runs a function with the given arguments, in a transaction
// that is rolled back.
func (c *msConn) TryRoutine(ctx context.Context, o driver.Object, args []*string, maxRows int) (driver.TryResult, error) {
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
	d := dialect{}
	marks := make([]string, len(info.Args))
	vals := make([]any, len(info.Args))
	for i, a := range info.Args {
		if i < len(args) && args[i] != nil {
			vals[i] = *args[i]
		}
		marks[i] = d.Cast(d.Placeholder(i+1), a.Type)
	}
	call := d.table(o.Schema, o.Name) + "(" + strings.Join(marks, ", ") + ")"
	q := "SELECT " + call + " AS " + d.QuoteIdent(o.Name)
	if info.Returns == "TABLE" {
		q = "SELECT * FROM " + call + " AS f"
	}
	start := time.Now()
	cols, rows, truncated, err := c.QueryReadOnly(ctx, q, vals, maxRows, 10*time.Second)
	if err != nil {
		return driver.TryResult{}, err
	}
	return driver.TryResult{Columns: cols, Rows: rows, Truncated: truncated, ElapsedMs: float64(time.Since(start).Microseconds()) / 1000}, nil
}

var (
	_ driver.GuardConn    = (*msConn)(nil)
	_ driver.ReadOnlyConn = (*msConn)(nil)
	_ driver.LookupConn   = (*msConn)(nil)
)
