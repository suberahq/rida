package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/policy"
)

// maxDiffRows is how many changed rows a dry run reads back. A write that
// changes more is reviewed by its count alone.
const maxDiffRows = 10000

// keyChunk is how many keys one lookup reads.
const keyChunk = 200

// RowDiff is what a write did to each row in a dry run, read back with
// RETURNING and, for an update, the rows as they were.
type RowDiff struct {
	Table driver.Object `json:"table"`
	Verb  string        `json:"verb"`
	// Key is the table's primary key, which identifies each row.
	Key []string `json:"key"`
	// Columns are the columns the write changes: those that differ in any
	// row for an update, every column for an insert or a delete.
	Columns []string `json:"columns"`
	// Changes are the rows: Key, Values (after: the changed columns of an
	// update, every column of an insert) and Original (before, every
	// column, for an update or a delete).
	Changes []driver.RowChange `json:"changes"`
	// Complete is true when Changes holds every row the write changed.
	Complete bool `json:"complete"`
}

// ErrNotDiffable says why a write's rows cannot be read back.
type ErrNotDiffable struct{ Why string }

func (e *ErrNotDiffable) Error() string { return e.Why }

// ErrReviewStale is returned by RunReviewed when the write would change
// other rows than the dry run that was reviewed; nothing changed.
var ErrReviewStale = errors.New("the rows it changes are no longer the ones reviewed, so nothing changed; review it again")

// SetAgent marks a session as an agent's: every statement it runs
// follows its policy's rule for AI.
func (m *Manager) SetAgent(sessionID string) {
	m.pol.mu.Lock()
	defer m.pol.mu.Unlock()
	if m.pol.agents == nil {
		m.pol.agents = map[string]bool{}
	}
	m.pol.agents[sessionID] = true
}

// forget drops what policies remember about a closed session.
func (m *Manager) forgetPolicy(sessionID string) {
	m.pol.mu.Lock()
	defer m.pol.mu.Unlock()
	delete(m.pol.agents, sessionID)
	delete(m.pol.proposed, sessionID)
}

// target is the table a write changes: its primary key, and the columns
// a row cannot be inserted with (generated, or identity always).
type target struct {
	policy.Target
	obj      driver.Object
	key      []string
	readOnly map[string]bool
}

// diffTarget is the table sql writes and its primary key, read on c.
func diffTarget(ctx context.Context, c driver.Conn, st policy.Statement) (target, error) {
	tg := target{readOnly: map[string]bool{}}
	t, o, key, err := findTarget(ctx, c, st, tg.readOnly)
	tg.Target, tg.obj, tg.key = t, o, key
	return tg, err
}

func findTarget(ctx context.Context, c driver.Conn, st policy.Statement, readOnly map[string]bool) (policy.Target, driver.Object, []string, error) {
	t, ok := st.Target()
	if !ok {
		return t, driver.Object{}, nil, &ErrNotDiffable{"Only a plain INSERT, UPDATE or DELETE without RETURNING shows its rows."}
	}
	objs, err := c.Objects(ctx)
	if err != nil {
		return t, driver.Object{}, nil, err
	}
	var o driver.Object
	found := false
	for _, x := range objs {
		if x.Kind != driver.KindTable || x.Name != t.Name || (t.Schema != "" && x.Schema != t.Schema) {
			continue
		}
		if !found || x.Schema == "public" {
			o, found = x, true
		}
	}
	if !found {
		return t, o, nil, &ErrNotDiffable{fmt.Sprintf("Rida cannot find the table %s.", t.Name)}
	}
	s, err := c.Structure(ctx, o)
	if err != nil {
		return t, o, nil, err
	}
	var key []string
	for _, col := range s.Columns {
		if slices.Contains(col.Keys, "pk") {
			key = append(key, col.Name)
		}
		if col.Generated != "" || col.Identity == "always" {
			readOnly[col.Name] = true
		}
	}
	if len(key) == 0 {
		return t, o, nil, &ErrNotDiffable{fmt.Sprintf("%s has no primary key, so its rows cannot be told apart.", o.Name)}
	}
	return t, o, key, nil
}

// readStream reads a stream's rows, at most limit of them, as maps by
// column. more is true when there were more.
func readStream(st driver.RowStream, limit int) (rows []map[string]*string, more bool, res driver.Result, err error) {
	cols := st.Columns()
	for st.Next() {
		if len(rows) == limit {
			more = true
			continue
		}
		row := make(map[string]*string, len(cols))
		for i, v := range st.Row() {
			if v != nil {
				s := string(v)
				row[cols[i].Name] = &s
			} else {
				row[cols[i].Name] = nil
			}
		}
		rows = append(rows, row)
	}
	err = st.Err()
	if cerr := st.Close(); err == nil {
		err = cerr
	}
	return rows, more, st.Result(), err
}

func keyOf(key []string, row map[string]*string) map[string]string {
	k := make(map[string]string, len(key))
	for _, name := range key {
		if v := row[name]; v != nil {
			k[name] = *v
		}
	}
	return k
}

func keyText(k map[string]string) string {
	names := make([]string, 0, len(k))
	for n := range k {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		b.WriteString(n + "\x00" + k[n] + "\x00")
	}
	return b.String()
}

// readKeys reads the rows of o with the given keys on c, locking them
// with lock.
func readKeys(ctx context.Context, c driver.Conn, d driver.Dialect, o driver.Object, key []string, keys []map[string]string, lock bool) (map[string]map[string]*string, error) {
	out := map[string]map[string]*string{}
	for start := 0; start < len(keys); start += keyChunk {
		part := keys[start:min(start+keyChunk, len(keys))]
		sel := driver.Select{Schema: o.Schema, Name: o.Name, Limit: len(part)}
		for i, k := range part {
			for j, name := range key {
				sel.Filters = append(sel.Filters, driver.Filter{Column: name, Op: driver.OpEq, Value: k[name], Or: i > 0 && j == 0})
			}
		}
		sql, args, err := d.SelectRows(sel)
		if err != nil {
			return nil, err
		}
		if lock {
			sql += " FOR UPDATE"
		}
		st, err := c.Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		rows, _, _, err := readStream(st, len(part))
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			out[keyText(keyOf(key, r))] = r
		}
	}
	return out, nil
}

// buildDiff pairs rows a write returned with the rows as they were.
func buildDiff(t target, returned []map[string]*string, before map[string]map[string]*string) RowDiff {
	key := t.key
	d := RowDiff{Table: t.obj, Verb: t.Verb, Key: key, Changes: []driver.RowChange{}}
	changed := map[string]bool{}
	var all []string
	for _, r := range returned {
		k := keyOf(key, r)
		switch t.Verb {
		case "INSERT":
			d.Changes = append(d.Changes, driver.RowChange{Kind: driver.RowInsert, Key: k, Values: r})
		case "DELETE":
			// Values are what an undo inserts again.
			values := map[string]*string{}
			for name, v := range r {
				if !t.readOnly[name] {
					values[name] = v
				}
			}
			d.Changes = append(d.Changes, driver.RowChange{Kind: driver.RowDelete, Key: k, Values: values, Original: r})
		case "UPDATE":
			was := before[keyText(k)]
			values := map[string]*string{}
			for name, v := range r {
				if old, ok := was[name]; !ok || !sameText(old, v) {
					values[name] = v
					changed[name] = true
				}
			}
			d.Changes = append(d.Changes, driver.RowChange{Kind: driver.RowUpdate, Key: k, Values: values, Original: was})
		}
		if all == nil {
			for name := range r {
				all = append(all, name)
			}
		}
	}
	if t.Verb == "UPDATE" {
		for name := range changed {
			d.Columns = append(d.Columns, name)
		}
	} else {
		d.Columns = all
	}
	sort.Strings(d.Columns)
	return d
}

func sameText(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// GateDiff is Gate for one statement, whose dry run also reads back the
// rows it changes, when it is a plain INSERT, UPDATE or DELETE of a table
// with a primary key. The diff is nil otherwise, with why.
func (m *Manager) GateDiff(ctx context.Context, sessionID, sql string) (Gate, *RowDiff, string, error) {
	return m.gateDiff(ctx, sessionID, sql, false)
}

// DryRunDiff is GateDiff that dry-runs a write the policy allows even when
// it would commit at once, to show what it would change. A write the
// policy blocks is not run.
func (m *Manager) DryRunDiff(ctx context.Context, sessionID, sql string) (Gate, *RowDiff, string, error) {
	return m.gateDiff(ctx, sessionID, sql, true)
}

func (m *Manager) gateDiff(ctx context.Context, sessionID, sql string, force bool) (Gate, *RowDiff, string, error) {
	var diff *RowDiff
	why := ""
	g, err := m.gate(ctx, sessionID, sql, nil, nil, func(ctx context.Context, c driver.Conn, d driver.Dialect, st policy.Statement, guard driver.Guarded) (driver.Result, error) {
		t, err := diffTarget(ctx, c, st)
		var nd *ErrNotDiffable
		if errors.As(err, &nd) {
			why = nd.Why
			return runAll(ctx, c, sql)
		}
		if err != nil {
			return driver.Result{}, err
		}
		s, err := c.Query(ctx, st.Returning())
		if err != nil {
			return driver.Result{}, err
		}
		rows, more, res, err := readStream(s, maxDiffRows)
		if err != nil {
			return res, err
		}
		// The rows as they were: those deleted were returned; those
		// updated are read once the dry run is rolled back.
		if err := guard.Rollback(ctx); err != nil {
			return res, err
		}
		var before map[string]map[string]*string
		if t.Verb == "UPDATE" {
			keys := make([]map[string]string, len(rows))
			for i, r := range rows {
				keys[i] = keyOf(t.key, r)
			}
			if before, err = readKeys(ctx, c, d, t.obj, t.key, keys, false); err != nil {
				return res, err
			}
		}
		dd := buildDiff(t, rows, before)
		dd.Complete = !more
		diff = &dd
		return res, nil
	}, force)
	return g, diff, why, err
}

func runAll(ctx context.Context, c driver.Conn, sql string) (driver.Result, error) {
	st, err := c.Query(ctx, sql)
	if err != nil {
		return driver.Result{}, err
	}
	_, _, res, err := readStream(st, 0)
	return res, err
}

// Reviewed is a reviewed write that ran.
type Reviewed struct {
	Tag       string  `json:"tag"`
	Rows      int64   `json:"rows"`
	ElapsedMs float64 `json:"elapsedMs"`
	// Diff is what it changed, read as it ran, for undo; nil when the rows
	// could not be read.
	Diff *RowDiff `json:"diff"`
}

// RunReviewed runs a write approved after GateDiff, with the token Gate
// gave, and waits for it. When the review had every changed row, the
// write must change the same rows (for an update or a delete, the rows
// are locked first) or it is rolled back with ErrReviewStale. Policies'
// limits apply as for any guarded write.
func (m *Manager) RunReviewed(ctx context.Context, sessionID, sql, token string, reviewed *RowDiff) (Reviewed, error) {
	var out Reviewed
	q, err := m.admit(sessionID, sql, nil, token)
	if err != nil {
		return out, err
	}
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if !ok {
		return out, ErrNoSession
	}
	d := s.drv.Dialect()
	stmts := m.Classify(sessionID, sql)
	if len(stmts) != 1 {
		return out, errors.New("a reviewed write is one statement")
	}
	st := stmts[0]
	err = m.withIdleConn(ctx, sessionID, func(c driver.Conn) error {
		gc, ok := c.(driver.GuardConn)
		if !ok {
			// Without transactions there is nothing to hold the write
			// in: it runs as reviewed, unless a policy's limits apply.
			if q != nil {
				return cannotGuard(s.drv, q.pol)
			}
			if s.drv.Capabilities().Transactions {
				return errors.New("this database cannot run a reviewed write")
			}
			started := time.Now()
			res, err := runAll(ctx, c, sql)
			out.Tag, out.Rows = res.Tag, max(res.RowsAffected, 0)
			out.ElapsedMs = float64(time.Since(started).Microseconds()) / 1000
			return err
		}
		var pol policy.Policy
		if q != nil {
			pol = q.pol
		}
		if pol.MaxCost > 0 && !gc.InTransaction() {
			cost, err := planCost(ctx, c, sql, nil)
			if err != nil {
				return err
			}
			if cost > pol.MaxCost {
				return &PolicyError{Policy: pol.Name, Check: policy.CheckCost,
					Reason: fmt.Sprintf("Its plan costs %s, over the budget of %s (policy %s); nothing ran.", costWords(cost), costWords(pol.MaxCost), pol.Name)}
			}
		}
		started := time.Now()
		guard, err := gc.Guard(ctx, pol.TimeoutDuration())
		if err != nil {
			return err
		}
		done := false
		defer func() {
			if !done {
				_ = guard.Rollback(context.WithoutCancel(ctx))
			}
		}()
		t, terr := diffTarget(ctx, c, st)
		var res driver.Result
		if terr != nil {
			if reviewed != nil {
				return terr
			}
			if res, err = runAll(ctx, c, sql); err != nil {
				return err
			}
		} else {
			var before map[string]map[string]*string
			if reviewed != nil && reviewed.Complete && t.Verb != "INSERT" {
				keys := make([]map[string]string, len(reviewed.Changes))
				for i, ch := range reviewed.Changes {
					keys[i] = ch.Key
				}
				if before, err = readKeys(ctx, c, d, t.obj, t.key, keys, true); err != nil {
					return err
				}
			}
			rs, err := c.Query(ctx, st.Returning())
			if err != nil {
				return err
			}
			rows, more, r, err := readStream(rs, maxDiffRows)
			if err != nil {
				return err
			}
			res = r
			if reviewed != nil && reviewed.Complete && !sameRows(t.Verb, t.key, reviewed, rows, more) {
				return ErrReviewStale
			}
			if before != nil || t.Verb != "UPDATE" {
				dd := buildDiff(t, rows, before)
				dd.Complete = !more
				out.Diff = &dd
			}
		}
		out.Tag, out.Rows = res.Tag, max(res.RowsAffected, 0)
		out.ElapsedMs = float64(time.Since(started).Microseconds()) / 1000
		done = true
		if q == nil {
			return guard.Commit(ctx)
		}
		why, err := guardedOutcome(ctx, guard, q, out.Rows)
		if err != nil {
			return err
		}
		if why != "" {
			out.Diff = nil
			return &PolicyError{Policy: pol.Name, Check: policy.CheckRows, Reason: why}
		}
		return nil
	})
	return out, err
}

// sameRows says whether a write changed the rows reviewed: the same keys
// for an update or a delete, as many for an insert, whose new keys may
// differ.
func sameRows(verb string, key []string, reviewed *RowDiff, rows []map[string]*string, more bool) bool {
	if more || len(rows) != len(reviewed.Changes) {
		return false
	}
	if verb == "INSERT" {
		return true
	}
	want := map[string]bool{}
	for _, ch := range reviewed.Changes {
		want[keyText(ch.Key)] = true
	}
	for _, r := range rows {
		if !want[keyText(keyOf(key, r))] {
			return false
		}
	}
	return true
}
