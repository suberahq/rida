// Package sqlite is the SQLite driver: a database that is one file on this
// computer, opened through modernc.org/sqlite, which needs no C compiler.
//
// The connection's Database is the file's path; ~ is the home folder. The
// file must exist: Rida opens databases, it does not make empty ones by
// mistake. Objects are in the schema "main", as SQLite names the file.
package sqlite

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/suberahq/rida/internal/driver"
	_ "modernc.org/sqlite"
)

func init() { driver.Register(sqliteDriver{}) }

// Main is the schema every object is in.
const Main = "main"

var (
	// busyTimeout is how long a statement waits for another process's
	// lock on the file before failing.
	busyTimeout = 5 * time.Second
	// countTimeout bounds each row count.
	countTimeout = 2 * time.Second
)

type sqliteDriver struct{}

func (sqliteDriver) Name() string { return "sqlite" }

func (sqliteDriver) Capabilities() driver.Capabilities {
	return driver.Capabilities{
		Transactions:     true,
		ServerCancel:     true,
		TransactionalDDL: true,
		EditRows:         true,
		Explain:          true,
		EditStructure:    true,
		File:             true,
		Import:           true,
		Health:           true,
		Backup:           true,
		Copy:             true,
	}
}

func (sqliteDriver) Info() driver.Info {
	return driver.Info{
		Label:           "SQLite",
		Order:           30,
		CopyExt:         ".db",
		BackupNote:      "SQLite copies the file itself while people keep reading and writing; a page written meanwhile starts the copy again, so it is consistent.",
		ColumnTypes:     []string{"INTEGER", "REAL", "TEXT", "BLOB", "ANY", "NUMERIC", "DATE", "DATETIME", "BOOLEAN", "VARCHAR(255)"},
		DefaultExamples: []string{"'pending'", "0", "CURRENT_TIMESTAMP"},
		StructureNote:   "SQLite changes a type, a default or NULL only by making the table again, which Rida does in one transaction; new columns go last.",
	}
}

func (sqliteDriver) Dialect() driver.Dialect { return dialect{} }

// Path is the file a connection's Database names, with ~ expanded.
func Path(database string) (string, error) {
	p := strings.TrimSpace(database)
	if p == "" {
		return "", errors.New("choose the database file")
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(home, strings.TrimPrefix(p[1:], "/"))
	}
	return filepath.Abs(p)
}

func (sqliteDriver) Open(ctx context.Context, cfg driver.ConnConfig) (driver.Conn, error) {
	path, err := Path(cfg.Database)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("there is no file at %s", path)
		}
		return nil, err
	}
	if st.IsDir() {
		return nil, fmt.Errorf("%s is a folder, not a database file", path)
	}
	mode := "rw"
	if cfg.Options["mode"] == "ro" {
		mode = "ro"
	}
	q := url.Values{}
	q.Set("mode", mode)
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyTimeout.Milliseconds()))
	q.Add("_pragma", "foreign_keys(1)")
	q.Set("_time_format", "sqlite")
	dsn := (&url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection, so a transaction the user opens holds across their
	// statements.
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	c := &sqliteConn{db: db, conn: conn, path: path}
	// The header is read lazily; read it now, so a file that is not a
	// database fails here rather than on the first query.
	fail := func(err error) (driver.Conn, error) {
		_ = c.Close(ctx)
		if strings.Contains(err.Error(), "not a database") {
			return nil, fmt.Errorf("%s is not an SQLite database", filepath.Base(path))
		}
		return nil, err
	}
	if err := conn.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&c.version); err != nil {
		return fail(err)
	}
	if _, err := conn.ExecContext(ctx, "SELECT count(*) FROM sqlite_schema"); err != nil {
		return fail(err)
	}
	return c, nil
}

type sqliteConn struct {
	db      *sql.DB
	conn    *sql.Conn
	path    string
	version string
	closed  bool
}

func (c *sqliteConn) ServerVersion() string { return c.version }

// ProcessID is 0: SQLite runs in this process.
func (c *sqliteConn) ProcessID() uint32 { return 0 }

func (c *sqliteConn) IsClosed() bool { return c.closed }

func (c *sqliteConn) Close(context.Context) error {
	if c.closed {
		return nil
	}
	c.closed = true
	_ = c.conn.Close()
	return c.db.Close()
}

// InTransaction reports whether a transaction is open. SQLite refuses
// BEGIN inside one, and a deferred BEGIN takes no lock, so trying it
// tells without side effects.
func (c *sqliteConn) InTransaction() bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := c.conn.ExecContext(ctx, "BEGIN DEFERRED"); err != nil {
		return strings.Contains(err.Error(), "within a transaction")
	}
	_, _ = c.conn.ExecContext(ctx, "ROLLBACK")
	return false
}

// Query runs one statement. Rows come back as text; a statement without
// rows reports what it changed.
func (c *sqliteConn) Query(ctx context.Context, query string, args ...any) (driver.RowStream, error) {
	rows, err := c.conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	cts, err := rows.ColumnTypes()
	if err != nil {
		_ = rows.Close()
		return nil, err
	}
	s := &rowStream{c: c, ctx: ctx, rows: rows, verb: verb(query)}
	for _, ct := range cts {
		s.cols = append(s.cols, driver.Column{Name: ct.Name(), Type: strings.ToLower(ct.DatabaseTypeName())})
	}
	s.vals = make([]any, len(cts))
	s.ptrs = make([]any, len(cts))
	for i := range s.vals {
		s.ptrs[i] = &s.vals[i]
	}
	s.row = make([][]byte, len(cts))
	return s, nil
}

type rowStream struct {
	c    *sqliteConn
	ctx  context.Context
	rows *sql.Rows
	cols []driver.Column
	vals []any
	ptrs []any
	row  [][]byte
	verb string
	err  error
	res  driver.Result
	done bool
}

func (s *rowStream) Columns() []driver.Column { return s.cols }

func (s *rowStream) Next() bool {
	if s.done {
		return false
	}
	if !s.rows.Next() {
		s.finish()
		return false
	}
	if err := s.rows.Scan(s.ptrs...); err != nil {
		s.err = err
		s.finish()
		return false
	}
	for i, v := range s.vals {
		s.row[i] = text(v, s.cols[i].Type)
	}
	return true
}

// finish closes the rows and reads what the statement changed.
func (s *rowStream) finish() {
	if s.done {
		return
	}
	s.done = true
	if err := s.rows.Err(); err != nil && s.err == nil {
		s.err = err
	}
	if err := s.rows.Close(); err != nil && s.err == nil {
		s.err = err
	}
	s.res = driver.Result{Tag: s.verb, RowsAffected: -1}
	if s.err != nil {
		return
	}
	switch s.verb {
	case "INSERT", "UPDATE", "DELETE", "REPLACE":
		var n int64
		if err := s.c.conn.QueryRowContext(context.WithoutCancel(s.ctx), "SELECT changes()").Scan(&n); err == nil {
			s.res = driver.Result{Tag: s.verb + " " + strconv.FormatInt(n, 10), RowsAffected: n}
		}
	case "SELECT", "WITH", "VALUES", "PRAGMA":
	}
}

func (s *rowStream) Row() [][]byte         { return s.row }
func (s *rowStream) Err() error            { return s.err }
func (s *rowStream) Result() driver.Result { return s.res }
func (s *rowStream) Close() error {
	s.finish()
	return nil
}

// verb is the statement's first word, upper case, for its result tag.
func verb(query string) string {
	q := strings.TrimSpace(stripComments(query))
	end := strings.IndexFunc(q, func(r rune) bool { return !(r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') })
	if end < 0 {
		end = len(q)
	}
	return strings.ToUpper(q[:end])
}

// stripComments drops leading comments, which come before the verb.
func stripComments(q string) string {
	for {
		q = strings.TrimSpace(q)
		switch {
		case strings.HasPrefix(q, "--"):
			i := strings.IndexByte(q, '\n')
			if i < 0 {
				return ""
			}
			q = q[i+1:]
		case strings.HasPrefix(q, "/*"):
			i := strings.Index(q, "*/")
			if i < 0 {
				return ""
			}
			q = q[i+2:]
		default:
			return q
		}
	}
}

// text is a value as display text; nil is NULL. Blobs that are not text
// are hex with a \x in front, as PostgreSQL shows bytea. Dates the driver
// read as times are written back in SQLite's own form.
func text(v any, typ string) []byte {
	switch x := v.(type) {
	case nil:
		return nil
	case int64:
		return strconv.AppendInt(nil, x, 10)
	case float64:
		return strconv.AppendFloat(nil, x, 'g', -1, 64)
	case bool:
		if x {
			return []byte("1")
		}
		return []byte("0")
	case string:
		return []byte(x)
	case []byte:
		if utf8.Valid(x) && !containsNUL(x) {
			return append([]byte{}, x...)
		}
		return append([]byte(`\x`), hex.EncodeToString(x)...)
	case time.Time:
		return []byte(timeText(x, typ))
	}
	return fmt.Append(nil, v)
}

func containsNUL(b []byte) bool {
	for _, c := range b {
		if c == 0 {
			return true
		}
	}
	return false
}

// timeText writes t as SQLite's date functions do: a date alone for a
// DATE column at midnight, else the date and time, with fractions and a
// zone only when there are any.
func timeText(t time.Time, typ string) string {
	if typ == "date" && t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 && t.Nanosecond() == 0 {
		return t.Format("2006-01-02")
	}
	s := t.Format("2006-01-02 15:04:05.999999999")
	if _, off := t.Zone(); off != 0 {
		s += t.Format("-07:00")
	}
	return s
}

// ServerLog: SQLite keeps no log.
func (c *sqliteConn) ServerLog(context.Context, driver.LogCursor, int64) (driver.LogChunk, error) {
	return driver.LogChunk{}, errors.ErrUnsupported
}

// SQLite has no stored functions or procedures.

func (c *sqliteConn) Definition(context.Context, driver.Object) (string, error) {
	return "", driver.ErrNoDefinition
}

func (c *sqliteConn) Routine(context.Context, driver.Object) (driver.RoutineInfo, error) {
	return driver.RoutineInfo{}, driver.ErrNotCallable
}

func (c *sqliteConn) TryRoutine(context.Context, driver.Object, []*string, int) (driver.TryResult, error) {
	return driver.TryResult{}, driver.ErrNotCallable
}

// CountRows counts each select's rows up to max+1, each with a short time
// limit; a count that runs out or fails is -1.
func (c *sqliteConn) CountRows(ctx context.Context, sels []driver.Select, max int64) ([]int64, error) {
	out := make([]int64, len(sels))
	for i, sel := range sels {
		sel.OrderBy, sel.Sort, sel.Columns = nil, nil, nil
		sel.Limit = int(max) + 1
		inner, args, err := dialect{}.SelectRows(sel)
		if err != nil {
			return nil, err
		}
		cctx, cancel := context.WithTimeout(ctx, countTimeout)
		var n int64
		err = c.conn.QueryRowContext(cctx, "SELECT count(*) FROM ("+inner+")", args...).Scan(&n)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			n = -1
		}
		out[i] = n
	}
	return out, nil
}

// QueryReadOnly runs one statement with writes refused, in a transaction
// that is rolled back, keeping at most maxRows rows.
func (c *sqliteConn) QueryReadOnly(ctx context.Context, query string, args []any, maxRows int, timeout time.Duration) (cols []driver.Column, rows [][]*string, truncated bool, err error) {
	if c.InTransaction() {
		return nil, nil, false, driver.ErrInTransaction
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := c.SetReadOnly(ctx, true); err != nil {
		return nil, nil, false, err
	}
	defer func() {
		if rerr := c.SetReadOnly(context.WithoutCancel(ctx), false); rerr != nil && err == nil {
			err = rerr
		}
	}()
	if _, err := c.conn.ExecContext(ctx, "BEGIN"); err != nil {
		return nil, nil, false, err
	}
	defer c.conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
	st, err := c.Query(ctx, query, args...)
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

// SetReadOnly makes the connection refuse writes, or take them again.
func (c *sqliteConn) SetReadOnly(ctx context.Context, on bool) error {
	v := "0"
	if on {
		v = "1"
	}
	_, err := c.conn.ExecContext(ctx, "PRAGMA query_only = "+v)
	return err
}

// guardSavepoint is the savepoint a guard takes inside the user's own
// transaction.
const guardSavepoint = "rida_guard"

// Guard begins a transaction for a write, or a savepoint inside the
// session's own transaction. SQLite has no statement timeout; the
// caller's context stops a statement that runs too long.
func (c *sqliteConn) Guard(ctx context.Context, timeout time.Duration) (driver.Guarded, error) {
	if c.InTransaction() {
		if _, err := c.conn.ExecContext(ctx, "SAVEPOINT "+guardSavepoint); err != nil {
			return nil, err
		}
		return &guard{c: c}, nil
	}
	if _, err := c.conn.ExecContext(ctx, "BEGIN"); err != nil {
		return nil, err
	}
	return &guard{c: c, own: true}, nil
}

type guard struct {
	c *sqliteConn
	// own is true for a transaction the guard began, false for a
	// savepoint in the user's.
	own   bool
	ended bool
}

func (g *guard) Commit(ctx context.Context) error {
	if g.ended {
		return errors.New("the write already ended")
	}
	g.ended = true
	q := "COMMIT"
	if !g.own {
		q = "RELEASE SAVEPOINT " + guardSavepoint
	}
	_, err := g.c.conn.ExecContext(ctx, q)
	return err
}

func (g *guard) Rollback(ctx context.Context) error {
	if g.ended {
		return nil
	}
	g.ended = true
	ctx = context.WithoutCancel(ctx)
	if !g.own {
		if _, err := g.c.conn.ExecContext(ctx, "ROLLBACK TO SAVEPOINT "+guardSavepoint); err != nil {
			return err
		}
		_, err := g.c.conn.ExecContext(ctx, "RELEASE SAVEPOINT "+guardSavepoint)
		return err
	}
	_, err := g.c.conn.ExecContext(ctx, "ROLLBACK")
	return err
}

var (
	_ driver.GuardConn    = (*sqliteConn)(nil)
	_ driver.ReadOnlyConn = (*sqliteConn)(nil)
)
