// Package redis is Rida's Redis driver. Redis keeps keys rather than
// tables: keys are grouped by the pattern of their names, such as
// customer:*, and each group reads as a table whose columns are the
// fields of its hashes and JSON values. Commands are written one a line,
// as redis-cli takes them.
package redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/policy"
)

// Name is the driver's registry key.
const Name = "redis"

type rdDriver struct{}

func init() { driver.Register(rdDriver{}) }

func (rdDriver) Name() string { return Name }

func (rdDriver) Info() driver.Info {
	return driver.Info{
		BackupExt: ".redis",
		BackupNote: "Rida writes the commands itself, over a connection of its own. Redis has no snapshot to read from, so " +
			"keys changed while it runs are saved as it finds them. Types of modules other than JSON are saved as DUMP " +
			"payloads, which restore only into the same Redis version or a newer one.",
		Label:         "Redis",
		Order:         60,
		DefaultPort:   6379,
		URLSchemes:    []string{"redis", "rediss"},
		PasswordEnv:   "REDISCLI_AUTH",
		StructureNote: "Redis keys have no fixed columns: these are the fields Rida found in a sample of the keys this pattern matches.",
		QueryLanguage: policy.Redis,
		QueryNote: "Redis has no SQL: write one command a line, as in redis-cli, such as HGETALL customer:42 or " +
			"SCAN 0 MATCH customer:* COUNT 100. Keys are grouped into tables by the pattern of their names, such as customer:*, " +
			"and the fields of hashes and JSON values are the columns. To read a pattern's keys as rows, write " +
			"BROWSE \"order:*\" FIELDS \"status\" \"total\" WHERE \"status\" = \"paid\" AND \"total\" > 100 SORT \"total\" DESC LIMIT 20, " +
			"Rida's own command: FIELDS, WHERE (=, <>, <, <=, >, >=, CONTAINS, IS NULL, IS NOT NULL, AND, OR), SORT and LIMIT are optional; " +
			"key, type and ttl are columns too. Wherever these instructions say SQL, SELECT or LIMIT, use BROWSE or the read commands. " +
			"Reads are BROWSE, GET, MGET, HGET, HGETALL, LRANGE, SMEMBERS, ZRANGE, SCAN, TYPE, TTL, EXISTS and JSON.GET; " +
			"KEYS blocks the server, so use SCAN or BROWSE.",
	}
}

func (rdDriver) Capabilities() driver.Capabilities {
	return driver.Capabilities{Activity: true, Health: true, EditRows: true, Import: true, Backup: true, Dump: true}
}

func (rdDriver) Dialect() driver.Dialect { return dialect{} }

// Open logs in and reads the server's version.
func (rdDriver) Open(ctx context.Context, cfg driver.ConnConfig) (driver.Conn, error) {
	db, err := dbNumber(cfg.Database)
	if err != nil {
		return nil, err
	}
	secure := cfg.TLS != driver.TLSOff
	if cfg.TLS == driver.TLSPrefer {
		secure = offersTLS(ctx, cfg)
	}
	host, port := cmpOr(cfg.Host, "127.0.0.1"), cfg.Port
	if port == 0 {
		port = 6379
	}
	opts := &goredis.Options{
		Addr: net.JoinHostPort(host, strconv.Itoa(port)), Username: cfg.User, Password: cfg.Password, DB: db,
		Protocol: 3, PoolSize: 1, MaxRetries: -1, DialerRetries: 1, DialTimeout: 10 * time.Second,
		// A command runs as long as its context lets it, as a blocking
		// read may.
		ReadTimeout: -1, WriteTimeout: -1, ContextTimeoutEnabled: true,
		DisableIdentity:          true,
		MaintNotificationsConfig: &maintnotifications.Config{Mode: maintnotifications.ModeDisabled},
	}
	if cfg.Tunnel != nil {
		opts.Dialer = cfg.Tunnel.Dial
	}
	if secure {
		if opts.TLSConfig, err = cfg.TLSConfig(); err != nil {
			return nil, err
		}
	}
	c := &rdConn{client: goredis.NewClient(opts), db: db, samples: map[string]sample{}}
	if err := c.hello(ctx); err != nil {
		_ = c.client.Close()
		return nil, err
	}
	return c, nil
}

// ErrDatabase is returned for a database that is not a number.
var ErrDatabase = errors.New("a Redis database is a number, such as 0")

// dbNumber reads the database a connection names: "", "0", "db3".
func dbNumber(s string) (int, error) {
	s = strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(s, "/")), "db")
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, ErrDatabase
	}
	return n, nil
}

// offersTLS reports whether the server takes TLS: it does unless it
// answers a plain PING, as + or -. When it cannot tell, it says yes, and
// the connection fails with the reason.
func offersTLS(ctx context.Context, cfg driver.ConnConfig) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	port := cfg.Port
	if port == 0 {
		port = 6379
	}
	addr := net.JoinHostPort(cmpOr(cfg.Host, "127.0.0.1"), strconv.Itoa(port))
	var conn net.Conn
	var err error
	if cfg.Tunnel != nil {
		conn, err = cfg.Tunnel.Dial(ctx, "tcp", addr)
	} else {
		conn, err = (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return true
	}
	defer conn.Close()
	if d, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(d)
	}
	if _, err := conn.Write([]byte("PING\r\n")); err != nil {
		return true
	}
	b := make([]byte, 1)
	if _, err := conn.Read(b); err != nil {
		return true
	}
	return b[0] != '+' && b[0] != '-'
}

// rdConn is a session: one connection to one database.
type rdConn struct {
	client  *goredis.Client
	db      int
	version string

	mu       sync.Mutex
	closed   bool
	readOnly bool
	samples  map[string]sample
}

// hello checks the login and reads the version. A user that may not run
// INFO still connects.
func (c *rdConn) hello(ctx context.Context) error {
	if err := c.client.Ping(ctx).Err(); err != nil {
		return err
	}
	c.version = "unknown"
	info, err := c.client.Info(ctx, "server").Result()
	if err != nil {
		return nil
	}
	fields := map[string]string{}
	for _, line := range strings.Split(info, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), ":"); ok {
			fields[k] = v
		}
	}
	switch {
	case fields["valkey_version"] != "":
		c.version = "Valkey " + fields["valkey_version"]
	case fields["redis_version"] != "":
		c.version = fields["redis_version"]
	}
	return nil
}

func (c *rdConn) schema() string { return "db" + strconv.Itoa(c.db) }

func (c *rdConn) ServerVersion() string { return c.version }
func (c *rdConn) ProcessID() uint32     { return 0 }

func (c *rdConn) IsClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *rdConn) Close(context.Context) error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return c.client.Close()
}

// SetReadOnly: Redis has no read-only session, so the connection keeps
// one, refusing commands that write.
func (c *rdConn) SetReadOnly(_ context.Context, on bool) error {
	c.mu.Lock()
	c.readOnly = on
	c.mu.Unlock()
	return nil
}

// ErrWrites is returned for a command that writes on a read-only
// connection.
var ErrWrites = errors.New("this connection is read-only, and the command may change data")

// Query runs one command.
func (c *rdConn) Query(ctx context.Context, text string, args ...any) (driver.RowStream, error) {
	c.mu.Lock()
	ro := c.readOnly
	c.mu.Unlock()
	return c.query(ctx, text, args, ro)
}

// refused are commands a session cannot run one at a time: they change
// the connection, or keep it for themselves.
var refused = map[string]string{
	"SELECT":      "Rida keeps each connection on its database; to read another, change the connection's Database.",
	"MONITOR":     "Rida does not keep a connection open for MONITOR; use redis-cli.",
	"SUBSCRIBE":   "Rida does not keep subscriptions open; use redis-cli.",
	"PSUBSCRIBE":  "Rida does not keep subscriptions open; use redis-cli.",
	"SSUBSCRIBE":  "Rida does not keep subscriptions open; use redis-cli.",
	"SYNC":        "Rida does not replicate.",
	"PSYNC":       "Rida does not replicate.",
	"QUIT":        "Rida closes the connection when you disconnect.",
	"RESET":       "Rida keeps the connection as it opened it.",
	"HELLO":       "Rida keeps the connection as it opened it.",
	"AUTH":        "Rida logs in with the connection's user and password.",
	"MULTI":       "Rida runs one command at a time, so MULTI and EXEC would not hold together.",
	"EXEC":        "Rida runs one command at a time, so MULTI and EXEC would not hold together.",
	"DISCARD":     "Rida runs one command at a time, so MULTI and EXEC would not hold together.",
	"WATCH":       "Rida runs one command at a time, so WATCH would not hold.",
	"CLIENT KILL": "",
}

func (c *rdConn) query(ctx context.Context, text string, args []any, readOnly bool) (driver.RowStream, error) {
	words, err := parse(text)
	if err != nil {
		return nil, err
	}
	words = bind(words, args)
	name := strings.ToUpper(words[0].text)
	if why, ok := refused[name]; ok && why != "" {
		return nil, fmt.Errorf("%s: %s", name, why)
	}
	kind := commandKind(words)
	if readOnly && kind != policy.KindRead {
		return nil, ErrWrites
	}
	if name == "BROWSE" {
		b, err := parseBrowse(words)
		if err != nil {
			return nil, err
		}
		return c.browse(ctx, b)
	}
	cmd := make([]any, len(words))
	for i, w := range words {
		cmd[i] = w.value()
	}
	v, err := c.client.Do(ctx, cmd...).Result()
	if errors.Is(err, goredis.Nil) {
		v, err = nil, nil
	}
	if err != nil {
		return nil, err
	}
	return reply(name, words, v, kind == policy.KindWrite), nil
}

// commandKind is what the policies say a command does.
func commandKind(words []word) policy.Kind {
	line := words[0].text
	if len(words) > 1 {
		line += " " + words[1].text
	}
	st := policy.ClassifyIn(policy.Redis, line)
	if len(st) != 1 {
		return policy.KindCall
	}
	return st[0].Kind
}

// word is one argument of a command, and whether it was quoted.
type word struct {
	text   string
	quoted bool
	arg    any
	bound  bool
}

func (w word) value() any {
	if w.bound {
		return w.arg
	}
	return w.text
}

// parse reads one command as redis-cli does: words split by spaces, in
// "double quotes" with escapes such as \n and \x41, or 'single quotes'.
// Lines starting with # or // are comments.
func parse(text string) ([]word, error) {
	var line string
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, "//") {
			continue
		}
		if line != "" {
			return nil, errors.New("Rida runs one Redis command at a time: one a line")
		}
		line = l
	}
	if line == "" {
		return nil, errors.New("there is no command to run")
	}
	var out []word
	i := 0
	for i < len(line) {
		for i < len(line) && (line[i] == ' ' || line[i] == '\t' || line[i] == '\r') {
			i++
		}
		if i == len(line) {
			break
		}
		var b strings.Builder
		q := line[i]
		if q != '"' && q != '\'' {
			j := i
			for j < len(line) && line[j] != ' ' && line[j] != '\t' && line[j] != '\r' {
				j++
			}
			out = append(out, word{text: line[i:j]})
			i = j
			continue
		}
		i++
		closed := false
		for i < len(line) && !closed {
			ch := line[i]
			switch {
			case ch == '\\' && i+1 < len(line) && q == '"':
				i++
				switch e := line[i]; e {
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				case 'b':
					b.WriteByte('\b')
				case 'a':
					b.WriteByte('\a')
				case 'x':
					if i+2 < len(line) {
						if n, err := strconv.ParseUint(line[i+1:i+3], 16, 8); err == nil {
							b.WriteByte(byte(n))
							i += 2
							break
						}
					}
					b.WriteByte('x')
				default:
					b.WriteByte(e)
				}
			case ch == '\\' && q == '\'' && i+1 < len(line) && line[i+1] == '\'':
				i++
				b.WriteByte('\'')
			case ch == q:
				closed = true
			default:
				b.WriteByte(ch)
			}
			i++
		}
		if !closed || (i < len(line) && line[i] != ' ' && line[i] != '\t') {
			return nil, errors.New("a quoted argument is not closed, or runs into the next")
		}
		out = append(out, word{text: b.String(), quoted: true})
	}
	return out, nil
}

var placeholder = regexp.MustCompile(`\$(\d+)`)

// bind puts the values of $1, $2… in place: a word that is a placeholder
// becomes its value, and placeholders inside a word its text.
func bind(words []word, args []any) []word {
	if len(args) == 0 {
		return words
	}
	arg := func(s string) (any, bool) {
		n, _ := strconv.Atoi(s)
		if n < 1 || n > len(args) {
			return nil, false
		}
		return args[n-1], true
	}
	for i, w := range words {
		if w.quoted {
			continue
		}
		if m := placeholder.FindStringSubmatch(w.text); m != nil && m[0] == w.text {
			if v, ok := arg(m[1]); ok {
				words[i].arg, words[i].bound, words[i].text = v, true, argText(v)
			}
			continue
		}
		words[i].text = placeholder.ReplaceAllStringFunc(w.text, func(p string) string {
			if v, ok := arg(p[1:]); ok {
				return argText(v)
			}
			return p
		})
	}
	return words
}

func argText(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case *string:
		if x == nil {
			return ""
		}
		return *x
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	}
	return fmt.Sprint(v)
}

// reply turns what a command returned into rows. A write's answer is its
// tag.
func reply(name string, words []word, v any, write bool) driver.RowStream {
	upper := make([]string, len(words))
	for i, w := range words {
		upper[i] = strings.ToUpper(w.text)
	}
	if write && scalar(v) {
		res := driver.Result{Tag: strings.TrimSpace(name + " " + str(cellText(v))), RowsAffected: -1}
		if n, ok := v.(int64); ok {
			res.RowsAffected = n
		}
		return &fixedStream{i: -1, res: res}
	}
	s := &fixedStream{i: -1, res: driver.Result{RowsAffected: -1}}
	add := func(cells ...[]byte) { s.rows = append(s.rows, cells) }
	switch x := v.(type) {
	case map[any]any:
		s.cols = []driver.Column{{Name: "field", Type: "string"}, {Name: "value", Type: kindOf(mapValues(x))}}
		for _, k := range sortedKeys(x) {
			add(cellText(k), cellText(x[k]))
		}
	case []any:
		switch {
		case strings.HasSuffix(name, "SCAN") && len(x) == 2 && scalar(x[0]):
			items, _ := x[1].([]any)
			s.res.Tag = fmt.Sprintf("%s · next cursor %s", name, str(cellText(x[0])))
			switch name {
			case "HSCAN":
				s.cols = []driver.Column{{Name: "field", Type: "string"}, {Name: "value", Type: "string"}}
				pairs(items, add)
			case "ZSCAN":
				s.cols = []driver.Column{{Name: "member", Type: "string"}, {Name: "score", Type: "double"}}
				pairs(items, add)
			default:
				s.cols = []driver.Column{{Name: map[bool]string{true: "key", false: "member"}[name == "SCAN"], Type: "string"}}
				for _, it := range items {
					add(cellText(it))
				}
			}
			return s
		case allPairs(x) && (slices.Contains(upper, "WITHSCORES") || slices.Contains(upper, "WITHVALUES")):
			if slices.Contains(upper, "WITHSCORES") {
				s.cols = []driver.Column{{Name: "member", Type: "string"}, {Name: "score", Type: "double"}}
			} else {
				s.cols = []driver.Column{{Name: "field", Type: "string"}, {Name: "value", Type: "string"}}
			}
			for _, p := range x {
				p := p.([]any)
				add(cellText(p[0]), cellText(p[1]))
			}
		case (name == "HGETALL" || name == "CONFIG") && len(x)%2 == 0 && allScalar(x):
			// RESP2 answers a map as a flat list.
			s.cols = []driver.Column{{Name: "field", Type: "string"}, {Name: "value", Type: "string"}}
			pairs(x, add)
		case len(x) > 0 && allEntries(x):
			// Stream entries: an ID and its fields.
			s.cols = []driver.Column{{Name: "id", Type: "string"}}
			index := map[string]int{}
			var rows [][]string
			for _, e := range x {
				e := e.([]any)
				fv := entryFields(e[1])
				r := make([]string, 1, 1+len(fv)/2)
				r[0] = str(cellText(e[0]))
				for i := 0; i+1 < len(fv); i += 2 {
					f := str(cellText(fv[i]))
					j, ok := index[f]
					if !ok {
						j = len(s.cols)
						index[f] = j
						s.cols = append(s.cols, driver.Column{Name: f, Type: "string"})
					}
					for len(r) <= j {
						r = append(r, "\x00")
					}
					r[j] = str(cellText(fv[i+1]))
				}
				rows = append(rows, r)
			}
			for _, r := range rows {
				cells := make([][]byte, len(s.cols))
				for i := range cells {
					if i < len(r) && r[i] != "\x00" {
						cells[i] = []byte(r[i])
					}
				}
				add(cells...)
			}
		case len(x) > 0 && allMaps(x):
			var names []string
			seen := map[string]bool{}
			for _, m := range x {
				for _, k := range sortedKeys(m.(map[any]any)) {
					if n := str(cellText(k)); !seen[n] {
						seen[n] = true
						names = append(names, n)
					}
				}
			}
			for _, n := range names {
				s.cols = append(s.cols, driver.Column{Name: n, Type: "string"})
			}
			for _, m := range x {
				byName := map[string]any{}
				for k, val := range m.(map[any]any) {
					byName[str(cellText(k))] = val
				}
				cells := make([][]byte, len(names))
				for i, n := range names {
					if val, ok := byName[n]; ok {
						cells[i] = cellText(val)
					}
				}
				add(cells...)
			}
		default:
			s.cols = []driver.Column{{Name: "value", Type: kindOf(x)}}
			for _, it := range x {
				add(cellText(it))
			}
		}
	default:
		s.cols = []driver.Column{{Name: "value", Type: kindOf([]any{v})}}
		add(cellText(v))
	}
	s.res.Tag = fmt.Sprintf("%s %d", name, len(s.rows))
	return s
}

func pairs(items []any, add func(...[]byte)) {
	for i := 0; i+1 < len(items); i += 2 {
		add(cellText(items[i]), cellText(items[i+1]))
	}
}

func scalar(v any) bool {
	switch v.(type) {
	case []any, map[any]any:
		return false
	}
	return true
}

func allScalar(x []any) bool {
	for _, v := range x {
		if !scalar(v) {
			return false
		}
	}
	return true
}

func allPairs(x []any) bool {
	for _, v := range x {
		p, ok := v.([]any)
		if !ok || len(p) != 2 || !scalar(p[0]) || !scalar(p[1]) {
			return false
		}
	}
	return len(x) > 0
}

func allMaps(x []any) bool {
	for _, v := range x {
		if _, ok := v.(map[any]any); !ok {
			return false
		}
	}
	return true
}

// allEntries reports whether x is a stream's entries: each an ID and a
// list of fields and values.
func allEntries(x []any) bool {
	for _, v := range x {
		e, ok := v.([]any)
		if !ok || len(e) != 2 || !scalar(e[0]) || e[1] == nil {
			return false
		}
		if _, ok := e[1].([]any); !ok {
			if _, ok := e[1].(map[any]any); !ok {
				return false
			}
		}
		if id, _ := e[0].(string); !streamID.MatchString(id) {
			return false
		}
	}
	return true
}

var streamID = regexp.MustCompile(`^\d+-\d+$`)

func entryFields(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case map[any]any:
		var out []any
		for _, k := range sortedKeys(x) {
			out = append(out, k, x[k])
		}
		return out
	}
	return nil
}

func mapValues(m map[any]any) []any {
	out := make([]any, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

func sortedKeys(m map[any]any) []any {
	keys := make([]any, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return str(cellText(keys[i])) < str(cellText(keys[j])) })
	return keys
}

// kindOf names the type values share, for a column.
func kindOf(vals []any) string {
	kind := ""
	for _, v := range vals {
		k := "string"
		switch v.(type) {
		case nil:
			continue
		case int64:
			k = "integer"
		case float64:
			k = "double"
		case bool:
			k = "boolean"
		case []any:
			k = "array"
		case map[any]any:
			k = "map"
		}
		if kind != "" && kind != k {
			return "string"
		}
		kind = k
	}
	return cmpOr(kind, "string")
}

// cellText is a value as the grid shows it: nil for none, lists and maps
// as JSON.
func cellText(v any) []byte {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		return []byte(x)
	case int64:
		return []byte(strconv.FormatInt(x, 10))
	case float64:
		return []byte(strconv.FormatFloat(x, 'f', -1, 64))
	case bool:
		return []byte(strconv.FormatBool(x))
	case *big.Int:
		return []byte(x.String())
	case error:
		return []byte(x.Error())
	case []any, map[any]any:
		b, _ := json.Marshal(jsonable(x))
		return b
	}
	return []byte(fmt.Sprint(v))
}

func jsonable(v any) any {
	switch x := v.(type) {
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = jsonable(e)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[str(cellText(k))] = jsonable(e)
		}
		return out
	case *big.Int:
		return x.String()
	case error:
		return x.Error()
	}
	return v
}

func str(b []byte) string { return string(b) }

func cmpOr(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// fixedStream serves rows already read.
type fixedStream struct {
	cols []driver.Column
	rows [][][]byte
	i    int
	res  driver.Result
}

func (s *fixedStream) Columns() []driver.Column { return s.cols }
func (s *fixedStream) Next() bool {
	s.i++
	return s.i < len(s.rows)
}
func (s *fixedStream) Row() [][]byte         { return s.rows[s.i] }
func (s *fixedStream) Err() error            { return nil }
func (s *fixedStream) Result() driver.Result { return s.res }
func (s *fixedStream) Close() error          { return nil }

// QueryReadOnly runs a command that reads, keeping at most maxRows rows.
func (c *rdConn) QueryReadOnly(ctx context.Context, query string, args []any, maxRows int, timeout time.Duration) (cols []driver.Column, rows [][]*string, truncated bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	st, err := c.query(ctx, query, args, true)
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
		r := make([]*string, len(cols))
		for i, v := range st.Row() {
			if v != nil {
				s := string(v)
				r[i] = &s
			}
		}
		rows = append(rows, r)
	}
	return cols, rows, truncated, st.Err()
}

var (
	_ driver.ReadOnlySetter = (*rdConn)(nil)
	_ driver.ReadOnlyConn   = (*rdConn)(nil)
	_ driver.LookupConn     = (*rdConn)(nil)
)
