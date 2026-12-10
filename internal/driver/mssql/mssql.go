// Package mssql is the Microsoft SQL Server driver, through
// github.com/microsoft/go-mssqldb. It speaks to SQL Server 2016 and later
// and to Azure SQL.
//
// The connection's Database is the database Rida opens; Objects lists the
// tables, views, functions and procedures of its schemas, leaving out the
// server's own.
//
// Statements run in the library's message mode, so a batch's row counts,
// PRINT output and errors arrive in order with its rows. Cancelling a
// statement's context sends TDS's attention signal, which stops it on the
// server and keeps the session and any transaction it holds.
package mssql

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-sql/sqlexp"
	mssql "github.com/microsoft/go-mssqldb"
	"github.com/microsoft/go-mssqldb/msdsn"

	"github.com/suberahq/rida/internal/driver"
)

func init() { driver.Register(msDriver{}) }

// Name is the driver's name.
const Name = "sqlserver"

// countTimeout bounds each row count.
var countTimeout = 2 * time.Second

type msDriver struct{}

func (msDriver) Name() string { return Name }

func (msDriver) Info() driver.Info {
	return driver.Info{
		Label:       "SQL Server",
		Order:       30,
		DefaultPort: 1433,
		DefaultUser: "sa",
		URLSchemes:  []string{"sqlserver", "mssql"},
		ColumnTypes: []string{"int", "bigint", "smallint", "bit", "decimal(12,2)", "float", "nvarchar(255)", "nvarchar(max)",
			"varchar(255)", "uniqueidentifier", "date", "datetime2", "datetimeoffset", "varbinary(max)"},
		DefaultExamples: []string{"'pending'", "0", "SYSUTCDATETIME()"},
		StructureNote:   "SQL Server changes a table's columns inside one transaction; new columns go last.",
		PasswordEnv:     "SQLCMDPASSWORD",
		// sqlserver://user@host:1433/instance?database=shop
		URLDatabaseParam: "database",
		URLInstanceSep:   `\`,
	}
}

func (msDriver) Capabilities() driver.Capabilities {
	return driver.Capabilities{
		Transactions:     true,
		Schemas:          true,
		ServerCancel:     true,
		TransactionalDDL: true,
		EditRows:         true,
		Explain:          true,
		Activity:         true,
		Health:           true,
		Import:           true,
		EditStructure:    true,
	}
}

func (msDriver) Dialect() driver.Dialect { return dialect{} }

// config is the library's configuration for cfg, with the encryption
// to ask for.
func config(cfg driver.ConnConfig) (msdsn.Config, error) {
	host, instance, _ := strings.Cut(cfg.Host, `\`)
	u := url.URL{Scheme: "sqlserver", Host: host}
	if cfg.Port != 0 {
		u.Host = net.JoinHostPort(host, strconv.Itoa(cfg.Port))
	} else if instance == "" {
		u.Host = net.JoinHostPort(host, "1433")
	}
	if instance != "" {
		u.Path = "/" + instance
	}
	q := url.Values{}
	q.Set("app name", "Rida")
	q.Set("dial timeout", "10")
	u.RawQuery = q.Encode()
	p, err := msdsn.Parse(u.String())
	if err != nil {
		return p, err
	}
	p.User, p.Password, p.Database = cfg.User, cfg.Password, cfg.Database

	// A URL's encrypt option, as SQL Server's own drivers take it, when
	// the form set none.
	mode := cfg.TLS
	if mode == driver.TLSPrefer {
		trust := strings.EqualFold(cfg.Options["trustservercertificate"], "true")
		switch strings.ToLower(cfg.Options["encrypt"]) {
		case "disable":
			mode = driver.TLSOff
		case "true", "yes", "mandatory":
			mode = driver.TLSVerify
			if trust {
				mode = driver.TLSRequire
			}
		case "strict":
			mode = driver.TLSVerify
		}
	}
	switch mode {
	case driver.TLSOff:
		p.Encryption, p.TLSConfig = msdsn.EncryptionDisabled, nil
		return p, nil
	case driver.TLSPrefer:
		p.Encryption = msdsn.EncryptionRequired
	default:
		p.Encryption = msdsn.EncryptionRequired
	}
	cfg.TLS = mode
	tc, err := cfg.TLSConfig()
	if err != nil {
		return p, err
	}
	p.TLSConfig = tc
	return p, nil
}

// tunnelDialer dials through an SSH tunnel, naming the host there so it
// is resolved at the far end.
type tunnelDialer struct {
	t    driver.Tunnel
	host string
}

func (d tunnelDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d.t.Dial(ctx, network, addr)
}

func (d tunnelDialer) HostName() string { return d.host }

func (msDriver) Open(ctx context.Context, cfg driver.ConnConfig) (driver.Conn, error) {
	p, err := config(cfg)
	if err != nil {
		return nil, err
	}
	c, err := open(ctx, cfg, p)
	// Preferring TLS: a server that offers none is reached without it, as
	// far as SQL Server allows, which still encrypts the login.
	if err != nil && cfg.TLS == driver.TLSPrefer && p.Encryption == msdsn.EncryptionRequired && strings.Contains(err.Error(), "does not support encryption") {
		p.Encryption = msdsn.EncryptionOff
		c, err = open(ctx, cfg, p)
	}
	if err != nil {
		return nil, clean(err)
	}
	return c, nil
}

func open(ctx context.Context, cfg driver.ConnConfig, p msdsn.Config) (*msConn, error) {
	connector := mssql.NewConnectorConfig(p)
	if cfg.Tunnel != nil {
		host, _, _ := strings.Cut(cfg.Host, `\`)
		connector.Dialer = tunnelDialer{t: cfg.Tunnel, host: host}
	}
	db := sql.OpenDB(connector)
	// One connection, so the user's session, its settings and its
	// transaction, holds across statements.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	c := &msConn{db: db, conn: conn, database: cfg.Database}
	var version string
	var edition, spid int64
	err = conn.QueryRowContext(ctx, `SELECT CAST(SERVERPROPERTY('ProductVersion') AS nvarchar(128)),
		CAST(SERVERPROPERTY('EngineEdition') AS int), @@SPID, DB_NAME()`).Scan(&version, &edition, &spid, &c.database)
	if err != nil {
		_ = c.Close(ctx)
		return nil, err
	}
	c.version, c.azure, c.spid = version, edition == 5 || edition == 6 || edition == 9 || edition == 12, uint32(spid)
	return c, nil
}

type msConn struct {
	db       *sql.DB
	conn     *sql.Conn
	version  string
	azure    bool
	spid     uint32
	database string

	mu     sync.Mutex
	closed bool
	// inTx is true while the session is inside a transaction, as
	// @@TRANCOUNT says after each statement.
	inTx bool
	// readOnly refuses statements that write, and runs the rest in a
	// transaction that is rolled back.
	readOnly bool
	// cancel stops the statement running, when there is one.
	cancel context.CancelFunc
}

// ServerVersion is the release and the build: "2022 (16.0.4335.5)", or
// "Azure (12.0.2000.8)".
func (c *msConn) ServerVersion() string {
	if c.azure {
		return "Azure (" + c.version + ")"
	}
	major, _, _ := strings.Cut(c.version, ".")
	release := map[string]string{"11": "2012", "12": "2014", "13": "2016", "14": "2017", "15": "2019", "16": "2022", "17": "2025"}[major]
	if release == "" {
		return c.version
	}
	return release + " (" + c.version + ")"
}

// ProcessID is the session's id, as KILL takes it.
func (c *msConn) ProcessID() uint32 { return c.spid }

func (c *msConn) IsClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *msConn) Close(context.Context) error {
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

// InTransaction reports whether the session is inside a transaction.
func (c *msConn) InTransaction() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inTx
}

// lost marks the connection closed when err says it is gone.
func (c *msConn) lost(err error) {
	if errors.Is(err, sqldriver.ErrBadConn) || errors.Is(err, sql.ErrConnDone) {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
	}
}

// Error is an error from the server, worded as SQL Server words it.
type Error struct{ Server mssql.Error }

func (e *Error) Error() string {
	all := e.Server.All
	if len(all) == 0 {
		all = []mssql.Error{e.Server}
	}
	msgs := make([]string, 0, len(all))
	for _, x := range all {
		msgs = append(msgs, x.Message)
	}
	return strings.Join(msgs, "\n")
}

func (e *Error) Unwrap() error { return e.Server }

// clean is err with the server's words alone, without the library's
// prefix and number.
func clean(err error) error {
	var me mssql.Error
	if errors.As(err, &me) {
		return &Error{Server: me}
	}
	return err
}

// number is the server's error number of err, or 0.
func number(err error) int32 {
	var me mssql.Error
	if errors.As(err, &me) {
		return me.Number
	}
	return 0
}

// fail is err as the caller should see it.
func (c *msConn) fail(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	c.lost(err)
	return clean(err)
}

// exec runs a statement of Rida's own.
func (c *msConn) exec(ctx context.Context, query string, args ...any) error {
	_, err := c.conn.ExecContext(ctx, query, args...)
	return c.fail(ctx, err)
}

// queryRow scans one row of a query of Rida's own.
func (c *msConn) queryRow(ctx context.Context, query string, args []any, dest ...any) error {
	return c.fail(ctx, c.conn.QueryRowContext(ctx, query, args...).Scan(dest...))
}

// queryRows runs a query of Rida's own. The rows must be closed before
// the next statement.
func (c *msConn) queryRows(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	rows, err := c.conn.QueryContext(ctx, query, args...)
	return rows, c.fail(ctx, err)
}

// followSQL is what follow runs, which the activity monitor leaves out.
const followSQL = "SELECT @@TRANCOUNT"

// follow reads whether the session is in a transaction after a statement.
func (c *msConn) follow(ctx context.Context) {
	var n int
	if c.conn.QueryRowContext(context.WithoutCancel(ctx), followSQL).Scan(&n) == nil {
		c.mu.Lock()
		c.inTx = n > 0
		c.mu.Unlock()
	}
}

// kill stops the statement running, if any. The session stays.
func (c *msConn) kill() {
	c.mu.Lock()
	cancel := c.cancel
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Query runs a batch and streams the rows of its first result set as
// text; the counts of what it changed add up in its result. In a
// read-only session a batch that writes is refused, and the rest runs in
// a transaction that is rolled back.
func (c *msConn) Query(ctx context.Context, query string, args ...any) (driver.RowStream, error) {
	c.mu.Lock()
	ro := c.readOnly
	c.mu.Unlock()
	if ro {
		if err := onlyReads(query); err != nil {
			return nil, err
		}
		if err := c.exec(ctx, "BEGIN TRANSACTION"); err != nil {
			return nil, err
		}
	}
	return c.query(ctx, query, args, ro, true)
}

// query runs a batch, rolling back after it when rollback is set, and
// reading whether the session is in a transaction after it when follow
// is set.
func (c *msConn) query(ctx context.Context, query string, args []any, rollback, follow bool) (driver.RowStream, error) {
	qctx, cancel := context.WithCancel(ctx)
	c.mu.Lock()
	c.cancel = cancel
	c.mu.Unlock()
	msg := &sqlexp.ReturnMessage{}
	s := &rowStream{c: c, ctx: qctx, outer: ctx, cancel: cancel, msg: msg, verb: verb(query), rollback: rollback, follow: follow}
	rows, err := c.conn.QueryContext(qctx, query, append(append([]any{}, args...), msg)...)
	if err != nil {
		s.done = true
		s.end()
		return nil, c.fail(ctx, err)
	}
	s.rows = rows
	s.pump()
	if len(s.cols) == 0 {
		// No rows: the batch is over, and its result is ready.
		s.finish()
		if s.err != nil {
			return nil, s.err
		}
	}
	return s, nil
}

type rowStream struct {
	c      *msConn
	ctx    context.Context // the statement's own, cancelled when it ends
	outer  context.Context
	cancel context.CancelFunc
	msg    *sqlexp.ReturnMessage
	rows   *sql.Rows
	verb   string

	cols  []driver.Column
	types []string
	vals  []any
	ptrs  []any
	row   [][]byte

	inRows   bool // reading the first result set's rows
	inSet    bool // inside a result set, whose count is not of changes
	started  bool // the first result set has begun
	done     bool // no more messages
	rollback bool
	follow   bool
	affected int64
	counted  bool
	err      error
	res      driver.Result
	ended    bool
}

// pump reads the batch's messages until the first result set's rows
// begin, or until the batch ends.
func (s *rowStream) pump() {
	for !s.done {
		switch m := s.msg.Message(s.ctx).(type) {
		case sqlexp.MsgNext:
			s.inSet = true
			if s.started {
				// A later result set: Rida shows the first.
				for s.rows.Next() {
				}
				continue
			}
			s.started = true
			cts, err := s.rows.ColumnTypes()
			if err != nil {
				s.setErr(err)
				continue
			}
			for _, ct := range cts {
				t := strings.ToLower(ct.DatabaseTypeName())
				s.cols = append(s.cols, driver.Column{Name: ct.Name(), Type: t})
				s.types = append(s.types, t)
			}
			s.vals = make([]any, len(cts))
			s.ptrs = make([]any, len(cts))
			for i := range s.vals {
				s.ptrs[i] = &s.vals[i]
			}
			s.inRows = true
			return
		case sqlexp.MsgRowsAffected:
			// A result set's count is of the rows it gave; the rest are
			// of rows changed.
			if !s.inSet {
				s.affected += m.Count
				s.counted = true
			}
		case sqlexp.MsgError:
			s.setErr(m.Error)
		case sqlexp.MsgNextResultSet:
			s.inSet = false
			if !s.rows.NextResultSet() {
				s.done = true
				if err := s.rows.Err(); err != nil {
					s.setErr(err)
				}
			}
		case sqlexp.MsgNotice:
		}
	}
}

func (s *rowStream) setErr(err error) {
	if s.err == nil {
		s.err = s.c.fail(s.outer, err)
	}
}

func (s *rowStream) Columns() []driver.Column { return s.cols }

func (s *rowStream) Next() bool {
	if !s.inRows {
		s.finish()
		return false
	}
	if s.rows.Next() {
		if err := s.rows.Scan(s.ptrs...); err != nil {
			s.setErr(err)
			s.finish()
			return false
		}
		if s.row == nil {
			s.row = make([][]byte, len(s.vals))
		}
		for i, v := range s.vals {
			s.row[i] = text(v, s.types[i])
		}
		return true
	}
	s.inRows = false
	s.finish()
	return false
}

// finish reads the rest of the batch, then ends the statement.
func (s *rowStream) finish() {
	if s.ended {
		return
	}
	s.inRows = false
	s.pump()
	s.end()
}

// end closes the rows, rolls back a read-only batch, and reads the
// session's transaction state.
func (s *rowStream) end() {
	if s.ended {
		return
	}
	s.ended = true
	if s.rows != nil {
		if err := s.rows.Close(); err != nil && s.err == nil && s.outer.Err() == nil {
			s.setErr(err)
		}
	}
	s.cancel()
	s.c.mu.Lock()
	s.c.cancel = nil
	s.c.mu.Unlock()
	ctx := context.WithoutCancel(s.outer)
	if s.rollback {
		_, _ = s.c.conn.ExecContext(ctx, "IF @@TRANCOUNT > 0 ROLLBACK TRANSACTION")
	}
	if s.outer.Err() != nil && s.err == nil {
		s.err = s.outer.Err()
	}
	if s.follow && !s.c.IsClosed() {
		s.c.follow(ctx)
	}
	s.res = driver.Result{Tag: s.verb, RowsAffected: -1}
	if s.counted && s.err == nil {
		s.res = driver.Result{Tag: s.verb + " " + strconv.FormatInt(s.affected, 10), RowsAffected: s.affected}
	}
}

func (s *rowStream) Row() [][]byte         { return s.row }
func (s *rowStream) Err() error            { return s.err }
func (s *rowStream) Result() driver.Result { return s.res }
func (s *rowStream) Close() error {
	if !s.ended {
		// Stop the rest of the batch rather than read it.
		if s.inRows {
			s.inRows = false
			s.done = true
			s.cancel()
		}
		s.finish()
	}
	return nil
}

// verb is the statement's first word, upper case, for its result tag.
func verb(query string) string {
	q := strings.TrimLeft(stripComments(query), " \t\r\n(;")
	end := strings.IndexFunc(q, func(r rune) bool { return !(r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') })
	if end < 0 {
		end = len(q)
	}
	return strings.ToUpper(q[:end])
}

// stripComments drops -- and /* */ comments, keeping strings and quoted
// names whole.
func stripComments(q string) string {
	var b strings.Builder
	for i := 0; i < len(q); i++ {
		switch {
		case q[i] == '-' && i+1 < len(q) && q[i+1] == '-':
			for i < len(q) && q[i] != '\n' {
				i++
			}
			b.WriteByte(' ')
		case q[i] == '/' && i+1 < len(q) && q[i+1] == '*':
			// SQL Server's block comments nest.
			depth := 0
			for i < len(q) {
				if q[i] == '/' && i+1 < len(q) && q[i+1] == '*' {
					depth++
					i += 2
					continue
				}
				if q[i] == '*' && i+1 < len(q) && q[i+1] == '/' {
					depth--
					i += 2
					if depth == 0 {
						break
					}
					continue
				}
				i++
			}
			i--
			b.WriteByte(' ')
		case q[i] == '\'' || q[i] == '"' || q[i] == '[':
			end := q[i]
			if end == '[' {
				end = ']'
			}
			j := i + 1
			for j < len(q) {
				if q[j] == end {
					if j+1 < len(q) && q[j+1] == end {
						j += 2
						continue
					}
					break
				}
				j++
			}
			b.WriteString(q[i:min(j+1, len(q))])
			i = j
		default:
			b.WriteByte(q[i])
		}
	}
	return b.String()
}

// ServerLog: SQL Server's error log is read with procedures Rida does not
// call yet.
func (c *msConn) ServerLog(context.Context, driver.LogCursor, int64) (driver.LogChunk, error) {
	return driver.LogChunk{}, errors.ErrUnsupported
}

var _ driver.Conn = (*msConn)(nil)
