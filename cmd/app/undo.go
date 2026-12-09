package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

// UndoState is what undoing a commit does to one row.
type UndoState string

const (
	// UndoRestore puts the row back as it was before the commit.
	UndoRestore UndoState = "restore"
	// UndoEdited leaves the row alone: it was changed again since.
	UndoEdited UndoState = "edited"
	// UndoGone leaves the row alone: it was deleted since.
	UndoGone UndoState = "gone"
	// UndoTaken leaves a deleted row out: a row with its key exists again.
	UndoTaken UndoState = "taken"
)

// UndoColumn is one value of a row: what it holds now, and what undo puts
// back. Now is nil for a row that is gone; Restores is nil for NULL, and
// for a row an undo deletes.
type UndoColumn struct {
	Column   string  `json:"column"`
	Now      *string `json:"now"`
	Restores *string `json:"restores"`
}

// UndoRow is one row a commit changed, and what undoing it does.
type UndoRow struct {
	// Kind is what the commit did to the row.
	Kind    driver.RowChangeKind `json:"kind"`
	Key     map[string]string    `json:"key"`
	Columns []UndoColumn         `json:"columns"`
	State   UndoState            `json:"state"`
}

// UndoReview is what undoing a commit would do, before anything runs.
type UndoReview struct {
	CommitID    string            `json:"commitId"`
	At          time.Time         `json:"at"`
	Connection  string            `json:"connection"`
	Environment store.Environment `json:"environment"`
	Table       string            `json:"table"`
	// Rows are the first rows changed, up to maxUndoRowsShown.
	Rows []UndoRow `json:"rows"`
	// Restore and Skipped count every row.
	Restore int `json:"restore"`
	Skipped int `json:"skipped"`
	// Statements and Problems are the database's check of what runs.
	Statements []string            `json:"statements"`
	Problems   []driver.RowProblem `json:"problems"`
}

// UndoResult is what an undo did.
type UndoResult struct {
	Restored int `json:"restored"`
	Skipped  int `json:"skipped"`
}

const (
	maxUndoRowsShown = 200
	// undoChunk rows are read at a time, within core.MaxLookupRows.
	undoChunk = core.MaxLookupRows
)

var (
	// ErrNothingToUndo is returned when every row a commit changed has
	// changed again since.
	ErrNothingToUndo = errors.New("every row it changed has changed again since, so there is nothing to undo")
	// ErrUndoMoved is returned when a row changed between the review and
	// the undo; nothing was changed.
	ErrUndoMoved = errors.New("a row changed while undoing, so nothing was changed; review the undo again")
)

// UndoReview reads the rows a kept commit changed, as they are now, and says
// which an undo would put back: those unchanged since. Nothing is changed.
func (s *QueryService) UndoReview(ctx context.Context, sessionID, commitID string) (UndoReview, error) {
	m, rows, back, err := s.undoPlan(ctx, sessionID, commitID)
	if err != nil {
		return UndoReview{}, err
	}
	r := UndoReview{
		CommitID: m.ID, At: m.At, Connection: m.Connection, Environment: m.Environment,
		Table: tableName(m.Object), Rows: rows[:min(len(rows), maxUndoRowsShown)],
		Statements: []string{}, Problems: []driver.RowProblem{},
	}
	for _, row := range rows {
		if row.State == UndoRestore {
			r.Restore++
		} else {
			r.Skipped++
		}
	}
	if len(back) > 0 {
		plan, err := s.mgr.CheckRows(ctx, sessionID, m.Object, back)
		if err != nil {
			return UndoReview{}, err
		}
		r.Statements, r.Problems = plan.Statements, plan.Problems
	}
	return r, nil
}

// Undo puts back the rows a kept commit changed that are unchanged since,
// in one transaction, as a commit of its own. On production, confirm must
// be the connection's name, typed. A row that changes between the review
// and the undo stops it, and nothing is changed.
func (s *QueryService) Undo(ctx context.Context, sessionID, commitID, confirm string) (UndoResult, error) {
	m, rows, back, err := s.undoPlan(ctx, sessionID, commitID)
	if err != nil {
		return UndoResult{}, err
	}
	if len(back) == 0 {
		return UndoResult{}, ErrNothingToUndo
	}
	if _, err := s.ApplyRows(ctx, sessionID, m.Object, back, confirm); err != nil {
		if errors.Is(err, driver.ErrRowChanged) {
			return UndoResult{}, ErrUndoMoved
		}
		return UndoResult{}, err
	}
	return UndoResult{Restored: len(back), Skipped: len(rows) - len(back)}, nil
}

// undoPlan reads a commit's rows as they are now and works out what puts
// them back: the rows as shown, and the changes to commit, newest first.
func (s *QueryService) undoPlan(ctx context.Context, sessionID, commitID string) (store.Commit, []UndoRow, []driver.RowChange, error) {
	if s.history == nil || s.history.commits == nil {
		return store.Commit{}, nil, nil, store.ErrNoCommit
	}
	c, ok := s.history.connection(sessionID)
	if !ok {
		return store.Commit{}, nil, nil, errors.New("this connection is not saved, so it keeps no commits to undo")
	}
	// Each connection keeps its own commits: one made elsewhere is not found.
	m, err := s.history.commits.Get(c.ID, commitID)
	if err != nil {
		return m, nil, nil, err
	}
	keys := make([]map[string]string, len(m.Changes))
	for i, ch := range m.Changes {
		keys[i] = ch.Key
	}
	now, err := s.readRows(ctx, sessionID, m.Object, keys)
	if err != nil {
		return m, nil, nil, err
	}

	rows := make([]UndoRow, len(m.Changes))
	var back []driver.RowChange
	// Newest change first, so a row changed twice ends as it first was;
	// now follows each restore.
	for i := len(m.Changes) - 1; i >= 0; i-- {
		ch := m.Changes[i]
		k := rowKey(ch.Key)
		cur, exists := now[k]
		row := UndoRow{Kind: ch.Kind, Key: ch.Key, Columns: []UndoColumn{}, State: UndoRestore}
		names := sortedKeys(ch.Values)
		switch ch.Kind {
		case driver.RowUpdate:
			for _, name := range names {
				row.Columns = append(row.Columns, UndoColumn{Column: name, Now: cur[name], Restores: ch.Original[name]})
			}
			switch {
			case !exists:
				row.State = UndoGone
			case !holds(cur, ch.Values):
				row.State = UndoEdited
			default:
				values, original := map[string]*string{}, map[string]*string{}
				for _, name := range names {
					if v, ok := ch.Original[name]; ok {
						values[name], original[name] = v, ch.Values[name]
					}
				}
				back = append(back, driver.RowChange{Kind: driver.RowUpdate, Key: ch.Key, Values: values, Original: original})
				restored := map[string]*string{}
				for name, v := range cur {
					restored[name] = v
				}
				for name, v := range values {
					restored[name] = v
				}
				delete(now, k)
				now[rowKey(keyOf(ch.Key, restored))] = restored
			}
		case driver.RowInsert:
			for _, name := range names {
				row.Columns = append(row.Columns, UndoColumn{Column: name, Now: cur[name]})
			}
			switch {
			case !exists:
				row.State = UndoGone
			case !holds(cur, ch.Values):
				row.State = UndoEdited
			default:
				back = append(back, driver.RowChange{Kind: driver.RowDelete, Key: ch.Key, Original: cur})
				delete(now, k)
			}
		case driver.RowDelete:
			for _, name := range sortedKeys(ch.Original) {
				row.Columns = append(row.Columns, UndoColumn{Column: name, Now: cur[name], Restores: ch.Original[name]})
			}
			if exists {
				row.State = UndoTaken
			} else {
				back = append(back, driver.RowChange{Kind: driver.RowInsert, Values: ch.Values})
				now[k] = ch.Original
			}
		}
		rows[i] = row
	}
	return m, rows, back, nil
}

// readRows reads the rows with the given keys as they are now, by key.
func (s *QueryService) readRows(ctx context.Context, sessionID string, o driver.Object, keys []map[string]string) (map[string]map[string]*string, error) {
	out := map[string]map[string]*string{}
	seen := map[string]bool{}
	var pending []map[string]string
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		sel := driver.Select{Schema: o.Schema, Name: o.Name, Limit: undoChunk}
		// One group of filters per key, joined by OR.
		for i, key := range pending {
			for j, name := range sortedKeys(key) {
				sel.Filters = append(sel.Filters, driver.Filter{Column: name, Op: driver.OpEq, Value: key[name], Or: i > 0 && j == 0})
			}
		}
		cols, rows, err := s.mgr.Lookup(ctx, sessionID, sel)
		if err != nil {
			return err
		}
		for _, r := range rows {
			row := map[string]*string{}
			for j, col := range cols {
				row[col.Name] = r[j]
			}
			out[rowKey(keyOf(pending[0], row))] = row
		}
		pending = pending[:0]
		return nil
	}
	for _, key := range keys {
		if len(key) == 0 || seen[rowKey(key)] {
			continue
		}
		seen[rowKey(key)] = true
		pending = append(pending, key)
		if len(pending) == undoChunk {
			if err := flush(); err != nil {
				return nil, err
			}
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return out, nil
}

// RowEvent is one change Rida made to a row.
type RowEvent struct {
	At       time.Time            `json:"at"`
	Kind     driver.RowChangeKind `json:"kind"`
	Columns  []UndoColumn         `json:"columns"`
	CommitID string               `json:"commitId"`
}

// RowHistory lists the changes committed in Rida to the row with key in o,
// on this session's connection, newest first. Changes made outside Rida
// are not known.
func (s *QueryService) RowHistory(sessionID string, o driver.Object, key map[string]string) ([]RowEvent, error) {
	out := []RowEvent{}
	if s.history == nil || s.history.commits == nil {
		return out, nil
	}
	c, ok := s.history.connection(sessionID)
	if !ok {
		return out, nil
	}
	want := rowKey(key)
	err := s.history.commits.Each(c.ID, func(m store.Commit) bool {
		if m.Object.Schema != o.Schema || m.Object.Name != o.Name {
			return true
		}
		for i := len(m.Changes) - 1; i >= 0; i-- {
			ch := m.Changes[i]
			if rowKey(ch.Key) != want {
				continue
			}
			e := RowEvent{At: m.At, Kind: ch.Kind, Columns: []UndoColumn{}, CommitID: m.ID}
			for _, name := range sortedKeys(ch.Values) {
				col := UndoColumn{Column: name, Now: ch.Values[name], Restores: ch.Original[name]}
				if ch.Kind == driver.RowDelete {
					col.Now = nil
				}
				e.Columns = append(e.Columns, col)
			}
			out = append(out, e)
		}
		return len(out) < 200
	})
	return out, err
}

// holds reports whether a row holds every value, compared as text.
func holds(row map[string]*string, values map[string]*string) bool {
	for name, v := range values {
		cur, ok := row[name]
		if !ok || !sameValue(cur, v) {
			return false
		}
	}
	return true
}

func sameValue(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// keyOf picks a row's key columns, named as in like.
func keyOf(like map[string]string, row map[string]*string) map[string]string {
	out := map[string]string{}
	for name := range like {
		if v := row[name]; v != nil {
			out[name] = *v
		}
	}
	return out
}

// rowKey writes a key as one string, its columns in order.
func rowKey(key map[string]string) string {
	var b strings.Builder
	for _, name := range sortedKeys(key) {
		b.WriteString(name)
		b.WriteByte(0)
		b.WriteString(key[name])
		b.WriteByte(0)
	}
	return b.String()
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func tableName(o driver.Object) string {
	if o.Schema == "" || o.Schema == "public" {
		return o.Name
	}
	return o.Schema + "." + o.Name
}
