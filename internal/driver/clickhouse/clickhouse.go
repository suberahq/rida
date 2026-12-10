// Package clickhouse is the ClickHouse driver. It speaks ClickHouse's HTTP
// interface, which ClickHouse Cloud and every server offer, with no
// library: a statement is a POST, and rows come back as tab-separated
// text in ClickHouse's own text form.
//
// A ClickHouse database is what other engines call a schema: Objects lists
// the tables and views of every database the user can see, leaving out the
// server's own. User-defined functions belong to no database; they are
// listed in the connection's.
//
// ClickHouse has no transactions. Nothing can be tried and rolled back, so
// the driver is not a GuardConn: the core says so in a write's review, and
// a policy whose limits need a rollback refuses writes. Read-only runs use
// the server's readonly setting, which a statement cannot turn off.
//
// Statements of one connection share a server session, so SET and USE
// last. Cancelling a statement's context kills it on the server by its
// query ID, which keeps the session.
package clickhouse

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func init() { driver.Register(chDriver{}) }

// Name is the driver's name.
const Name = "clickhouse"

var (
	// countTimeout bounds each row count.
	countTimeout = 2 * time.Second
	// killTimeout bounds stopping a statement.
	killTimeout = 5 * time.Second
)

// tsv is the format rows are read in: names and types first, then rows.
const tsv = "TabSeparatedWithNamesAndTypes"

type chDriver struct{}

func (chDriver) Name() string { return Name }

func (chDriver) Info() driver.Info {
	return driver.Info{
		Label:       "ClickHouse",
		Order:       25,
		DefaultPort: 8123,
		DefaultUser: "default",
		URLSchemes:  []string{"clickhouse"},
		ColumnTypes: []string{"UInt8", "UInt32", "UInt64", "Int32", "Int64", "Float64", "Decimal(18, 2)", "String",
			"LowCardinality(String)", "FixedString(16)", "UUID", "Date", "DateTime", "DateTime64(3)", "Bool",
			"Enum8('a' = 1, 'b' = 2)", "Nullable(String)", "Array(String)", "Map(String, String)", "JSON", "IPv4"},
		DefaultExamples: []string{"'pending'", "0", "now()"},
		StructureNote:   "ClickHouse changes a table with ALTER TABLE as it runs; new columns go last.",
		PasswordEnv:     "CLICKHOUSE_PASSWORD",
		DumpStructure:   true,
		BackupNote: "Rida writes the SQL itself, over a connection of its own: each table's definition and its rows " +
			"as the server writes them, then the views, materialized views and dictionaries. ClickHouse has no " +
			"snapshot, so each table is read as it is when Rida reaches it. Large tables make a large file.",
	}
}

func (chDriver) Capabilities() driver.Capabilities {
	return driver.Capabilities{
		Schemas:       true,
		ServerCancel:  true,
		Explain:       true,
		Activity:      true,
		Health:        true,
		Import:        true,
		Backup:        true,
		Dump:          true,
		EditStructure: true,
		EditRows:      true,
	}
}

func (chDriver) Dialect() driver.Dialect { return dialect{} }

// NativePortError is returned for a port of ClickHouse's native protocol,
// which Rida does not speak.
type NativePortError struct{ Port int }

func (e *NativePortError) Error() string {
	return fmt.Sprintf("port %d is ClickHouse's native protocol; Rida speaks its HTTP interface, on 8123, or 8443 with TLS", e.Port)
}

// Advice explains the port to change to.
func (e *NativePortError) Advice() driver.Advice {
	return driver.Advice{
		Title:  "This is ClickHouse's native port",
		Detail: fmt.Sprintf("Port %d speaks ClickHouse's native protocol. Rida connects to its HTTP interface: port 8123, or 8443 with TLS, as ClickHouse Cloud uses.", e.Port),
	}
}

// Error is an error the server returned.
type Error struct {
	Code int
	// Name is ClickHouse's name for the code, such as SYNTAX_ERROR.
	Name    string
	Message string
}

func (e *Error) Error() string { return e.Message }

var errText = regexp.MustCompile(`(?s)^Code: (\d+)\. DB::Exception: (.*?)\.?(?: \(([A-Z_0-9]+)\))?(?: \(version .*\))?\s*$`)

// parseError reads the server's error text.
func parseError(body []byte) error {
	text := strings.TrimSpace(string(body))
	m := errText.FindStringSubmatch(text)
	if m == nil {
		if text == "" {
			return errors.New("the server returned an error without saying why")
		}
		return &Error{Message: text}
	}
	code, _ := strconv.Atoi(m[1])
	msg := strings.TrimSuffix(strings.TrimSpace(m[2]), ".")
	return &Error{Code: code, Name: m[3], Message: msg}
}

// Error codes the driver acts on.
const (
	codeQueryCancelled = 394
	codeSessionLocked  = 373
	codeTimeout        = 159
)

func codeOf(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return 0
}

func (chDriver) Open(ctx context.Context, cfg driver.ConnConfig) (driver.Conn, error) {
	port := cfg.Port
	if port == 0 {
		port = 8123
	}
	if port == 9000 || port == 9440 {
		return nil, &NativePortError{Port: port}
	}
	conf, err := cfg.TLSConfig()
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		TLSClientConfig:     conf,
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		DisableCompression:  false,
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	transport.DialContext = dialer.DialContext
	if t := cfg.Tunnel; t != nil {
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) { return t.Dial(ctx, network, addr) }
	}
	base, cancel := context.WithCancel(context.Background())
	c := &chConn{
		client:   &http.Client{Transport: transport},
		host:     net.JoinHostPort(cfg.Host, strconv.Itoa(port)),
		user:     cfg.User,
		password: cfg.Password,
		database: cfg.Database,
		session:  newID(),
		base:     base,
		cancel:   cancel,
	}
	if c.user == "" {
		c.user = "default"
	}
	schemes := []string{"https"}
	switch cfg.TLS {
	case driver.TLSOff:
		schemes = []string{"http"}
	case driver.TLSPrefer:
		schemes = []string{"https", "http"}
	}
	for i, scheme := range schemes {
		c.scheme = scheme
		err = c.hello(ctx)
		if err == nil || i == len(schemes)-1 || !plainPort(err) {
			break
		}
	}
	if err != nil {
		c.closeTransport()
		return nil, err
	}
	return c, nil
}

// plainPort reports whether a TLS request met a port that speaks plain
// HTTP.
func plainPort(err error) bool {
	var rh tls.RecordHeaderError
	return errors.As(err, &rh) || strings.Contains(err.Error(), "server gave HTTP response to HTTPS client")
}

// hello reads the server's version and the database statements use.
func (c *chConn) hello(ctx context.Context) error {
	rows, err := c.all(ctx, "SELECT version(), currentDatabase()")
	if err != nil {
		return err
	}
	if len(rows) != 1 || len(rows[0]) != 2 || rows[0][0] == nil {
		return errors.New("the server did not answer as ClickHouse does")
	}
	c.version = *rows[0][0]
	if c.database == "" && rows[0][1] != nil {
		c.database = *rows[0][1]
	}
	return nil
}

type chConn struct {
	client   *http.Client
	scheme   string
	host     string
	user     string
	password string
	database string
	session  string
	version  string
	base     context.Context
	cancel   context.CancelFunc

	mu       sync.Mutex
	closed   bool
	readOnly bool
	// queryNumbers are the numbers the activity monitor gives running
	// queries, by query ID.
	queryNumbers map[string]int32
	lastNumber   int32
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (c *chConn) ServerVersion() string { return c.version }

// ProcessID is 0: a ClickHouse session has no process of its own.
func (c *chConn) ProcessID() uint32 { return 0 }

func (c *chConn) IsClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *chConn) Close(context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()
	c.cancel()
	c.closeTransport()
	return nil
}

func (c *chConn) closeTransport() {
	if t, ok := c.client.Transport.(*http.Transport); ok {
		t.CloseIdleConnections()
	}
}

// SetReadOnly makes the session's later statements read-only, or not,
// with the server's readonly setting sent with each.
func (c *chConn) SetReadOnly(_ context.Context, on bool) error {
	c.mu.Lock()
	c.readOnly = on
	c.mu.Unlock()
	return nil
}

// request is one statement to send.
type request struct {
	query    string
	id       string
	settings url.Values
	// session runs the statement in the connection's session; a kill
	// runs outside it, since the session is busy.
	session  bool
	readOnly bool
}

// post sends a statement and returns the response once its headers come.
// A failure the server reports before any rows is returned as *Error.
func (c *chConn) post(ctx context.Context, r request) (*http.Response, error) {
	params := url.Values{}
	if c.database != "" {
		params.Set("database", c.database)
	}
	if r.session {
		params.Set("session_id", c.session)
		params.Set("session_timeout", "3600")
	}
	params.Set("query_id", r.id)
	params.Set("default_format", tsv)
	// Decimals keep their scale: 12.50, not 12.5.
	params.Set("output_format_decimal_trailing_zeros", "1")
	for k, v := range r.settings {
		params[k] = v
	}
	c.mu.Lock()
	ro := c.readOnly
	c.mu.Unlock()
	u := c.scheme + "://" + c.host + "/?" + params.Encode()
	if (ro && r.session) || r.readOnly {
		// Last, so the settings before it still apply; 2 keeps SET
		// working, and no statement can lower it.
		u += "&readonly=2"
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(r.query))
		if err != nil {
			return nil, err
		}
		req.Header.Set("X-ClickHouse-User", c.user)
		if c.password != "" {
			req.Header.Set("X-ClickHouse-Key", c.password)
		}
		req.Header.Set("User-Agent", "Rida")
		resp, err := c.client.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusOK {
			if resp.Header.Get("X-ClickHouse-Query-Id") == "" && resp.Header.Get("X-ClickHouse-Summary") == "" {
				resp.Body.Close()
				return nil, errors.New("the server answered, but not as ClickHouse does; is this ClickHouse's HTTP port?")
			}
			return resp, nil
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		err = parseError(body)
		if codeOf(err) == 0 && resp.Header.Get("X-ClickHouse-Exception-Code") == "" && !bytes.HasPrefix(body, []byte("Code:")) {
			err = fmt.Errorf("the server answered %s, not as ClickHouse does; is this ClickHouse's HTTP port?", resp.Status)
		}
		// A statement stopped a moment ago may still hold the session.
		if codeOf(err) == codeSessionLocked && attempt < 20 {
			select {
			case <-time.After(100 * time.Millisecond):
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return nil, err
	}
}

// kill stops the statement with this query ID on the server.
func (c *chConn) kill(id string) {
	ctx, cancel := context.WithTimeout(c.base, killTimeout)
	defer cancel()
	resp, err := c.post(ctx, request{query: "KILL QUERY WHERE query_id = '" + id + "' SYNC", id: newID()})
	if err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
}

// Query runs a statement in the session and streams its rows. Bound
// values are written into the statement as ClickHouse literals.
func (c *chConn) Query(ctx context.Context, query string, args ...any) (driver.RowStream, error) {
	return c.query(ctx, query, nil, false, args...)
}

func (c *chConn) query(ctx context.Context, query string, settings url.Values, readOnly bool, args ...any) (driver.RowStream, error) {
	if c.IsClosed() {
		return nil, errors.New("the connection is closed")
	}
	q, err := bind(query, args)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := newID()
	// The request outlives a cancelled context, which kills the statement
	// instead, so the session stays usable.
	rctx, cancel := context.WithCancel(c.base)
	s := &rowStream{c: c, ctx: ctx, id: id, cancel: cancel, verb: verb(query), done: make(chan struct{})}
	go s.watch()
	resp, err := c.post(rctx, request{query: q, id: id, settings: settings, session: true, readOnly: readOnly})
	if err != nil {
		s.stop()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, c.fail(err)
	}
	s.resp = resp
	s.r = bufio.NewReaderSize(resp.Body, 64<<10)
	if err := s.head(); err != nil {
		s.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, c.fail(err)
	}
	return s, nil
}

// fail marks the connection lost when the server cannot be reached.
func (c *chConn) fail(err error) error {
	var ne net.Error
	if errors.As(err, &ne) && !ne.Timeout() {
		var oe *net.OpError
		if errors.As(err, &oe) && oe.Op == "dial" {
			c.mu.Lock()
			c.closed = true
			c.mu.Unlock()
		}
	}
	return err
}

type rowStream struct {
	c      *chConn
	ctx    context.Context
	id     string
	cancel context.CancelFunc
	resp   *http.Response
	r      *bufio.Reader
	cols   []driver.Column
	// raw is set when the statement chose its own FORMAT: each line is
	// one value.
	raw  bool
	row  [][]byte
	verb string
	err  error
	res  driver.Result
	// done closes when the stream ends; ended says it read to the end.
	done     chan struct{}
	once     sync.Once
	ended    bool
	finished bool
}

// watch kills the statement when its context is cancelled first.
func (s *rowStream) watch() {
	select {
	case <-s.ctx.Done():
		s.c.kill(s.id)
	case <-s.done:
	}
}

func (s *rowStream) stop() {
	s.once.Do(func() { close(s.done) })
}

// head reads the column names and types, when the statement returns rows.
func (s *rowStream) head() error {
	if _, err := s.r.Peek(1); err == io.EOF {
		s.ended = true
		return nil
	}
	if f := s.resp.Header.Get("X-ClickHouse-Format"); f != "" && f != tsv {
		s.raw = true
		s.cols = []driver.Column{{Name: "result", Type: f}}
		s.row = make([][]byte, 1)
		return nil
	}
	names, err := s.line()
	if err != nil {
		return err
	}
	if names == nil {
		s.ended = true
		return nil
	}
	types, err := s.line()
	if err != nil {
		return err
	}
	n := split(names)
	t := split(types)
	if len(n) != len(t) {
		return errors.New("the server's answer could not be read")
	}
	for i := range n {
		s.cols = append(s.cols, driver.Column{Name: string(unescape(n[i])), Type: string(unescape(t[i]))})
	}
	s.row = make([][]byte, len(s.cols))
	return nil
}

var errLine = regexp.MustCompile(`^Code: \d+\. DB::Exception: `)

// line reads one line, without its newline, or nil at the end. An error
// the server writes after rows have begun is returned as one.
func (s *rowStream) line() ([]byte, error) {
	b, err := s.r.ReadBytes('\n')
	if err == io.EOF && len(b) == 0 {
		return nil, nil
	}
	if err != nil && err != io.EOF {
		return nil, err
	}
	b = bytes.TrimSuffix(b, []byte("\n"))
	if string(b) == "__exception__" || bytes.HasPrefix(b, []byte("__exception__")) {
		rest, _ := io.ReadAll(io.LimitReader(s.r, 64<<10))
		return nil, parseError(rest)
	}
	if errLine.Match(b) {
		if _, perr := s.r.Peek(1); perr == io.EOF {
			return nil, parseError(b)
		}
	}
	return b, nil
}

func (s *rowStream) Columns() []driver.Column { return s.cols }

func (s *rowStream) Next() bool {
	if s.finished {
		return false
	}
	if s.ended {
		s.finish()
		return false
	}
	b, err := s.line()
	if err != nil {
		s.err = err
		s.finish()
		return false
	}
	if b == nil {
		s.ended = true
		s.finish()
		return false
	}
	if s.raw {
		s.row[0] = b
		return true
	}
	cells := split(b)
	if len(cells) != len(s.cols) {
		s.err = errors.New("a row of the server's answer could not be read")
		s.finish()
		return false
	}
	for i, cell := range cells {
		if string(cell) == `\N` {
			s.row[i] = nil
		} else {
			s.row[i] = unescape(cell)
		}
	}
	return true
}

// finish ends the stream: it stops the statement if rows are left, and
// reads what it did.
func (s *rowStream) finish() {
	if s.finished {
		return
	}
	s.finished = true
	if !s.ended && s.err == nil {
		s.c.kill(s.id)
	}
	s.stop()
	if s.resp != nil {
		s.resp.Body.Close()
	}
	s.cancel()
	if s.ctx.Err() != nil && (s.err != nil || !s.ended) {
		s.err = s.ctx.Err()
	}
	if s.err != nil && codeOf(s.err) == codeQueryCancelled && s.ctx.Err() != nil {
		s.err = s.ctx.Err()
	}
	s.res = driver.Result{Tag: s.verb, RowsAffected: -1}
	if s.err == nil && s.verb == "INSERT" && s.resp != nil {
		var sum struct {
			Written string `json:"written_rows"`
		}
		if json.Unmarshal([]byte(s.resp.Header.Get("X-ClickHouse-Summary")), &sum) == nil {
			if n, err := strconv.ParseInt(sum.Written, 10, 64); err == nil {
				s.res = driver.Result{Tag: "INSERT " + sum.Written, RowsAffected: n}
			}
		}
	}
}

func (s *rowStream) Row() [][]byte         { return s.row }
func (s *rowStream) Err() error            { return s.err }
func (s *rowStream) Result() driver.Result { return s.res }
func (s *rowStream) Close() error {
	s.finish()
	return nil
}

// split cuts a tab-separated line into its cells.
func split(b []byte) [][]byte {
	return bytes.Split(b, []byte{'\t'})
}

// unescape reads a tab-separated cell's escapes.
func unescape(b []byte) []byte {
	if bytes.IndexByte(b, '\\') < 0 {
		return b
	}
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] != '\\' || i+1 == len(b) {
			out = append(out, b[i])
			continue
		}
		i++
		switch b[i] {
		case 'n':
			out = append(out, '\n')
		case 't':
			out = append(out, '\t')
		case 'r':
			out = append(out, '\r')
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case '0':
			out = append(out, 0)
		default:
			out = append(out, b[i])
		}
	}
	return out
}

// verb is a statement's first word, upper case.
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

// bind writes args into query in place of its ? marks, as literals. A
// mark inside a string, a quoted name or a comment is left alone.
func bind(query string, args []any) (string, error) {
	if len(args) == 0 {
		return query, nil
	}
	var b strings.Builder
	n := 0
	for i := 0; i < len(query); i++ {
		ch := query[i]
		switch {
		case ch == '\'' || ch == '"' || ch == '`':
			j := i + 1
			for j < len(query) && query[j] != ch {
				if query[j] == '\\' {
					j++
				}
				j++
			}
			j = min(j+1, len(query))
			b.WriteString(query[i:j])
			i = j - 1
		case ch == '-' && i+1 < len(query) && query[i+1] == '-':
			j := strings.IndexByte(query[i:], '\n')
			if j < 0 {
				j = len(query) - i
			}
			b.WriteString(query[i : i+j])
			i += j - 1
		case ch == '/' && i+1 < len(query) && query[i+1] == '*':
			j := strings.Index(query[i+2:], "*/")
			end := len(query)
			if j >= 0 {
				end = i + 2 + j + 2
			}
			b.WriteString(query[i:end])
			i = end - 1
		case ch == '?':
			if n == len(args) {
				return "", fmt.Errorf("the statement has more ? marks than the %d values given", len(args))
			}
			lit, err := literal(args[n])
			if err != nil {
				return "", err
			}
			b.WriteString(lit)
			n++
		default:
			b.WriteByte(ch)
		}
	}
	if n != len(args) {
		return "", fmt.Errorf("the statement has %d ? marks for %d values", n, len(args))
	}
	return b.String(), nil
}

// literal is v as a ClickHouse literal.
func literal(v any) (string, error) {
	switch v := v.(type) {
	case nil:
		return "NULL", nil
	case string:
		return quote(v), nil
	case []byte:
		return quote(string(v)), nil
	case *string:
		if v == nil {
			return "NULL", nil
		}
		return quote(*v), nil
	case bool:
		return strconv.FormatBool(v), nil
	case int:
		return strconv.FormatInt(int64(v), 10), nil
	case int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return fmt.Sprintf("%d", v), nil
	case float32:
		return float(float64(v)), nil
	case float64:
		return float(v), nil
	case time.Time:
		return quote(v.UTC().Format("2006-01-02 15:04:05.999999999")), nil
	}
	return "", fmt.Errorf("a value of type %T cannot be sent to ClickHouse", v)
}

func float(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// quote is s as a string literal.
func quote(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}

// all runs a statement and reads every row, values as text.
func (c *chConn) all(ctx context.Context, query string, args ...any) ([][]*string, error) {
	return c.allWith(ctx, query, nil, args...)
}

func (c *chConn) allWith(ctx context.Context, query string, settings url.Values, args ...any) ([][]*string, error) {
	st, err := c.query(ctx, query, settings, false, args...)
	if err != nil {
		return nil, err
	}
	defer st.Close()
	var out [][]*string
	for st.Next() {
		row := make([]*string, len(st.Row()))
		for i, v := range st.Row() {
			if v != nil {
				s := string(v)
				row[i] = &s
			}
		}
		out = append(out, row)
	}
	return out, st.Err()
}

func (c *chConn) ServerLog(context.Context, driver.LogCursor, int64) (driver.LogChunk, error) {
	return driver.LogChunk{}, errors.ErrUnsupported
}

var _ driver.ReadOnlySetter = (*chConn)(nil)
