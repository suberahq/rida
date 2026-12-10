package weaviate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/policy"
)

// ErrWrites is returned for a REST statement that writes on a read-only
// session.
var ErrWrites = errors.New("this connection is read-only, and the statement may change data")

// rest is a REST statement: METHOD /v1/path, then a JSON body.
type rest struct {
	method, path string
	body         json.RawMessage
}

func parseREST(text string) (rest, error) {
	line, body, _ := strings.Cut(strings.TrimSpace(text), "\n")
	f := strings.Fields(line)
	if len(f) < 2 || !policy.RESTStart.MatchString(line) {
		return rest{}, errors.New("a REST statement starts with a method and a path, such as GET /v1/objects/Article/<id>")
	}
	r := rest{method: f[0], path: f[1]}
	if len(f) > 2 {
		body = strings.Join(f[2:], " ") + "\n" + body
	}
	if !strings.HasPrefix(r.path, "/v1/") {
		return r, errors.New("Weaviate's REST paths start with /v1/, such as /v1/objects")
	}
	if b := strings.TrimSpace(body); b != "" {
		if !json.Valid([]byte(b)) {
			return r, errors.New("the body after the path is not valid JSON")
		}
		var buf bytes.Buffer
		_ = json.Compact(&buf, []byte(b))
		r.body = buf.Bytes()
	}
	return r, nil
}

// writes reports whether a REST statement may change anything.
func (r rest) writes() bool {
	st := policy.ClassifyIn(policy.GraphQL, r.method+" "+r.path)
	return len(st) != 1 || st[0].Changes()
}

// line is the statement as one line, as Rida writes it back.
func (r rest) line() string {
	if len(r.body) == 0 {
		return r.method + " " + r.path
	}
	return r.method + " " + r.path + " " + string(r.body)
}

// runREST sends a REST statement and shows its answer as rows: objects
// as the grid shows them, anything else by its top-level keys.
func (c *wvConn) runREST(ctx context.Context, text string) (driver.RowStream, error) {
	r, err := parseREST(text)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	ro := c.readOnly
	c.mu.Unlock()
	if ro && r.writes() {
		return nil, ErrWrites
	}
	var body any
	if len(r.body) > 0 {
		body = r.body
	}
	var out json.RawMessage
	if err := c.ep.do(ctx, r.method, r.path, body, &out); err != nil {
		return nil, c.fail(ctx, err)
	}
	res := driver.Result{Tag: r.method, RowsAffected: -1}
	if r.writes() {
		res.RowsAffected = 1
		if strings.HasPrefix(r.path, "/v1/batch/") {
			res.RowsAffected = batchCount(out)
		}
		if strings.HasPrefix(r.path, "/v1/schema") {
			c.mu.Lock()
			c.classes = nil
			c.mu.Unlock()
		}
	}
	cols, rows := answerRows(out)
	cs := make([]driver.Column, len(cols))
	for i, n := range cols {
		cs[i] = driver.Column{Name: n}
	}
	return &rowStream{cols: cs, rows: rows, i: -1, res: res}, nil
}

// batchCount is how many objects a batch answer says it changed.
func batchCount(raw json.RawMessage) int64 {
	var list []any
	if json.Unmarshal(raw, &list) == nil {
		return int64(len(list))
	}
	var del struct {
		Results struct {
			Successful int64 `json:"successful"`
		} `json:"results"`
	}
	if json.Unmarshal(raw, &del) == nil {
		return del.Results.Successful
	}
	return -1
}

// answerRows are an answer's rows: the objects of a list, an object, or
// the answer's own keys.
func answerRows(raw json.RawMessage) ([]string, [][][]byte) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return []string{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return []string{"answer"}, [][][]byte{{raw}}
	}
	var objs []map[string]any
	switch x := v.(type) {
	case map[string]any:
		if list, ok := x["objects"].([]any); ok {
			for _, o := range list {
				if m, ok := o.(map[string]any); ok {
					objs = append(objs, m)
				}
			}
		} else {
			objs = []map[string]any{x}
		}
	case []any:
		for _, o := range x {
			if m, ok := o.(map[string]any); ok {
				objs = append(objs, m)
			}
		}
	}
	if len(objs) == 0 {
		return []string{"answer"}, [][][]byte{{cell(v)}}
	}
	// An object's properties are its columns, after its id and class.
	var cols []string
	seen := map[string]bool{}
	add := func(n string) {
		if !seen[n] {
			seen[n] = true
			cols = append(cols, n)
		}
	}
	for _, k := range []string{"id", "class", "tenant"} {
		for _, o := range objs {
			if _, ok := o[k]; ok {
				add(k)
				break
			}
		}
	}
	var props, rest []string
	for _, o := range objs {
		if p, ok := o["properties"].(map[string]any); ok {
			for k := range p {
				props = append(props, k)
			}
		}
		for k := range o {
			if k != "properties" && k != "vector" && k != "vectors" {
				rest = append(rest, k)
			}
		}
	}
	sort.Strings(props)
	sort.Strings(rest)
	for _, k := range props {
		add(k)
	}
	for _, k := range rest {
		add(k)
	}
	rows := make([][][]byte, len(objs))
	for i, o := range objs {
		p, _ := o["properties"].(map[string]any)
		row := make([][]byte, len(cols))
		for j, k := range cols {
			if v, ok := o[k]; ok {
				row[j] = cell(v)
			} else if v, ok := p[k]; ok {
				row[j] = cell(v)
			}
		}
		rows[i] = row
	}
	return cols, rows
}
