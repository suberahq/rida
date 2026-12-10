// Package mysql is the MySQL driver, through github.com/go-sql-driver/mysql.
// It speaks to MySQL 8 and to MariaDB.
//
// A MySQL database is what other engines call a schema: Objects lists the
// tables, views and routines of every database the user can see, each in
// its database as Object.Schema, leaving out the server's own. The
// connection's Database is the one statements use when they name none.
//
// Cancelling a statement's context stops it on the server with KILL QUERY,
// sent on a connection of its own, so the session and any transaction it
// holds stay. The library would otherwise close the connection.
package mysql

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/suberahq/rida/internal/driver"
)

func init() { driver.Register(mysqlDriver{}) }

// Name is the driver's name.
const Name = "mysql"

var (
	// countTimeout bounds each row count.
	countTimeout = 2 * time.Second
	// killTimeout bounds stopping a statement.
	killTimeout = 5 * time.Second
)

type mysqlDriver struct{}

func (mysqlDriver) Name() string { return Name }

func (mysqlDriver) Info() driver.Info {
	return driver.Info{
		DumpStructure: true,
		BackupNote: "Rida writes the statements itself, over a connection of its own, in one transaction that sees the " +
			"database as it was the moment it started, so people keep working. Tables that are not InnoDB are read as they are " +
			"then. Who made each view, trigger and routine is left out, so whoever restores it owns them.",
		Label:       "MySQL",
		Order:       20,
		DefaultPort: 3306,
		DefaultUser: "root",
		URLSchemes:  []string{"mysql", "mariadb"},
		ColumnTypes: []string{"int", "bigint", "smallint", "tinyint(1)", "decimal(12,2)", "double", "varchar(255)",
			"text", "char(36)", "date", "datetime", "timestamp", "json", "blob", "enum('a','b')"},
		DefaultExamples: []string{"'pending'", "0", "(now())"},
		StructureNote:   "MySQL commits each change to a table as it runs; new columns go last.",
		PasswordEnv:     "MYSQL_PWD",
	}
}

func (mysqlDriver) Capabilities() driver.Capabilities {
	return driver.Capabilities{
		Transactions:  true,
		Explain:       true,
		EditRows:      true,
		Schemas:       true,
		ServerCancel:  true,
		Activity:      true,
		Health:        true,
		Import:        true,
		EditStructure: true,
		Backup:        true,
		Dump:          true,
		// MySQL commits before and after a schema change.
		TransactionalDDL: false,
	}
}

func (mysqlDriver) Dialect() driver.Dialect { return dialect{} }

// config is the library's configuration for cfg.
func config(cfg driver.ConnConfig) (*gomysql.Config, error) {
	c := gomysql.NewConfig()
	c.User, c.Passwd, c.DBName = cfg.User, cfg.Password, cfg.Database
	port := cfg.Port
	if port == 0 {
		port = 3306
	}
	c.Net, c.Addr = "tcp", net.JoinHostPort(cfg.Host, strconv.Itoa(port))
	c.Timeout = 10 * time.Second
	// Values stay as the server writes them, times included.
	c.ParseTime = false
	c.InterpolateParams = false
	c.MultiStatements = false
	c.ConnectionAttributes = "program_name:Rida"
	// A URL's ssl-mode, as MySQL's own client takes it, when the form set
	// none.
	if cfg.TLS == driver.TLSPrefer {
		for _, k := range []string{"ssl-mode", "ssl_mode", "sslmode"} {
			switch strings.ToLower(cfg.Options[k]) {
			case "disabled", "disable":
				cfg.TLS = driver.TLSOff
			case "required", "require":
				cfg.TLS = driver.TLSRequire
			case "verify_ca", "verify-ca", "verify_identity", "verify-identity", "verify-full":
				cfg.TLS = driver.TLSVerify
			}
		}
	}
	if cfg.TLS != driver.TLSOff {
		tc, err := cfg.TLSConfig()
		if err != nil {
			return nil, err
		}
		c.TLS = tc
		c.AllowFallbackToPlaintext = cfg.TLS == driver.TLSPrefer
	}
	if t := cfg.Tunnel; t != nil {
		c.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) { return t.Dial(ctx, network, addr) }
	}
	return c, nil
}

func (mysqlDriver) Open(ctx context.Context, cfg driver.ConnConfig) (driver.Conn, error) {
	mc, err := config(cfg)
	if err != nil {
		return nil, err
	}
	connector, err := gomysql.NewConnector(mc)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector)
	// One connection, so the user's session, its variables and its
	// transaction, holds across statements.
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	c := &mysqlConn{db: db, conn: conn, connector: connector, autocommit: true}
	var id uint64
	if err := conn.QueryRowContext(ctx, "SELECT VERSION(), CONNECTION_ID()").Scan(&c.version, &id); err != nil {
		_ = c.Close(ctx)
		return nil, err
	}
	c.id = uint32(id)
	c.mariadb = strings.Contains(strings.ToLower(c.version), "mariadb")
	if !c.mariadb {
		// MySQL 8 caches table statistics for a day; read them fresh, so
		// row estimates and sizes are current. Older servers lack the
		// setting, which is fine.
		_, _ = conn.ExecContext(ctx, "SET SESSION information_schema_stats_expiry = 0")
	}
	return c, nil
}

type mysqlConn struct {
	db        *sql.DB
	conn      *sql.Conn
	connector sqldriver.Connector
	version   string
	id        uint32
	mariadb   bool

	mu     sync.Mutex
	closed bool
	// inTx is true after the user began a transaction and has not ended
	// it; autocommit is the session's setting, read again whenever a
	// statement may have changed it.
	inTx       bool
	autocommit bool
}

// ServerVersion is "MySQL 8.4.3" or "MariaDB 11.4.2".
func (c *mysqlConn) ServerVersion() string {
	v := c.version
	if i := strings.IndexByte(v, '-'); i > 0 {
		v = v[:i]
	}
	if c.mariadb {
		return "MariaDB " + v
	}
	return v
}

// ProcessID is the server's id for the session, as KILL takes it.
func (c *mysqlConn) ProcessID() uint32 { return c.id }

func (c *mysqlConn) IsClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *mysqlConn) Close(context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()
	_ = c.conn.Close()
	return c.db.Close()
}

// lost marks the connection closed when err says it is gone.
func (c *mysqlConn) lost(err error) {
	if errors.Is(err, sqldriver.ErrBadConn) || errors.Is(err, gomysql.ErrInvalidConn) || errors.Is(err, sql.ErrConnDone) {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
	}
}

// InTransaction reports whether the session is inside a transaction: one
// it began, or any statement while autocommit is off.
func (c *mysqlConn) InTransaction() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inTx || !c.autocommit
}

// kill stops the statement the session is running, from a connection of
// its own. The session stays.
func (c *mysqlConn) kill() {
	ctx, cancel := context.WithTimeout(context.Background(), killTimeout)
	defer cancel()
	kc, err := c.connector.Connect(ctx)
	if err != nil {
		return
	}
	defer kc.Close()
	if ex, ok := kc.(sqldriver.ExecerContext); ok {
		_, _ = ex.ExecContext(ctx, "KILL QUERY "+strconv.FormatUint(uint64(c.id), 10), nil)
	}
}

// watch kills the session's statement when ctx ends before stop is called.
func (c *mysqlConn) watch(ctx context.Context) (stop func()) {
	if ctx.Done() == nil {
		return func() {}
	}
	done := make(chan struct{})
	var once sync.Once
	go func() {
		select {
		case <-ctx.Done():
			c.kill()
		case <-done:
		}
	}()
	return func() { once.Do(func() { close(done) }) }
}

// interrupted is the server's error for a statement KILL QUERY stopped,
// and for one that ran past max_execution_time.
func interrupted(err error) bool {
	var me *gomysql.MySQLError
	return errors.As(err, &me) && (me.Number == 1317 || me.Number == 3024 || me.Number == 1969)
}

// fail is err as the caller should see it: the context's error for a
// statement its context stopped.
func (c *mysqlConn) fail(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil && interrupted(err) {
		return ctx.Err()
	}
	c.lost(err)
	return err
}

// exec runs a statement of Rida's own on the session, stoppable by ctx.
func (c *mysqlConn) exec(ctx context.Context, query string, args ...any) error {
	stop := c.watch(ctx)
	defer stop()
	_, err := c.conn.ExecContext(context.WithoutCancel(ctx), query, args...)
	return c.fail(ctx, err)
}

// queryRows runs a query of Rida's own on the session, stoppable by ctx.
// The rows must be closed before the next statement.
func (c *mysqlConn) queryRows(ctx context.Context, query string, args ...any) (*rowsCloser, error) {
	stop := c.watch(ctx)
	rows, err := c.conn.QueryContext(context.WithoutCancel(ctx), query, args...)
	if err != nil {
		stop()
		return nil, c.fail(ctx, err)
	}
	return &rowsCloser{Rows: rows, stop: stop}, nil
}

type rowsCloser struct {
	*sql.Rows
	stop func()
}

func (r *rowsCloser) Close() error {
	err := r.Rows.Close()
	r.stop()
	return err
}

// queryRow scans one row of a query of Rida's own.
func (c *mysqlConn) queryRow(ctx context.Context, query string, args []any, dest ...any) error {
	stop := c.watch(ctx)
	defer stop()
	return c.fail(ctx, c.conn.QueryRowContext(context.WithoutCancel(ctx), query, args...).Scan(dest...))
}

// Query runs one statement and streams its rows as text. A statement
// without rows reports what it changed.
func (c *mysqlConn) Query(ctx context.Context, query string, args ...any) (driver.RowStream, error) {
	stop := c.watch(ctx)
	rows, err := c.conn.QueryContext(context.WithoutCancel(ctx), query, args...)
	if err != nil {
		stop()
		return nil, c.fail(ctx, err)
	}
	cts, err := rows.ColumnTypes()
	if err != nil {
		_ = rows.Close()
		stop()
		return nil, c.fail(ctx, err)
	}
	s := &rowStream{c: c, ctx: ctx, rows: rows, stop: stop, verb: verb(query), query: query}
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
	c     *mysqlConn
	ctx   context.Context
	rows  *sql.Rows
	stop  func()
	cols  []driver.Column
	vals  []any
	ptrs  []any
	row   [][]byte
	verb  string
	query string
	err   error
	res   driver.Result
	done  bool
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

// finish closes the rows, reads what the statement changed, and follows
// the session's transaction.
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
	s.stop()
	s.err = s.c.fail(s.ctx, s.err)
	s.res = driver.Result{Tag: s.verb, RowsAffected: -1}
	if s.err != nil {
		return
	}
	switch s.verb {
	case "INSERT", "UPDATE", "DELETE", "REPLACE":
		var n int64
		if err := s.c.conn.QueryRowContext(context.WithoutCancel(s.ctx), "SELECT ROW_COUNT()").Scan(&n); err == nil {
			s.res = driver.Result{Tag: s.verb + " " + strconv.FormatInt(n, 10), RowsAffected: n}
		}
	}
	s.c.follow(s.ctx, s.verb, s.query)
}

func (s *rowStream) Row() [][]byte         { return s.row }
func (s *rowStream) Err() error            { return s.err }
func (s *rowStream) Result() driver.Result { return s.res }
func (s *rowStream) Close() error {
	s.finish()
	return nil
}

// commits are the statements that end a transaction by committing it
// before they run.
var commits = map[string]bool{"CREATE": true, "ALTER": true, "DROP": true, "RENAME": true, "TRUNCATE": true,
	"GRANT": true, "REVOKE": true, "LOCK": true, "UNLOCK": true, "ANALYZE": true, "OPTIMIZE": true,
	"REPAIR": true, "FLUSH": true, "CACHE": true, "LOAD": true, "INSTALL": true, "UNINSTALL": true}

// follow keeps track of the session's transaction after a statement ran.
func (c *mysqlConn) follow(ctx context.Context, verb, query string) {
	q := strings.ToUpper(stripComments(query))
	c.mu.Lock()
	switch {
	case verb == "BEGIN" || strings.HasPrefix(q, "START TRANSACTION"):
		c.inTx = true
	case verb == "COMMIT" || verb == "ROLLBACK" && !strings.Contains(q, " TO "):
		c.inTx = false
	case commits[verb] && !strings.Contains(q, "TEMPORARY"):
		c.inTx = false
	}
	c.mu.Unlock()
	if verb == "SET" && strings.Contains(q, "AUTOCOMMIT") {
		var on int
		if c.conn.QueryRowContext(context.WithoutCancel(ctx), "SELECT @@autocommit").Scan(&on) == nil {
			c.mu.Lock()
			c.autocommit = on == 1
			// Turning autocommit on commits the open transaction.
			if c.autocommit {
				c.inTx = false
			}
			c.mu.Unlock()
		}
	}
}

// verb is the statement's first word, upper case, for its result tag.
func verb(query string) string {
	q := strings.TrimLeft(stripComments(query), "( \t\r\n")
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
		case strings.HasPrefix(q, "--"), strings.HasPrefix(q, "#"):
			i := strings.IndexByte(q, '\n')
			if i < 0 {
				return ""
			}
			q = q[i+1:]
		case strings.HasPrefix(q, "/*") && !strings.HasPrefix(q, "/*!"):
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

// binaryTypes are the column types whose values are bytes, not text.
var binaryTypes = map[string]bool{"binary": true, "varbinary": true, "blob": true, "tinyblob": true,
	"mediumblob": true, "longblob": true, "geometry": true}

// text is a value as display text; nil is NULL. Bytes of a binary column
// are hex with a \x in front, as PostgreSQL shows bytea; a BIT value is its
// number.
func text(v any, typ string) []byte {
	switch x := v.(type) {
	case nil:
		return nil
	case int64:
		return strconv.AppendInt(nil, x, 10)
	case uint64:
		return strconv.AppendUint(nil, x, 10)
	case float32:
		return strconv.AppendFloat(nil, float64(x), 'g', -1, 32)
	case float64:
		return strconv.AppendFloat(nil, x, 'g', -1, 64)
	case []byte:
		switch {
		case typ == "bit":
			var n uint64
			for _, b := range x {
				n = n<<8 | uint64(b)
			}
			return strconv.AppendUint(nil, n, 10)
		case binaryTypes[typ]:
			const digits = "0123456789abcdef"
			out := make([]byte, 2, 2+2*len(x))
			out[0], out[1] = '\\', 'x'
			for _, b := range x {
				out = append(out, digits[b>>4], digits[b&15])
			}
			return out
		}
		return append([]byte{}, x...)
	case string:
		return []byte(x)
	case time.Time:
		return []byte(x.Format("2006-01-02 15:04:05.999999"))
	}
	return fmt.Append(nil, v)
}

// ServerLog: MySQL's logs are files on the server, not read over the
// connection.
func (c *mysqlConn) ServerLog(context.Context, driver.LogCursor, int64) (driver.LogChunk, error) {
	return driver.LogChunk{}, errors.ErrUnsupported
}
