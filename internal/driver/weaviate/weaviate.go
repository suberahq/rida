// Package weaviate is the Weaviate driver, over its REST and GraphQL API,
// without a library.
//
// Weaviate has no SQL. Its collections are tables, each in the one schema
// Collections, with their properties as columns and an _id column first.
// Statements are GraphQL queries (Get, Aggregate, Explore), which only
// read; a result's first collection becomes rows, nested objects become
// dotted columns, and _additional fields become columns named with an
// underscore: _id, _distance, _vector.
//
// Filter values are bound by the connection, which knows each property's
// type: a placeholder $n after valueRida: takes the value key the
// property's type needs, and after any other value key is written as that
// key's literal.
package weaviate

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/policy"
)

func init() { driver.Register(wvDriver{}) }

// Name is the driver's name.
const Name = "weaviate"

// Collections is the schema every collection is in.
const Collections = "collections"

// requestTimeout bounds Rida's own requests, such as reading the schema.
var requestTimeout = 30 * time.Second

type wvDriver struct{}

func (wvDriver) Name() string { return Name }

func (wvDriver) Info() driver.Info {
	return driver.Info{
		Label:         "Weaviate",
		Order:         40,
		DefaultPort:   8080,
		URLSchemes:    []string{"weaviate"},
		ColumnTypes:   []string{"text", "text[]", "int", "number", "boolean", "date", "uuid", "geoCoordinates", "object", "blob"},
		StructureNote: "Weaviate adds properties to a collection but does not change or drop them.",
		PasswordEnv:   "WEAVIATE_API_KEY",
		QueryLanguage: policy.GraphQL,
		EditLanguage:  "REST",
		QueryNote: "Weaviate has no SQL: statements that read are GraphQL queries, such as " +
			"{ Get { Article(limit: 10, where: {path: [\"words\"], operator: GreaterThan, valueInt: 1000}) { title words _additional { id } } } } " +
			"or { Aggregate { Article { meta { count } } } }. Wherever these instructions say SQL, SELECT or LIMIT, use GraphQL's Get, Aggregate and limit. " +
			"Collections are the tables; filters need the value key of the property's type: valueText, valueInt, valueNumber, valueBoolean or valueDate. " +
			"A collection with tenants is a table for each tenant, named collection/tenant, such as Note/acme; read it with the tenant argument: " +
			"{ Get { Note(tenant: \"acme\", limit: 10) { text } } }. " +
			"Statements that change objects are REST lines: a method, a path and a JSON body, such as " +
			"PATCH /v1/objects/Article/<id> {\"class\": \"Article\", \"properties\": {\"title\": \"New\"}}, " +
			"POST /v1/objects {\"class\": \"Article\", \"properties\": {…}} or DELETE /v1/objects/Article/<id>; " +
			"add ?tenant=acme for a tenant's objects. GET lines read, as GET /v1/objects/Article/<id>.",
		NoDatabase:    true,
		NoUser:        true,
		PasswordLabel: "API key",
	}
}

func (wvDriver) Capabilities() driver.Capabilities {
	return driver.Capabilities{EditRows: true, SearchByMeaning: true, Health: true, Import: true}
}

func (wvDriver) Dialect() driver.Dialect { return dialect{} }

// endpoint is how to reach a server: its base URL and the client.
type endpoint struct {
	base   string
	client *http.Client
	key    string
}

func newEndpoint(cfg driver.ConnConfig, secure bool) (*endpoint, error) {
	port := cfg.Port
	if port == 0 {
		port = 8080
	}
	tr := &http.Transport{Proxy: nil, MaxIdleConns: 4, IdleConnTimeout: 90 * time.Second, ForceAttemptHTTP2: true}
	if cfg.Tunnel != nil {
		t := cfg.Tunnel
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) { return t.Dial(ctx, network, addr) }
	} else {
		d := &net.Dialer{Timeout: 10 * time.Second}
		tr.DialContext = d.DialContext
	}
	scheme := "http"
	if secure {
		tc, err := cfg.TLSConfig()
		if err != nil {
			return nil, err
		}
		tr.TLSClientConfig = tc
		scheme = "https"
	}
	u := url.URL{Scheme: scheme, Host: net.JoinHostPort(cfg.Host, strconv.Itoa(port))}
	return &endpoint{base: u.String(), client: &http.Client{Transport: tr}, key: cfg.Password}, nil
}

// HTTPError is a refusal from the server, by its status.
type HTTPError struct {
	Status  int
	Message string
}

func (e *HTTPError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("Weaviate answered %d %s", e.Status, http.StatusText(e.Status))
	}
	return e.Message
}

// do sends a request and decodes the JSON answer into out.
func (e *endpoint) do(ctx context.Context, method, path string, body any, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, e.base+path, r)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Rida")
	if e.key != "" {
		req.Header.Set("Authorization", "Bearer "+e.key)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return &HTTPError{Status: resp.StatusCode, Message: errorMessage(data)}
	}
	// A DELETE answers without a body.
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode(out)
}

// errorMessage is the message of Weaviate's error body: {"message": …}
// or {"error": [{"message": …}]}.
func errorMessage(data []byte) string {
	var e struct {
		Message string `json:"message"`
		Error   []struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &e) == nil {
		if e.Message != "" {
			return e.Message
		}
		if len(e.Error) > 0 {
			return e.Error[0].Message
		}
	}
	return strings.TrimSpace(string(data))
}

// plainPort reports whether err is TLS spoken to a port that answers in
// plain HTTP.
func plainPort(err error) bool {
	var rh tls.RecordHeaderError
	return errors.As(err, &rh) || strings.Contains(err.Error(), "server gave HTTP response to HTTPS client")
}

func (wvDriver) Open(ctx context.Context, cfg driver.ConnConfig) (driver.Conn, error) {
	secure := cfg.TLS != driver.TLSOff
	ep, err := newEndpoint(cfg, secure)
	if err != nil {
		return nil, err
	}
	c := &wvConn{ep: ep}
	err = c.hello(ctx)
	if err != nil && secure && cfg.TLS == driver.TLSPrefer && plainPort(err) {
		if ep, err = newEndpoint(cfg, false); err != nil {
			return nil, err
		}
		c = &wvConn{ep: ep}
		err = c.hello(ctx)
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}

type wvConn struct {
	ep      *endpoint
	version string

	mu       sync.Mutex
	closed   bool
	readOnly bool
	classes  map[string]class
}

// hello reads the server's version, and its schema, which also checks
// the API key: /v1/meta answers anyone.
func (c *wvConn) hello(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var meta struct {
		Version string `json:"version"`
	}
	if err := c.ep.do(ctx, http.MethodGet, "/v1/meta", nil, &meta); err != nil {
		return err
	}
	c.version = meta.Version
	_, err := c.schema(ctx, true)
	return err
}

func (c *wvConn) ServerVersion() string { return c.version }
func (c *wvConn) ProcessID() uint32     { return 0 }

func (c *wvConn) IsClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *wvConn) Close(context.Context) error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.ep.client.CloseIdleConnections()
	return nil
}

// SetReadOnly refuses REST statements that write; GraphQL only reads.
func (c *wvConn) SetReadOnly(_ context.Context, on bool) error {
	c.mu.Lock()
	c.readOnly = on
	c.mu.Unlock()
	return nil
}

// Query runs a GraphQL query and streams the rows of its first collection.
func (c *wvConn) Query(ctx context.Context, query string, args ...any) (driver.RowStream, error) {
	q := strings.TrimSpace(query)
	if policy.RESTStart.MatchString(q) {
		return c.runREST(ctx, q)
	}
	if !looksGraphQL(q) {
		return nil, errors.New("Weaviate runs GraphQL queries, such as { Get { Article(limit: 10) { title } } }, and REST statements, such as GET /v1/objects/Article/<id>")
	}
	doc, err := c.prepare(ctx, q, args)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data   map[string]json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := c.ep.do(ctx, http.MethodPost, "/v1/graphql", map[string]string{"query": doc}, &resp); err != nil {
		return nil, c.fail(ctx, err)
	}
	sel := firstSelection(doc)
	if len(resp.Errors) > 0 {
		msg := resp.Errors[0].Message
		if strings.Contains(msg, "multi-tenancy enabled, but request was without tenant") {
			msg += fmt.Sprintf(". Name a tenant, as in { Get { %s(tenant: \"…\", limit: 10) { … } } }; Rida lists each tenant as a table, such as %s%s….",
				or(sel.class, "Collection"), or(sel.class, "Collection"), tenantSep)
		}
		return nil, errors.New(msg)
	}
	raw := pick(resp.Data, &sel)
	var objs []map[string]any
	if len(raw) > 0 && string(raw) != "null" {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&objs); err != nil {
			return nil, fmt.Errorf("read the answer: %v", err)
		}
	}
	c.mu.Lock()
	cl := c.classes[sel.class]
	c.mu.Unlock()
	cols, rows := flatten(cl.collapse(sel.fields), objs)
	out := make([]driver.Column, len(cols))
	for i, name := range cols {
		out[i] = driver.Column{Name: name, Type: cl.typeOf(name)}
	}
	return &rowStream{cols: out, rows: rows, i: -1, res: driver.Result{Tag: strings.ToUpper(sel.op), RowsAffected: -1}}, nil
}

// pick finds the rows of the selection in an answer: under the operation
// and the collection, or right under the operation, as Explore's are. When
// the query could not be read it takes the first collection there is.
func pick(data map[string]json.RawMessage, sel *selection) json.RawMessage {
	under := func(op string) (map[string]json.RawMessage, json.RawMessage) {
		raw := data[op]
		if bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) {
			return nil, raw
		}
		var m map[string]json.RawMessage
		json.Unmarshal(raw, &m)
		return m, nil
	}
	if sel.op != "" {
		m, list := under(sel.op)
		if list != nil {
			return list
		}
		if raw, ok := m[sel.key]; ok {
			return raw
		}
	}
	for _, op := range []string{"Get", "Aggregate", "Explore"} {
		m, list := under(op)
		if list != nil {
			*sel = selection{op: op}
			return list
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		if len(keys) > 0 {
			sortStrings(keys)
			*sel = selection{op: op, key: keys[0], class: keys[0]}
			return m[keys[0]]
		}
	}
	return nil
}

// fail is err as the caller should see it.
func (c *wvConn) fail(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// looksGraphQL reports whether a statement is a GraphQL document.
func looksGraphQL(q string) bool {
	toks := lex(q)
	return len(toks) > 0 && (toks[0].text == "{" || toks[0].kind == 'n' && toks[0].text == "query")
}

// QueryReadOnly runs a query, keeping at most maxRows rows: a GraphQL
// query, which only reads, or a REST statement that reads.
func (c *wvConn) QueryReadOnly(ctx context.Context, query string, args []any, maxRows int, timeout time.Duration) (cols []driver.Column, rows [][]*string, truncated bool, err error) {
	if q := strings.TrimSpace(query); policy.RESTStart.MatchString(q) {
		r, err := parseREST(q)
		if err != nil {
			return nil, nil, false, err
		}
		if r.writes() {
			return nil, nil, false, ErrWrites
		}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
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

// Lookup reads rows matching sel, for pickers.
func (c *wvConn) Lookup(ctx context.Context, sel driver.Select) ([]driver.Column, [][]*string, error) {
	q, args, err := dialect{}.SelectRows(sel)
	if err != nil {
		return nil, nil, err
	}
	cols, rows, _, err := c.QueryReadOnly(ctx, q, args, max(sel.Limit, 1), 5*time.Second)
	return cols, rows, err
}

// rowStream serves rows already read.
type rowStream struct {
	cols []driver.Column
	rows [][][]byte
	i    int
	res  driver.Result
}

func (s *rowStream) Columns() []driver.Column { return s.cols }
func (s *rowStream) Next() bool {
	s.i++
	return s.i < len(s.rows)
}
func (s *rowStream) Row() [][]byte         { return s.rows[s.i] }
func (s *rowStream) Err() error            { return nil }
func (s *rowStream) Result() driver.Result { return s.res }
func (s *rowStream) Close() error          { return nil }

// flatten turns objects into rows with the columns fields name, in order:
// nested objects as dotted columns, _additional's as _name, and lists as
// JSON, except a list of references, which is their ids. Without fields
// the columns are the first object's, sorted.
func flatten(fields []string, objs []map[string]any) ([]string, [][][]byte) {
	if len(fields) == 0 && len(objs) > 0 {
		fields = paths("", objs[0])
	}
	cols := make([]string, len(fields))
	for i, f := range fields {
		cols[i] = columnName(f)
	}
	rows := make([][][]byte, len(objs))
	for r, o := range objs {
		row := make([][]byte, len(fields))
		for i, f := range fields {
			row[i] = cell(lookup(o, f))
		}
		rows[r] = row
	}
	return cols, rows
}

// columnName is a field's path as a column: _additional.id is _id.
func columnName(path string) string {
	if rest, ok := strings.CutPrefix(path, "_additional."); ok {
		return "_" + rest
	}
	return path
}

// paths lists an object's leaf paths, sorted, for an answer whose query
// could not be read.
func paths(prefix string, o map[string]any) []string {
	keys := make([]string, 0, len(o))
	for k := range o {
		keys = append(keys, k)
	}
	sortStrings(keys)
	var out []string
	for _, k := range keys {
		if m, ok := o[k].(map[string]any); ok {
			out = append(out, paths(prefix+k+".", m)...)
			continue
		}
		out = append(out, prefix+k)
	}
	return out
}

func lookup(o map[string]any, path string) any {
	var v any = o
	for _, p := range strings.Split(path, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[p]
	}
	return v
}

// cell writes a value as text; nil is NULL.
func cell(v any) []byte {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		return []byte(x)
	case json.Number:
		return []byte(x.String())
	case bool:
		return strconv.AppendBool(nil, x)
	case []any:
		if ids, ok := refIDs(x); ok {
			return []byte(strings.Join(ids, ", "))
		}
	}
	b, _ := json.Marshal(v)
	return b
}

// refIDs reads a list of references selected by their ids alone.
func refIDs(list []any) ([]string, bool) {
	if len(list) == 0 {
		return nil, false
	}
	var ids []string
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok || len(m) != 1 {
			return nil, false
		}
		add, ok := m["_additional"].(map[string]any)
		if !ok || len(add) != 1 {
			return nil, false
		}
		id, ok := add["id"].(string)
		if !ok {
			return nil, false
		}
		ids = append(ids, id)
	}
	return ids, true
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// ServerLog: Weaviate's log is its process's output, not read over the API.
func (c *wvConn) ServerLog(context.Context, driver.LogCursor, int64) (driver.LogChunk, error) {
	return driver.LogChunk{}, errors.ErrUnsupported
}

var (
	_ driver.Conn           = (*wvConn)(nil)
	_ driver.ReadOnlyConn   = (*wvConn)(nil)
	_ driver.LookupConn     = (*wvConn)(nil)
	_ driver.ReadOnlySetter = (*wvConn)(nil)
)
