// Package postgres is the PostgreSQL driver, built on pgx. It is the only
// package in the repository allowed to import pgx.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"

	"github.com/suberahq/rida/internal/driver"
)

// Name is the registry key of this driver.
const Name = "postgres"

const (
	connectTimeout = 10 * time.Second
	// deadlineDelay bounds how long a cancelled statement may keep the
	// connection busy. The cancel request normally ends it within
	// milliseconds; if the server does not answer, the socket is closed after
	// this delay and the connection is lost.
	deadlineDelay = 1500 * time.Millisecond
	// cleanupTimeout bounds the ROLLBACK or COMMIT that ends a cursor.
	cleanupTimeout = 5 * time.Second
)

func init() { driver.Register(pgDriver{}) }

type pgDriver struct{}

func (pgDriver) Name() string { return Name }

func (pgDriver) Capabilities() driver.Capabilities {
	return driver.Capabilities{
		Transactions:     true,
		Explain:          true,
		Schemas:          true,
		ServerCancel:     true,
		TransactionalDDL: true,
		ServerLog:        true,
		EditStructure:    true,
		EditRows:         true,
		Import:           true,
		Activity:         true,
		Catalog:          true,
		Health:           true,
		Backup:           true,
	}
}

func (pgDriver) Info() driver.Info {
	return driver.Info{
		Label:       "PostgreSQL",
		Order:       10,
		DefaultPort: 5432,
		DefaultUser: "postgres",
		URLSchemes:  []string{"postgres", "postgresql"},
		ColumnTypes: []string{"bigint", "integer", "smallint", "numeric", "numeric(12,2)", "real", "double precision",
			"boolean", "text", "varchar(255)", "uuid", "date", "timestamptz", "timestamp", "interval", "jsonb", "bytea",
			"text[]", "inet"},
		DefaultExamples: []string{"'pending'", "0", "now()"},
		StructureNote:   "PostgreSQL keeps columns in the order they were added, so new ones go last.",
		PasswordEnv:     "PGPASSWORD",
	}
}

func (pgDriver) Dialect() driver.Dialect { return dialect{} }

type dialect struct{}

func (dialect) QuoteIdent(name string) string { return pgx.Identifier{name}.Sanitize() }

func (dialect) Placeholder(n int) string { return "$" + strconv.Itoa(n) }

func (dialect) Cast(placeholder, typ string) string { return placeholder + "::" + typ }

func (dialect) SelectRows(sel driver.Select) (string, []any, error) {
	id := pgx.Identifier{sel.Name}
	if sel.Schema != "" {
		id = pgx.Identifier{sel.Schema, sel.Name}
	}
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
		b.WriteString(pgx.Identifier{col}.Sanitize())
	}
	b.WriteString(" FROM ")
	b.WriteString(id.Sanitize())

	// Groups of filters joined by OR; in parentheses only when there are
	// several.
	var groups [][]string
	for i, f := range sel.Filters {
		if f.Column == "" {
			return "", nil, fmt.Errorf("%w: no column", driver.ErrBadFilter)
		}
		col := pgx.Identifier{f.Column}.Sanitize()
		param := func() string {
			args = append(args, f.Value)
			return "$" + strconv.Itoa(len(args))
		}
		var cond string
		switch f.Op {
		case driver.OpEq, driver.OpNe, driver.OpLt, driver.OpLe, driver.OpGt, driver.OpGe:
			// The server reads the parameter as the column's type, so
			// numbers compare as numbers and indexes still apply.
			cond = col + " " + string(f.Op) + " " + param()
		case driver.OpContains:
			// strpos rather than ILIKE, so % and _ in the value are literal.
			cond = "strpos(lower(" + col + "::text), lower(" + param() + "::text)) > 0"
		case driver.OpIsNull:
			cond = col + " IS NULL"
		case driver.OpNotNull:
			cond = col + " IS NOT NULL"
		case driver.OpInLast:
			cond = col + " > now() - " + param() + "::interval"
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
		o := pgx.Identifier{k.Column}.Sanitize()
		if k.Desc {
			o += " DESC"
		}
		order = append(order, o)
	}
	for _, col := range sel.OrderBy {
		if !sorted[col] {
			sorted[col] = true
			order = append(order, pgx.Identifier{col}.Sanitize())
		}
	}
	if len(order) > 0 {
		b.WriteString(" ORDER BY " + strings.Join(order, ", "))
	}
	b.WriteString(" LIMIT ")
	b.WriteString(strconv.Itoa(sel.Limit))
	return b.String(), args, nil
}

func (pgDriver) Open(ctx context.Context, cfg driver.ConnConfig) (driver.Conn, error) {
	pcfg, err := connConfig(cfg)
	if err != nil {
		return nil, err
	}
	conn, err := pgx.ConnectConfig(ctx, pcfg)
	if err != nil {
		return nil, err
	}
	return &pgConn{conn: conn}, nil
}

// connConfig builds a pgx config without putting the password into a
// connection string, so it cannot leak through an error message.
func connConfig(cfg driver.ConnConfig) (*pgx.ConnConfig, error) {
	var b strings.Builder
	kv := func(k, v string) {
		if v == "" {
			return
		}
		b.WriteString(k)
		b.WriteString("='")
		b.WriteString(strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v))
		b.WriteString("' ")
	}
	kv("host", cfg.Host)
	if cfg.Port != 0 {
		kv("port", strconv.Itoa(cfg.Port))
	}
	kv("dbname", cfg.Database)
	kv("user", cfg.User)
	if _, ok := cfg.Options["sslmode"]; !ok && cfg.TLS != driver.TLSPrefer {
		kv("sslmode", sslmode(cfg.TLS))
	}
	for k, v := range map[string]string{"sslrootcert": cfg.CAFile, "sslcert": cfg.CertFile, "sslkey": cfg.KeyFile} {
		if _, ok := cfg.Options[k]; !ok && v != "" && cfg.TLS != driver.TLSOff {
			kv(k, driver.ExpandHome(v))
		}
	}
	for k, v := range cfg.Options {
		if k == "password" {
			continue
		}
		kv(k, v)
	}
	pcfg, err := pgx.ParseConfig(b.String())
	if err != nil {
		return nil, err
	}
	pcfg.Password = cfg.Password
	pcfg.ConnectTimeout = connectTimeout
	if t := cfg.Tunnel; t != nil {
		// The name is looked up from the tunnel's far end, where private
		// names resolve; cancel requests take the same way.
		pcfg.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
		pcfg.DialFunc = t.Dial
	}
	pcfg.RuntimeParams["application_name"] = "rida"
	// The default handler only closes the socket when a context is cancelled,
	// which leaves the statement running on the server. Send a cancel request
	// at once instead, and fall back to closing the socket if the server does
	// not respond.
	pcfg.BuildContextWatcherHandler = func(pc *pgconn.PgConn) ctxwatch.Handler {
		return &pgconn.CancelRequestContextWatcherHandler{
			Conn:               pc,
			CancelRequestDelay: 0,
			DeadlineDelay:      deadlineDelay,
		}
	}
	return pcfg, nil
}

type pgConn struct {
	conn *pgx.Conn
}

func (c *pgConn) ServerVersion() string {
	return c.conn.PgConn().ParameterStatus("server_version")
}

func (c *pgConn) ProcessID() uint32 { return c.conn.PgConn().PID() }

func (c *pgConn) Close(ctx context.Context) error { return c.conn.Close(ctx) }

func (c *pgConn) IsClosed() bool { return c.conn.IsClosed() }

// schemaFilter keeps objects in schemas the user may use, leaving out the
// catalogs. n is pg_namespace.
const schemaFilter = `
  n.nspname <> 'information_schema'
  AND n.nspname NOT LIKE 'pg\_%'
  AND pg_catalog.has_schema_privilege(n.oid, 'USAGE')`

// relationsSQL lists tables, views and materialized views. Partitions are
// left out: their parent stands for them. reltuples is -1 for a table that
// was never analyzed (PostgreSQL 14+).
const relationsSQL = `
SELECT n.nspname, c.relname, c.relkind::text, c.reltuples::float8, c.oid::text
FROM pg_catalog.pg_class c
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p', 'v', 'm')
  AND NOT c.relispartition
  AND` + schemaFilter

// routinesSQL lists functions and procedures, leaving out aggregates,
// window functions and anything installed by an extension.
const routinesSQL = `
SELECT n.nspname, p.proname, p.prokind::text,
       pg_catalog.oidvectortypes(p.proargtypes), l.lanname, p.oid::text
FROM pg_catalog.pg_proc p
JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
JOIN pg_catalog.pg_language l ON l.oid = p.prolang
WHERE p.prokind IN ('f', 'p')
  AND NOT EXISTS (
    SELECT 1 FROM pg_catalog.pg_depend d
    WHERE d.classid = 'pg_catalog.pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e')
  AND` + schemaFilter

func (c *pgConn) Objects(ctx context.Context) ([]driver.Object, error) {
	objs := []driver.Object{}
	rows, err := c.conn.Query(ctx, relationsSQL)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var (
			o         driver.Object
			relkind   string
			reltuples float64
		)
		if err := rows.Scan(&o.Schema, &o.Name, &relkind, &reltuples, &o.Ref); err != nil {
			rows.Close()
			return nil, err
		}
		o.Kind, o.RowEstimate = objectKind(relkind), -1
		if o.Kind == driver.KindTable && reltuples >= 0 {
			o.RowEstimate = int64(reltuples)
		}
		objs = append(objs, o)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = c.conn.Query(ctx, routinesSQL)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var (
			o       driver.Object
			prokind string
		)
		if err := rows.Scan(&o.Schema, &o.Name, &prokind, &o.Signature, &o.Language, &o.Ref); err != nil {
			rows.Close()
			return nil, err
		}
		o.Kind, o.RowEstimate = driver.KindFunction, -1
		if prokind == "p" {
			o.Kind = driver.KindProcedure
		}
		objs = append(objs, o)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Byte order, as PostgreSQL sorts the name type; overloads by signature.
	sort.SliceStable(objs, func(i, j int) bool {
		a, b := objs[i], objs[j]
		if a.Schema != b.Schema {
			return a.Schema < b.Schema
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Signature < b.Signature
	})
	return objs, nil
}

// columnsSQL describes a relation's columns. Types are the short catalog
// name (int8, timestamptz) unless they carry a modifier or are arrays, where
// format_type is clearer: numeric(12,2), integer[]. A foreign key's columns
// pair up with the referenced columns by position, so composite keys work.
const columnsSQL = `
SELECT a.attname,
       CASE WHEN t.typcategory = 'A' OR a.atttypmod <> -1
            THEN pg_catalog.format_type(a.atttypid, a.atttypmod) ELSE t.typname END,
       a.attnotnull,
       EXISTS (SELECT 1 FROM pg_catalog.pg_constraint p
               WHERE p.conrelid = a.attrelid AND p.contype = 'p' AND a.attnum = ANY (p.conkey)),
       fk.nspname, fk.relname, fk.attname
FROM pg_catalog.pg_attribute a
JOIN pg_catalog.pg_type t ON t.oid = a.atttypid
LEFT JOIN LATERAL (
  SELECT rn.nspname, rc.relname, ra.attname
  FROM pg_catalog.pg_constraint c
  CROSS JOIN LATERAL unnest(c.conkey, c.confkey) AS k(col, refcol)
  JOIN pg_catalog.pg_class rc ON rc.oid = c.confrelid
  JOIN pg_catalog.pg_namespace rn ON rn.oid = rc.relnamespace
  JOIN pg_catalog.pg_attribute ra ON ra.attrelid = c.confrelid AND ra.attnum = k.refcol
  WHERE c.conrelid = a.attrelid AND c.contype = 'f' AND k.col = a.attnum
  ORDER BY c.conname
  LIMIT 1
) fk ON true
WHERE a.attrelid = $1::oid AND a.attnum > 0 AND NOT a.attisdropped
ORDER BY a.attnum`

func (c *pgConn) Columns(ctx context.Context, o driver.Object) ([]driver.TableColumn, error) {
	if o.Kind.IsRoutine() {
		return nil, driver.ErrNoColumns
	}
	oid, err := strconv.ParseUint(o.Ref, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("postgres: bad table reference %q", o.Ref)
	}
	rows, err := c.conn.Query(ctx, columnsSQL, uint32(oid))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := []driver.TableColumn{}
	for rows.Next() {
		var (
			col                 driver.TableColumn
			refSchema, refTable *string
			refColumn           *string
		)
		if err := rows.Scan(&col.Name, &col.Type, &col.NotNull, &col.PrimaryKey, &refSchema, &refTable, &refColumn); err != nil {
			return nil, err
		}
		if refTable != nil {
			col.References = &driver.ColumnRef{Schema: *refSchema, Table: *refTable, Column: *refColumn}
		}
		cols = append(cols, col)
	}
	// A table may have no columns, so an empty list is not an error.
	return cols, rows.Err()
}

// referencesSQL lists foreign keys pointing at a table. Keys on a
// partitioned table are copied to each partition (conparentid <> 0); only
// the original is listed.
const referencesSQL = `
SELECT n.nspname, c.relname, con.conname,
       ARRAY(SELECT a.attname::text FROM unnest(con.conkey) WITH ORDINALITY AS k(attnum, i)
             JOIN pg_catalog.pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = k.attnum ORDER BY k.i),
       ARRAY(SELECT a.attname::text FROM unnest(con.confkey) WITH ORDINALITY AS k(attnum, i)
             JOIN pg_catalog.pg_attribute a ON a.attrelid = con.confrelid AND a.attnum = k.attnum ORDER BY k.i)
FROM pg_catalog.pg_constraint con
JOIN pg_catalog.pg_class c ON c.oid = con.conrelid
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE con.contype = 'f' AND con.confrelid = $1::oid AND con.conparentid = 0
ORDER BY n.nspname, c.relname, con.conname`

func (c *pgConn) References(ctx context.Context, o driver.Object) ([]driver.Reference, error) {
	if o.Kind.IsRoutine() {
		return nil, driver.ErrNoColumns
	}
	oid, err := strconv.ParseUint(o.Ref, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("postgres: bad table reference %q", o.Ref)
	}
	rows, err := c.conn.Query(ctx, referencesSQL, uint32(oid))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	refs := []driver.Reference{}
	for rows.Next() {
		var r driver.Reference
		if err := rows.Scan(&r.Schema, &r.Table, &r.Name, &r.Columns, &r.RefColumns); err != nil {
			return nil, err
		}
		refs = append(refs, r)
	}
	return refs, rows.Err()
}

// countTimeout bounds each count: a foreign key column without an index
// means a full scan, and a count is a convenience, not worth waiting for.
const countTimeout = "1s"

func (c *pgConn) CountRows(ctx context.Context, sels []driver.Select, max int64) ([]int64, error) {
	if c.conn.PgConn().TxStatus() != 'I' {
		return nil, driver.ErrInTransaction
	}
	out := make([]int64, len(sels))
	for i, sel := range sels {
		sel.OrderBy, sel.Sort, sel.Columns = nil, nil, nil
		sel.Limit = int(max) + 1
		inner, args, err := dialect{}.SelectRows(sel)
		if err != nil {
			return nil, err
		}
		n, err := c.countIn(ctx, "SELECT count(*) FROM ("+inner+") AS s", args)
		if err != nil {
			if ctx.Err() != nil || c.conn.IsClosed() {
				return nil, err
			}
			n = -1 // timed out, no privilege, a bad value: no count
		}
		out[i] = n
	}
	return out, nil
}

// countIn runs one count in its own read-only transaction with a time limit.
func (c *pgConn) countIn(ctx context.Context, sql string, args []any) (n int64, err error) {
	if _, err := c.conn.Exec(ctx, "BEGIN READ ONLY", pgx.QueryExecModeSimpleProtocol); err != nil {
		return 0, err
	}
	defer func() {
		if _, rbErr := c.conn.Exec(context.WithoutCancel(ctx), "ROLLBACK", pgx.QueryExecModeSimpleProtocol); rbErr != nil && err == nil {
			err = rbErr
		}
	}()
	if _, err := c.conn.Exec(ctx, "SET LOCAL statement_timeout = '"+countTimeout+"'", pgx.QueryExecModeSimpleProtocol); err != nil {
		return 0, err
	}
	err = c.conn.QueryRow(ctx, sql, args...).Scan(&n)
	return n, err
}

// Definition returns CREATE OR REPLACE for a function or procedure.
func (c *pgConn) Definition(ctx context.Context, o driver.Object) (string, error) {
	if !o.Kind.IsRoutine() {
		return "", driver.ErrNoDefinition
	}
	oid, err := strconv.ParseUint(o.Ref, 10, 32)
	if err != nil {
		return "", fmt.Errorf("postgres: bad function reference %q", o.Ref)
	}
	var def *string
	err = c.conn.QueryRow(ctx, `SELECT pg_catalog.pg_get_functiondef($1::oid)`, uint32(oid)).Scan(&def)
	if err != nil {
		return "", err
	}
	if def == nil {
		return "", fmt.Errorf("postgres: %s.%s no longer exists", o.Schema, o.Name)
	}
	return *def, nil
}

func objectKind(relkind string) driver.ObjectKind {
	switch relkind {
	case "v":
		return driver.KindView
	case "m":
		return driver.KindMaterializedView
	}
	return driver.KindTable
}

// cursorName is fixed: a Conn runs one statement at a time.
const cursorName = "rida_cursor"

var textResults = pgx.QueryResultFormats{pgx.TextFormatCode}

// Query streams sql through a server-side cursor when it can, so the server
// sends rows in batches as the caller reads them. Statements that cannot be
// declared as a cursor (writes, DDL, several statements, utility commands)
// run directly instead.
func (c *pgConn) Query(ctx context.Context, sql string, args ...any) (driver.RowStream, error) {
	sql = trimStatement(sql)
	// Only wrap the statement in our own transaction when the session is idle.
	// Inside a transaction the user opened, a failed DECLARE would abort their
	// transaction, so stream directly instead.
	if len(args) == 0 && c.conn.PgConn().TxStatus() == 'I' {
		s, err := c.openCursor(ctx, sql)
		if err == nil {
			return s, nil
		}
		if ctx.Err() != nil || c.conn.IsClosed() {
			return nil, err
		}
		// DECLARE rejected the statement; nothing ran. Run it directly.
	}
	return c.direct(ctx, sql, args)
}

func (c *pgConn) openCursor(ctx context.Context, sql string) (*cursorStream, error) {
	if _, err := c.conn.Exec(ctx, "BEGIN", pgx.QueryExecModeSimpleProtocol); err != nil {
		return nil, err
	}
	s := &cursorStream{conn: c.conn, ctx: ctx, batch: firstBatch}
	// The extended protocol refuses several statements in one string, so
	// "SELECT 1; DELETE ..." fails here and runs directly, as typed.
	if _, err := c.conn.Exec(ctx, "DECLARE "+cursorName+" NO SCROLL CURSOR FOR "+sql, pgx.QueryExecModeExec); err != nil {
		s.finish(false)
		return nil, err
	}
	if err := s.fetch(); err != nil {
		s.finish(false)
		return nil, err
	}
	return s, nil
}

func (c *pgConn) direct(ctx context.Context, sql string, args []any) (driver.RowStream, error) {
	var rows pgx.Rows
	var err error
	if len(args) == 0 {
		// The simple protocol accepts several statements and utility commands.
		rows, err = c.conn.Query(ctx, sql, pgx.QueryExecModeSimpleProtocol)
	} else {
		rows, err = c.conn.Query(ctx, sql, append([]any{textResults}, args...)...)
	}
	if err != nil {
		return nil, err
	}
	s := &directStream{rows: rows, cols: columns(c.conn, rows.FieldDescriptions())}
	return s, nil
}

// trimStatement removes trailing whitespace and semicolons, which DECLARE
// does not accept after the query.
// ErrorPosition is where in the statement PostgreSQL found the error, as a
// 1-based character offset, or 0 when it said none.
func (pgDriver) ErrorPosition(err error) int {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return int(pe.Position)
	}
	return 0
}

func trimStatement(sql string) string {
	return strings.TrimRight(sql, " \t\r\n;")
}

func columns(conn *pgx.Conn, fds []pgconn.FieldDescription) []driver.Column {
	cols := make([]driver.Column, len(fds))
	for i, fd := range fds {
		typ := strconv.FormatUint(uint64(fd.DataTypeOID), 10)
		if t, ok := conn.TypeMap().TypeForOID(fd.DataTypeOID); ok {
			typ = t.Name
		}
		cols[i] = driver.Column{Name: fd.Name, Type: typ}
	}
	return cols
}

// Batch sizes for FETCH. The first batch is small so the first rows reach
// the screen quickly; later batches are larger to cut round trips.
const (
	firstBatch = 200
	nextBatch  = 2000
	maxBatch   = 10000
)

// cursorStream reads a server-side cursor in batches. It owns the
// transaction it was declared in and ends it when the stream ends.
type cursorStream struct {
	conn  *pgx.Conn
	ctx   context.Context
	cols  []driver.Column
	rows  pgx.Rows
	batch int // size of the FETCH in flight
	got   int // rows read from the FETCH in flight
	total int64
	err   error
	done  bool
}

func (s *cursorStream) fetch() error {
	rows, err := s.conn.Query(s.ctx,
		"FETCH FORWARD "+strconv.Itoa(s.batch)+" FROM "+cursorName,
		pgx.QueryExecModeExec, textResults)
	if err != nil {
		return err
	}
	s.rows, s.got = rows, 0
	if s.cols == nil {
		s.cols = columns(s.conn, rows.FieldDescriptions())
	}
	return nil
}

func (s *cursorStream) Columns() []driver.Column { return s.cols }

func (s *cursorStream) Next() bool {
	for !s.done {
		if s.rows.Next() {
			s.got++
			s.total++
			return true
		}
		s.rows.Close()
		if err := s.rows.Err(); err != nil {
			s.err = err
			s.finish(false)
			return false
		}
		if s.got < s.batch {
			s.finish(true)
			return false
		}
		s.batch = min(s.batch*2, maxBatch)
		if s.batch < nextBatch {
			s.batch = nextBatch
		}
		if err := s.fetch(); err != nil {
			s.err = err
			s.finish(false)
			return false
		}
	}
	return false
}

func (s *cursorStream) Row() [][]byte { return s.rows.RawValues() }

func (s *cursorStream) Err() error { return s.err }

func (s *cursorStream) Result() driver.Result {
	return driver.Result{Tag: "SELECT " + strconv.FormatInt(s.total, 10), RowsAffected: s.total}
}

func (s *cursorStream) Close() error {
	if !s.done {
		s.finish(false)
	}
	return nil
}

// finish ends the cursor's transaction: COMMIT when every row was read, so a
// query with side effects behaves as if it ran directly, ROLLBACK otherwise.
// It runs on a fresh context because the stream's may be cancelled.
func (s *cursorStream) finish(complete bool) {
	s.done = true
	if s.rows != nil {
		s.rows.Close()
	}
	if s.conn.IsClosed() {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), cleanupTimeout)
	defer cancel()
	stmt := "ROLLBACK"
	if complete {
		stmt = "COMMIT"
	}
	if _, err := s.conn.Exec(ctx, stmt, pgx.QueryExecModeSimpleProtocol); err != nil && s.err == nil && complete {
		s.err = err
	}
}

// directStream wraps a query that runs without a cursor.
type directStream struct {
	rows pgx.Rows
	cols []driver.Column
	err  error
	done bool
	tag  pgconn.CommandTag
}

func (s *directStream) Columns() []driver.Column { return s.cols }

func (s *directStream) Next() bool {
	if s.done {
		return false
	}
	if s.rows.Next() {
		return true
	}
	s.end()
	return false
}

func (s *directStream) end() {
	s.done = true
	s.rows.Close()
	s.err = s.rows.Err()
	s.tag = s.rows.CommandTag()
}

func (s *directStream) Row() [][]byte { return s.rows.RawValues() }

func (s *directStream) Err() error { return s.err }

func (s *directStream) Result() driver.Result {
	r := driver.Result{Tag: s.tag.String(), RowsAffected: -1}
	if s.tag.Insert() || s.tag.Update() || s.tag.Delete() || s.tag.Select() || strings.HasPrefix(s.tag.String(), "MERGE") {
		r.RowsAffected = s.tag.RowsAffected()
	}
	return r
}

func (s *directStream) Close() error {
	if !s.done {
		s.end()
	}
	return nil
}
