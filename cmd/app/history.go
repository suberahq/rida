package main

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/policy"
	"github.com/suberahq/rida/internal/store"
)

// EventHistoryAdded carries each new store.HistoryEntry to the UI.
const EventHistoryAdded = "history:added"

// MaxHistory is how many statements the history keeps.
const MaxHistory = 10_000

// MaxCommits is how many row commits are kept for undo and row history.
const MaxCommits = 500

// historyRecorder turns ended statements into history entries, naming the
// saved connection each session was opened from. Sessions opened any other
// way, such as by the benchmark, are not recorded.
type historyRecorder struct {
	h    *store.History
	emit func(store.HistoryEntry)
	log  *slog.Logger
	// commits keeps row commits for undo and row history; nil keeps none.
	commits *store.Commits
	// runBy is who runs the statements it records: "you" when empty.
	runBy string

	mu       sync.Mutex
	sessions map[string]store.Connection
}

func newHistoryRecorder(h *store.History, emit func(store.HistoryEntry), log *slog.Logger) *historyRecorder {
	return &historyRecorder{h: h, emit: emit, log: log, sessions: map[string]store.Connection{}}
}

// track notes the saved connection behind a session. Sessions are not
// forgotten on disconnect, so a statement ending as its session closes is
// still recorded; there are only as many as connects.
func (r *historyRecorder) track(sessionID string, c store.Connection) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.sessions[sessionID] = c
	r.mu.Unlock()
}

// connection is the saved connection behind a session.
func (r *historyRecorder) connection(sessionID string) (store.Connection, bool) {
	if r == nil {
		return store.Connection{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.sessions[sessionID]
	return c, ok
}

func (r *historyRecorder) record(q core.QueryEnd) {
	r.mu.Lock()
	c, ok := r.sessions[q.SessionID]
	r.mu.Unlock()
	if !ok {
		return
	}
	p := q.Progress
	e := store.HistoryEntry{
		ID:           p.QueryID,
		At:           q.Started.UTC(),
		ConnectionID: c.ID,
		Connection:   c.Name,
		Environment:  c.Environment,
		RunBy:        cmp.Or(r.runBy, "you"),
		SQL:          maskPasswords(q.SQL),
		State:        string(p.State),
		Rows:         p.Rows,
		ElapsedMs:    p.ElapsedMs,
		Tag:          p.Tag,
		Error:        p.Error,
		Write:        isWrite(p.Tag),
	}
	if q.BlockedBy != "" {
		e.State, e.Policy = store.HistoryBlocked, q.BlockedBy
	}
	// A statement without a result counts the rows its tag says it changed.
	if len(p.Columns) == 0 {
		e.Rows = tagRows(p.Tag)
	}
	if len(q.Applied) > 0 && r.commits != nil {
		err := r.commits.Add(store.Commit{
			ID: e.ID, At: e.At, ConnectionID: c.ID, Connection: c.Name, Environment: c.Environment,
			Object: q.Object, Changes: q.Applied,
		})
		e.Undoable = err == nil
		if err != nil && !errors.Is(err, store.ErrCommitTooLarge) {
			// The error names the file, never the rows.
			r.log.Error("keep commit for undo", "query", p.QueryID, "err", err)
		}
	}
	if err := r.h.Add(e); err != nil {
		// The error names the file, never the statement.
		r.log.Error("save history", "query", p.QueryID, "err", err)
		return
	}
	r.emit(e)
}

// recordRun keeps a statement run outside the query tabs, such as Ask
// Rida's reads, in history under runBy.
func (r *historyRecorder) recordRun(sessionID, runBy, sql string, started time.Time, rows int64, runErr error) {
	r.add(sessionID, store.HistoryEntry{RunBy: runBy, SQL: sql, Rows: rows}, started, runErr)
}

// recordBlocked keeps a statement a policy stopped before it reached the
// database, so the audit shows who tried what.
func (r *historyRecorder) recordBlocked(sessionID, runBy, sql, policyName, reason string) {
	r.add(sessionID, store.HistoryEntry{RunBy: runBy, SQL: sql, State: store.HistoryBlocked, Policy: policyName, Error: reason}, time.Now(), nil)
}

// add fills e in from the session's connection and keeps it, returning
// its ID; "" when the session is not recorded. A done entry that changed
// rows counts as a write.
func (r *historyRecorder) add(sessionID string, e store.HistoryEntry, started time.Time, runErr error) string {
	if r == nil || r.h == nil {
		return ""
	}
	c, ok := r.connection(sessionID)
	if !ok {
		return ""
	}
	e.ID = cmp.Or(e.ID, newHistoryID())
	e.At, e.ConnectionID, e.Connection, e.Environment, e.Driver = started.UTC(), c.ID, c.Name, c.Environment, c.Driver
	e.SQL = maskPasswords(e.SQL)
	e.ElapsedMs = float64(time.Since(started).Microseconds()) / 1000
	if e.State == "" {
		e.State = "done"
	}
	if runErr != nil {
		e.State, e.Error = "failed", runErr.Error()
		var pe *core.PolicyError
		if errors.As(runErr, &pe) {
			e.State, e.Policy = store.HistoryBlocked, pe.Policy
		}
	}
	if !e.Write && e.State == "done" {
		e.Write = isChange(e.Driver, e.SQL)
	}
	if err := r.h.Add(e); err != nil {
		r.log.Error("save history", "err", err)
		return ""
	}
	r.emit(e)
	return e.ID
}

// recentSQL is the SQL of the connection's last statements typed by the
// user, newest first, without repeats.
func (r *historyRecorder) recentSQL(sessionID string, n int) []string {
	c, ok := r.connection(sessionID)
	if !ok || r.h == nil {
		return nil
	}
	all, err := r.h.For(c.ID)
	if err != nil {
		return nil
	}
	var out []string
	for i := len(all) - 1; i >= 0 && len(out) < n; i-- {
		e := all[i]
		if e.Browse || e.RunBy != "you" || slices.Contains(out, e.SQL) {
			continue
		}
		out = append(out, e.SQL)
	}
	return out
}

var (
	// PASSWORD 'secret' in CREATE ROLE, ALTER USER and the like.
	passwordLiteral = regexp.MustCompile(`(?i)(\bPASSWORD\s+)'(?:[^']|'')*'`)
	// password=secret in connection strings, as given to dblink.
	passwordSetting = regexp.MustCompile(`(?i)(\bpassword\s*=\s*)[^\s';]+`)
)

// maskPasswords replaces passwords written in SQL with ••••, so history
// never keeps one.
func maskPasswords(sql string) string {
	sql = passwordLiteral.ReplaceAllString(sql, "${1}'••••'")
	return passwordSetting.ReplaceAllString(sql, "${1}••••")
}

// writeCommands are the command tags of statements that change data or
// schema.
var writeCommands = []string{
	"INSERT", "UPDATE", "DELETE", "MERGE", "TRUNCATE", "COPY",
	"CREATE", "ALTER", "DROP", "GRANT", "REVOKE", "COMMENT", "REINDEX", "CLUSTER",
}

// isWrite says whether a command tag such as "UPDATE 3" is a write. COPY is
// one only when it reads into a table; its tag does not say which, so any
// COPY counts.
func isWrite(tag string) bool {
	cmd, _, _ := strings.Cut(tag, " ")
	// Row edits from the grid are tagged "INSERT, DELETE 3" when mixed.
	return slices.Contains(writeCommands, strings.TrimSuffix(cmd, ","))
}

// tagRows is the row count at the end of a tag such as "INSERT 0 5", or 0.
func tagRows(tag string) int64 {
	f := strings.Fields(tag)
	if len(f) < 2 {
		return 0
	}
	n, err := strconv.ParseInt(f[len(f)-1], 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// HistoryService serves the query history. Each connection has its own:
// a statement from one may not run on another.
type HistoryService struct {
	h       *store.History
	commits *store.Commits
	// history knows each session's saved connection.
	history *historyRecorder
}

// List returns the history of the session's connection, newest first.
// A session not opened from a saved connection has none.
func (s *HistoryService) List(sessionID string) ([]store.HistoryEntry, error) {
	c, ok := s.history.connection(sessionID)
	if !ok {
		return []store.HistoryEntry{}, nil
	}
	all, err := s.h.For(c.ID)
	slices.Reverse(all)
	if all == nil {
		all = []store.HistoryEntry{}
	}
	return all, err
}

// Clear deletes the history of the session's connection, with the commits
// it kept for undo.
func (s *HistoryService) Clear(sessionID string) error {
	c, ok := s.history.connection(sessionID)
	if !ok {
		return nil
	}
	if s.commits != nil {
		if err := s.commits.Clear(c.ID); err != nil {
			return err
		}
	}
	return s.h.Clear(c.ID)
}

// newHistoryID names an entry that has no query ID of its own.
func newHistoryID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "h" + hex.EncodeToString(b)
}

// isChange says whether sql, run on the engine drv, changes data or
// schema, for a statement whose tag is not known.
func isChange(drv, sql string) bool {
	for _, st := range core.ClassifyFor(drv, sql) {
		if st.Kind == policy.KindWrite || st.Kind == policy.KindSchema {
			return true
		}
	}
	return false
}
