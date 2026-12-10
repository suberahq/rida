package weaviate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// The grid edits an object's properties, adds objects and deletes them,
// with the REST statements a query tab runs too. Weaviate has no
// conditional writes, so Rida reads each object again just before
// changing it and leaves it alone if it changed since the grid read it.
// The undo script writes each object back whole, with its vectors.
// Weaviate changes one object at a time, so a commit that fails part way
// keeps the changes before it.

// uuidText is an object's id.
var uuidText = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// object is an object as GET /v1/objects returns it, with its vectors.
type object struct {
	Class      string                     `json:"class"`
	ID         string                     `json:"id"`
	Tenant     string                     `json:"tenant,omitempty"`
	Properties map[string]json.RawMessage `json:"properties"`
	Vector     json.RawMessage            `json:"vector,omitempty"`
	Vectors    json.RawMessage            `json:"vectors,omitempty"`
	Updated    json.Number                `json:"lastUpdateTimeUnix,omitempty"`
}

// whole is the object as a body that puts it back: properties and
// vectors, without the times Weaviate sets.
func (o object) whole() json.RawMessage {
	w := o
	w.Updated = ""
	if w.Properties == nil {
		w.Properties = map[string]json.RawMessage{}
	}
	if string(w.Vectors) == "{}" || string(w.Vectors) == "null" {
		w.Vectors = nil
	}
	b, _ := json.Marshal(w)
	return b
}

func (o object) hasVector() bool {
	return (len(o.Vector) > 0 && string(o.Vector) != "[]" && string(o.Vector) != "null") ||
		(len(o.Vectors) > 0 && string(o.Vectors) != "{}" && string(o.Vectors) != "null")
}

// objectPath is an object's REST path, in its tenant.
func objectPath(collection, tenant, id string, include bool) string {
	p := "/v1/objects/" + url.PathEscape(collection) + "/" + url.PathEscape(id)
	q := url.Values{}
	if tenant != "" {
		q.Set("tenant", tenant)
	}
	if include {
		q.Set("include", "vector")
	}
	if len(q) > 0 {
		p += "?" + q.Encode()
	}
	return p
}

// get reads an object with its vectors; nil when it is gone.
func (c *wvConn) get(ctx context.Context, collection, tenant, id string) (*object, error) {
	var o object
	err := c.ep.do(ctx, "GET", objectPath(collection, tenant, id, true), nil, &o)
	var he *HTTPError
	if errors.As(err, &he) && he.Status == 404 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &o, nil
}

// cellOf is a property's value as the grid shows it: a reference as the
// ids it points to.
func cellOf(p property, raw json.RawMessage) *string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&v) != nil {
		return nil
	}
	if p.isRef() {
		list, _ := v.([]any)
		var ids []string
		for _, r := range list {
			m, _ := r.(map[string]any)
			b, _ := m["beacon"].(string)
			ids = append(ids, b[strings.LastIndex(b, "/")+1:])
		}
		if len(ids) == 0 {
			return nil
		}
		s := strings.Join(ids, ", ")
		return &s
	}
	s := string(cell(v))
	return &s
}

// propValue turns text from the grid into the JSON a property holds.
func propValue(p property, s string) (json.RawMessage, error) {
	t := strings.TrimSpace(s)
	quoted := func(v string) json.RawMessage { b, _ := json.Marshal(v); return b }
	if p.isRef() {
		if len(p.DataType) != 1 {
			return nil, errors.New("A reference to several collections is changed with a statement")
		}
		var refs []map[string]string
		for _, id := range strings.Split(t, ",") {
			if id = strings.TrimSpace(id); id != "" {
				if !uuidText.MatchString(id) {
					return nil, fmt.Errorf("%q is not an object's id", id)
				}
				refs = append(refs, map[string]string{"beacon": "weaviate://localhost/" + p.DataType[0] + "/" + id})
			}
		}
		b, _ := json.Marshal(refs)
		return b, nil
	}
	switch typ := p.typeName(); typ {
	case "text", "string", "blob":
		return quoted(s), nil
	case "uuid":
		if !uuidText.MatchString(t) {
			return nil, fmt.Errorf("%q is not a UUID", s)
		}
		return quoted(t), nil
	case "date":
		if _, err := time.Parse(time.RFC3339Nano, t); err != nil {
			return nil, fmt.Errorf("%q is not a date and time, such as 2026-03-01T09:30:00Z", s)
		}
		return quoted(t), nil
	case "int":
		var n json.Number
		if json.Unmarshal([]byte(t), &n) != nil || strings.ContainsAny(t, ".eE") {
			return nil, fmt.Errorf("%q is not a whole number", s)
		}
		return json.RawMessage(t), nil
	case "number":
		var n json.Number
		if json.Unmarshal([]byte(t), &n) != nil {
			return nil, fmt.Errorf("%q is not a number", s)
		}
		return json.RawMessage(t), nil
	case "boolean":
		if t != "true" && t != "false" {
			return nil, fmt.Errorf("%q is not true or false", s)
		}
		return json.RawMessage(t), nil
	default:
		// Lists, objects, coordinates and phone numbers are JSON.
		open := "{"
		if strings.HasSuffix(typ, "[]") {
			open = "["
		}
		if !json.Valid([]byte(t)) || !strings.HasPrefix(t, open) {
			if open == "[" {
				return nil, fmt.Errorf("A %s is written as a JSON list: [ … ]", typ)
			}
			return nil, fmt.Errorf("A %s is written as a JSON object: { … }", typ)
		}
		var buf bytes.Buffer
		_ = json.Compact(&buf, []byte(t))
		return buf.Bytes(), nil
	}
}

// objChange is a change read against its object.
type objChange struct {
	stmt    rest
	before  *object
	updated json.Number
	path    string
}

func (c *wvConn) prepareObjects(ctx context.Context, o driver.Object, changes []driver.RowChange) (driver.RowsPlan, []objChange, class, error) {
	p := driver.RowsPlan{Statements: []string{}, Problems: []driver.RowProblem{}, Triggers: []string{}, Effects: []string{}}
	cl, err := c.class(ctx, o.Name)
	if err != nil {
		return p, nil, cl, err
	}
	collection, tenant := splitName(o.Name)
	if cl.MultiTenancyConfig.Enabled && tenant == "" {
		return p, nil, cl, errors.New("this collection keeps objects per tenant; open a tenant's table to edit them")
	}
	out := make([]objChange, len(changes))
	for i, ch := range changes {
		problem := func(col, msg string) {
			p.Problems = append(p.Problems, driver.RowProblem{Change: i, Column: col, Message: msg})
		}
		props := map[string]json.RawMessage{}
		var removed []string
		// A merge adds references to those there, so changing one
		// replaces the object, as clearing a property does.
		replace := false
		for _, f := range sortedKeys(ch.Values) {
			v := ch.Values[f]
			if f == "_id" {
				if ch.Kind != driver.RowInsert {
					problem(f, "An object's id cannot change; add a copy with the new id and delete this one")
				}
				continue
			}
			if strings.HasPrefix(f, "_") {
				// _distance and the like: Weaviate works them out.
				problem(f, f+" is worked out by Weaviate, not kept in the object, so it cannot be changed")
				continue
			}
			pr, ok := cl.prop(f)
			if !ok {
				problem(f, "The collection has no property "+f+"; add it in the structure first")
				continue
			}
			if v == nil {
				removed = append(removed, f)
				continue
			}
			raw, err := propValue(pr, *v)
			if err != nil {
				problem(f, err.Error())
				continue
			}
			props[f] = raw
			replace = replace || pr.isRef()
		}
		oc := &out[i]
		switch ch.Kind {
		case driver.RowInsert:
			body := object{Class: collection, Tenant: tenant, Properties: props}
			if id := ch.Values["_id"]; id != nil && strings.TrimSpace(*id) != "" {
				if !uuidText.MatchString(strings.TrimSpace(*id)) {
					problem("_id", fmt.Sprintf("%q is not a UUID", *id))
				}
				body.ID = strings.ToLower(strings.TrimSpace(*id))
			}
			b, _ := json.Marshal(body)
			oc.stmt = rest{method: "POST", path: "/v1/objects", body: b}
		case driver.RowUpdate, driver.RowDelete:
			id := ch.Key["_id"]
			if id == "" {
				return p, nil, cl, driver.ErrNoPrimaryKey
			}
			cur, err := c.get(ctx, collection, tenant, id)
			if err != nil {
				return p, nil, cl, err
			}
			oc.path = objectPath(collection, tenant, id, false)
			if cur == nil {
				problem("", "No object has this id any more; it was deleted since it was read")
				oc.stmt = rest{method: "DELETE", path: oc.path}
				break
			}
			oc.before, oc.updated = cur, cur.Updated
			check := ch.Original
			if ch.Kind == driver.RowUpdate {
				check = map[string]*string{}
				for f := range ch.Values {
					if was, ok := ch.Original[f]; ok {
						check[f] = was
					}
				}
			}
			for f, was := range check {
				pr, ok := cl.prop(f)
				if !ok {
					continue
				}
				if !same(cellOf(pr, cur.Properties[f]), was) {
					problem("", "The object was changed since it was read; read it again to edit it")
					break
				}
			}
			if ch.Kind == driver.RowDelete {
				oc.stmt = rest{method: "DELETE", path: oc.path}
				break
			}
			if len(removed) == 0 && !replace {
				// A merge changes only the properties given.
				b, _ := json.Marshal(object{Class: collection, Tenant: tenant, ID: cur.ID, Properties: props})
				oc.stmt = rest{method: "PATCH", path: oc.path, body: b}
				break
			}
			// Clearing a property or changing a reference replaces the
			// object whole, keeping its vectors.
			next := *cur
			next.Properties = map[string]json.RawMessage{}
			for k, v := range cur.Properties {
				next.Properties[k] = v
			}
			for k, v := range props {
				next.Properties[k] = v
			}
			for _, k := range removed {
				delete(next.Properties, k)
			}
			oc.stmt = rest{method: "PUT", path: oc.path, body: next.whole()}
		default:
			return p, nil, cl, fmt.Errorf("unknown change %q", ch.Kind)
		}
		p.Statements = append(p.Statements, oc.stmt.line())
	}
	return p, out, cl, nil
}

func same(a, b *string) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

func sortedKeys(m map[string]*string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (c *wvConn) CheckRows(ctx context.Context, o driver.Object, changes []driver.RowChange) (driver.RowsPlan, error) {
	p, _, _, err := c.prepareObjects(ctx, o, changes)
	return p, err
}

// ApplyRows sends the changes one by one, each after reading its object
// again.
func (c *wvConn) ApplyRows(ctx context.Context, o driver.Object, changes []driver.RowChange, _ time.Duration) (driver.RowsResult, error) {
	res := driver.RowsResult{Undo: []string{}}
	p, prep, cl, err := c.prepareObjects(ctx, o, changes)
	res.Plan = p
	if err != nil {
		return res, err
	}
	if len(p.Problems) > 0 {
		return res, driver.ErrRowProblems
	}
	collection, tenant := splitName(o.Name)
	var undo []string
	exact := true
	partly := func(i int, err error) (driver.RowsResult, error) {
		res.Undo = reversed(undo)
		if !exact {
			res.Applied = nil
		}
		return res, &driver.RowError{Change: i, Err: err, Saved: i}
	}
	cells := func(obj *object, names []string) map[string]*string {
		out := map[string]*string{}
		for _, n := range names {
			if n == "_id" {
				if obj != nil {
					id := obj.ID
					out[n] = &id
				}
				continue
			}
			pr, ok := cl.prop(n)
			if ok && obj != nil {
				out[n] = cellOf(pr, obj.Properties[n])
			} else {
				out[n] = nil
			}
		}
		return out
	}
	for i, ch := range changes {
		oc := prep[i]
		if oc.before != nil {
			now, err := c.get(ctx, collection, tenant, oc.before.ID)
			if err != nil {
				return partly(i, err)
			}
			if now == nil || now.Updated != oc.updated {
				return partly(i, driver.ErrRowChanged)
			}
		}
		var answer object
		if err := c.ep.do(ctx, oc.stmt.method, oc.stmt.path, oc.stmt.body, &answer); err != nil {
			return partly(i, c.fail(ctx, err))
		}
		cols := append(sortedKeys(ch.Values), sortedKeys(ch.Original)...)
		switch ch.Kind {
		case driver.RowInsert:
			undo = append(undo, rest{method: "DELETE", path: objectPath(collection, tenant, answer.ID, false)}.line())
			after, _ := c.get(ctx, collection, tenant, answer.ID)
			res.Applied = append(res.Applied, driver.RowChange{Kind: driver.RowInsert, Key: map[string]string{"_id": answer.ID},
				Values: cells(after, append(cols, "_id"))})
		case driver.RowUpdate:
			undo = append(undo, rest{method: "PUT", path: oc.path, body: oc.before.whole()}.line())
			after, _ := c.get(ctx, collection, tenant, oc.before.ID)
			changed := sortedKeys(ch.Values)
			res.Applied = append(res.Applied, driver.RowChange{Kind: driver.RowUpdate, Key: ch.Key,
				Values: cells(after, changed), Original: cells(oc.before, changed)})
		case driver.RowDelete:
			undo = append(undo, rest{method: "POST", path: "/v1/objects", body: oc.before.whole()}.line())
			names := []string{"_id"}
			for _, pr := range cl.Properties {
				names = append(names, pr.Name)
			}
			// Its cells cannot hold its vectors, so only the undo script
			// puts it back whole.
			exact = exact && !oc.before.hasVector()
			res.Applied = append(res.Applied, driver.RowChange{Kind: driver.RowDelete, Key: ch.Key, Values: cells(oc.before, names)})
		}
	}
	res.Undo = reversed(undo)
	if !exact {
		res.Applied = nil
	}
	return res, nil
}

func reversed(s []string) []string {
	out := make([]string, len(s))
	for i, v := range s {
		out[len(s)-1-i] = v
	}
	return out
}
