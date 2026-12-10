package weaviate

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// An import adds each row as an object of the collection, or of a tenant
// for a tenant's table, its values written as their properties' types.
// Rows with an _id already there are skipped or update the object. Rows
// without one get a new id from Rida and go in by batch; rows with one go
// in one at a time, since a batch would replace an object another session
// added meanwhile. Weaviate has no transactions, so a failure keeps what
// came before, and the undo script deletes the objects added and writes
// updated ones back whole.

// importBatch is how many objects one batch request writes, and
// existsBatch how many ids one query looks for.
const (
	importBatch = 200
	existsBatch = 500
)

// importPlan is a checked import.
type importPlan struct {
	check driver.ImportCheck
	// objs are each row's object; ids are given only where imported.
	objs []object
	bad  map[int]bool
}

func (c *wvConn) CheckImport(ctx context.Context, o driver.Object, in driver.ImportRows) (driver.ImportCheck, error) {
	p, err := c.checkImport(ctx, o, in)
	return p.check, err
}

func (c *wvConn) checkImport(ctx context.Context, o driver.Object, in driver.ImportRows) (*importPlan, error) {
	p := &importPlan{bad: map[int]bool{}}
	ch := &p.check
	*ch = driver.ImportCheck{Problems: []driver.RowProblem{}, Missing: []string{}, Duplicates: map[int]int{},
		Existing: map[int]string{}, Triggers: []string{}, Preview: [][]*string{}}
	cl, err := c.class(ctx, o.Name)
	if err != nil {
		return p, err
	}
	collection, tenant := splitName(o.Name)
	if cl.MultiTenancyConfig.Enabled && tenant == "" {
		return p, errors.New("this collection keeps objects per tenant; import into a tenant's table")
	}
	props := make([]property, len(in.Columns))
	seen := map[string]bool{}
	for j, col := range in.Columns {
		if seen[col] {
			return p, fmt.Errorf("%s is imported twice", col)
		}
		seen[col] = true
		if col == "_id" {
			continue
		}
		pr, ok := cl.prop(col)
		if !ok {
			return p, fmt.Errorf("the collection has no property %s; add it in the structure first", col)
		}
		props[j] = pr
	}
	if len(in.Columns) == 0 {
		return p, errors.New("no columns are imported")
	}
	if seen["_id"] {
		ch.Match = []string{"_id"}
	}

	p.objs = make([]object, len(in.Rows))
	for i, r := range in.Rows {
		if len(r) != len(in.Columns) {
			return p, fmt.Errorf("row %d has %d values for %d columns", i+1, len(r), len(in.Columns))
		}
		obj := object{Class: collection, Tenant: tenant, Properties: map[string]json.RawMessage{}}
		for j, col := range in.Columns {
			v := r[j]
			if v == nil {
				continue
			}
			if col == "_id" {
				if !uuidText.MatchString(*v) {
					ch.Problems = append(ch.Problems, driver.RowProblem{Change: i, Column: col, Message: fmt.Sprintf("%q is not a UUID, which an object's id must be", *v)})
					p.bad[i] = true
					continue
				}
				obj.ID = strings.ToLower(*v)
				continue
			}
			raw, err := propValue(props[j], *v)
			if err != nil {
				ch.Problems = append(ch.Problems, driver.RowProblem{Change: i, Column: col, Message: err.Error()})
				p.bad[i] = true
				continue
			}
			obj.Properties[col] = raw
		}
		p.objs[i] = obj
	}

	if ch.Match != nil {
		first := map[string]int{}
		var ids []string
		for i, obj := range p.objs {
			if p.bad[i] || obj.ID == "" {
				continue
			}
			if j, dup := first[obj.ID]; dup {
				ch.Duplicates[i] = j
				continue
			}
			first[obj.ID] = i
			ids = append(ids, obj.ID)
		}
		there, err := c.existingIDs(ctx, collection, tenant, ids)
		if err != nil {
			return p, err
		}
		for id := range there {
			ch.Existing[first[id]] = "_id " + id
		}
	}
	for i, obj := range p.objs {
		if len(ch.Preview) == 5 {
			break
		}
		_, dup := ch.Duplicates[i]
		_, exists := ch.Existing[i]
		if p.bad[i] || dup || exists {
			continue
		}
		row := make([]*string, len(in.Columns))
		for j, col := range in.Columns {
			if col == "_id" {
				if obj.ID != "" {
					id := obj.ID
					row[j] = &id
				}
				continue
			}
			row[j] = cellOf(props[j], obj.Properties[col])
		}
		ch.Preview = append(ch.Preview, row)
	}
	return p, nil
}

// existingIDs are the ids among ids that objects of the collection have.
func (c *wvConn) existingIDs(ctx context.Context, collection, tenant string, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	for at := 0; at < len(ids); at += existsBatch {
		chunk := ids[at:min(at+existsBatch, len(ids))]
		quoted := make([]string, len(chunk))
		for k, id := range chunk {
			quoted[k] = quote(id)
		}
		args := ""
		if tenant != "" {
			args = "tenant: " + quote(tenant) + ", "
		}
		q := "{ Get { " + collection + "(" + args + "limit: " + fmt.Sprint(len(chunk)) +
			", where: {path: [\"id\"], operator: ContainsAny, valueText: [" + strings.Join(quoted, ", ") + "]}) { _additional { id } } } }"
		cols, rows, _, err := c.QueryReadOnly(ctx, q, nil, len(chunk), 30*time.Second)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			for k, col := range cols {
				if col.Name == "_id" && r[k] != nil {
					out[strings.ToLower(*r[k])] = true
				}
			}
		}
	}
	return out, nil
}

// newUUID is a random (version 4) UUID.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func (c *wvConn) ApplyImport(ctx context.Context, o driver.Object, in driver.ImportRows, _ driver.ImportOptions) (driver.ImportResult, error) {
	res := driver.ImportResult{Undo: []string{}}
	if c.readOnly {
		return res, ErrWrites
	}
	p, err := c.checkImport(ctx, o, in)
	res.Check = p.check
	if err != nil {
		return res, err
	}
	check := p.check
	if in.OnMatch == driver.ImportStop && len(check.Existing) > 0 {
		return res, driver.ErrImportMatches
	}
	collection, tenant := splitName(o.Name)
	var updates, singles, batched []int
	for i := range in.Rows {
		_, dup := check.Duplicates[i]
		_, exists := check.Existing[i]
		switch {
		case p.bad[i] || dup || exists && in.OnMatch != driver.ImportUpdate:
		case exists:
			updates = append(updates, i)
		case p.objs[i].ID != "":
			singles = append(singles, i)
		default:
			batched = append(batched, i)
		}
	}
	if len(updates)+len(singles)+len(batched) == 0 {
		return res, driver.ErrImportNothing
	}
	res.Statement = "POST /v1/batch/objects {\"objects\": [{\"class\": " + quote(collection) + ", \"properties\": {…}}, …]}"
	var added []string
	var restore []string // PUT lines writing updated objects back
	fail := func(err error, rest ...[]int) (driver.ImportResult, error) {
		res.Failed = c.fail(ctx, err)
		for _, r := range rest {
			res.FailedRows = append(res.FailedRows, r...)
		}
		res.Undo = importUndo(collection, tenant, added, restore)
		return res, res.Failed
	}

	for u, i := range updates {
		obj := p.objs[i]
		before, err := c.get(ctx, collection, tenant, obj.ID)
		if err != nil {
			return fail(err, updates[u:], singles, batched)
		}
		if before == nil {
			// Deleted since the check: add it instead.
			singles = append(singles, i)
			continue
		}
		path := objectPath(collection, tenant, obj.ID, false)
		if len(obj.Properties) > 0 {
			body, _ := json.Marshal(object{Class: collection, ID: obj.ID, Tenant: tenant, Properties: obj.Properties})
			if err := c.ep.do(ctx, http.MethodPatch, path, json.RawMessage(body), nil); err != nil {
				return fail(err, updates[u:], singles, batched)
			}
			restore = append(restore, rest{method: http.MethodPut, path: path, body: before.whole()}.line())
		}
		res.Updated = append(res.Updated, i)
	}

	for s, i := range singles {
		body, _ := json.Marshal(p.objs[i])
		err := c.ep.do(ctx, http.MethodPost, "/v1/objects", json.RawMessage(body), nil)
		var he *HTTPError
		switch {
		case err == nil:
			res.Added = append(res.Added, i)
			added = append(added, p.objs[i].ID)
		case errors.As(err, &he) && he.Status == http.StatusUnprocessableEntity && strings.Contains(strings.ToLower(he.Error()), "already exists"):
			res.Conflicts = append(res.Conflicts, i)
		default:
			return fail(fmt.Errorf("row %d: %w", i+1, err), singles[s:], batched)
		}
	}

	for at := 0; at < len(batched); at += importBatch {
		chunk := batched[at:min(at+importBatch, len(batched))]
		objs := make([]object, len(chunk))
		for b, i := range chunk {
			p.objs[i].ID = newUUID()
			objs[b] = p.objs[i]
		}
		var answer []struct {
			ID     string `json:"id"`
			Result struct {
				Errors *struct {
					Error []struct {
						Message string `json:"message"`
					} `json:"error"`
				} `json:"errors"`
			} `json:"result"`
		}
		if err := c.ep.do(ctx, http.MethodPost, "/v1/batch/objects", map[string]any{"objects": objs}, &answer); err != nil {
			// The batch's outcome is unknown: count none of it.
			return fail(err, batched[at:])
		}
		failed := map[string]string{}
		for _, a := range answer {
			if a.Result.Errors != nil && len(a.Result.Errors.Error) > 0 {
				failed[a.ID] = a.Result.Errors.Error[0].Message
			}
		}
		var stop error
		var stopped []int
		for _, i := range chunk {
			if msg, bad := failed[p.objs[i].ID]; bad {
				if stop == nil {
					stop = fmt.Errorf("row %d: %s", i+1, msg)
				}
				stopped = append(stopped, i)
				continue
			}
			res.Added = append(res.Added, i)
			added = append(added, p.objs[i].ID)
		}
		if stop != nil {
			return fail(stop, stopped, batched[at+len(chunk):])
		}
	}
	res.Undo = importUndo(collection, tenant, added, restore)
	return res, nil
}

// importUndo writes updated objects back whole, then deletes the added
// ones, a few hundred per statement.
func importUndo(collection, tenant string, added, restore []string) []string {
	out := append([]string{}, restore...)
	path := "/v1/batch/objects"
	if tenant != "" {
		path += "?tenant=" + url.QueryEscape(tenant)
	}
	for at := 0; at < len(added); at += existsBatch {
		ids := added[at:min(at+existsBatch, len(added))]
		body, _ := json.Marshal(map[string]any{"match": map[string]any{"class": collection,
			"where": map[string]any{"path": []string{"id"}, "operator": "ContainsAny", "valueTextArray": ids}}})
		out = append(out, rest{method: http.MethodDelete, path: path, body: body}.line())
	}
	return out
}
