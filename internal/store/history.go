package store

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// HistoryEntry is one statement that ran. It holds the SQL text as typed and
// never the values bound to it.
type HistoryEntry struct {
	ID string    `json:"id"`
	At time.Time `json:"at"`
	// ConnectionID and Connection name the saved connection, as it was
	// called then; Environment is its environment then.
	ConnectionID string      `json:"connectionId"`
	Connection   string      `json:"connection"`
	Environment  Environment `json:"environment"`
	// Driver is the connection's engine, which says how SQL is read; ""
	// in entries kept before it was recorded.
	Driver string `json:"driver,omitempty"`
	// RunBy is who ran it: "you" for now; AI and agents come later.
	RunBy string `json:"runBy"`
	// Browse marks rows read by opening a table rather than typed SQL.
	Browse bool   `json:"browse"`
	SQL    string `json:"sql"`
	// State is done, failed, cancelled, or blocked for a statement a
	// policy stopped before it reached the database.
	State     string  `json:"state"`
	Rows      int64   `json:"rows"`
	ElapsedMs float64 `json:"elapsedMs"`
	Tag       string  `json:"tag"`
	Error     string  `json:"error"`
	// Write is true for statements that change data or schema.
	Write bool `json:"write"`
	// Undoable is true for a commit of row changes Rida keeps, which
	// History can undo (see Commits).
	Undoable bool `json:"undoable"`
	// Policy is the policy that blocked it, or approved it to run.
	Policy string `json:"policy,omitempty"`
	// Request is the approval request an agent's write ran from.
	Request string `json:"request,omitempty"`
}

// HistoryBlocked is the State of a statement a policy stopped.
const HistoryBlocked = "blocked"

// MaxHistorySQL caps the SQL text kept per entry; a pasted script beyond it
// is cut, with "…" at the end.
const MaxHistorySQL = 20_000

// History keeps each connection's latest statements in a JSON-lines file
// of its own, history/<connection id>.jsonl, oldest first, appending one
// line per statement. Past max entries, a file is rewritten with the newest
// max. A statement from one connection may not run on another, so they
// are never listed together.
type History struct {
	dir  string
	max  int
	mu   sync.Mutex
	logs map[string]*historyLog
}

// historyLog is one connection's history.
type historyLog struct {
	path    string
	max     int
	entries []HistoryEntry
	loaded  bool
}

// noConnection is the file of entries without a saved connection.
const noConnection = "_none"

var safeID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// idFile is the name a connection's ID is kept under.
func idFile(connectionID string) string {
	if !safeID.MatchString(connectionID) {
		return noConnection
	}
	return connectionID
}

// NewHistory keeps up to max entries per connection under dir/history.
// A history kept in one file, from before each connection had its own, is
// split by connection.
func NewHistory(dir string, max int) (*History, error) {
	h := &History{dir: filepath.Join(dir, "history"), max: max, logs: map[string]*historyLog{}}
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		return nil, err
	}
	return h, h.split(filepath.Join(dir, "history.jsonl"))
}

// split moves the entries of a history kept in one file into each
// connection's file, then removes it.
func (h *History) split(legacy string) error {
	old := &historyLog{path: legacy, max: 1 << 30}
	if _, err := os.Stat(legacy); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err := old.load(); err != nil {
		return err
	}
	by := map[string][]HistoryEntry{}
	for _, e := range old.entries {
		k := idFile(e.ConnectionID)
		by[k] = append(by[k], e)
	}
	for k, entries := range by {
		l := h.log(k)
		if err := l.load(); err != nil {
			return err
		}
		l.entries = append(entries, l.entries...)
		if len(l.entries) > l.max {
			l.entries = l.entries[len(l.entries)-l.max:]
		}
		if err := l.rewrite(); err != nil {
			return err
		}
	}
	return os.Remove(legacy)
}

// log is the history of the connection kept under key.
func (h *History) log(key string) *historyLog {
	l, ok := h.logs[key]
	if !ok {
		l = &historyLog{path: filepath.Join(h.dir, key+".jsonl"), max: h.max}
		h.logs[key] = l
	}
	return l
}

// Add appends an entry to its connection's history.
func (h *History) Add(e HistoryEntry) error {
	if len(e.SQL) > MaxHistorySQL {
		cut := MaxHistorySQL
		for cut > 0 && !utf8Start(e.SQL[cut]) {
			cut--
		}
		e.SQL = e.SQL[:cut] + "…"
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.log(idFile(e.ConnectionID)).add(e)
}

func (l *historyLog) add(e HistoryEntry) error {
	if err := l.load(); err != nil {
		return err
	}
	l.entries = append(l.entries, e)
	// Rewrite once a fifth over the limit, so most adds only append.
	if len(l.entries) > l.max+l.max/5 {
		l.entries = append([]HistoryEntry(nil), l.entries[len(l.entries)-l.max:]...)
		return l.rewrite()
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// For returns the connection's entries, oldest first.
func (h *History) For(connectionID string) ([]HistoryEntry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.log(idFile(connectionID))
	if err := l.load(); err != nil {
		return nil, err
	}
	return append([]HistoryEntry(nil), l.entries...), nil
}

// ConnectionIDs lists the connections with a history, saved or not any
// more; "" stands for statements on no saved connection.
func (h *History) ConnectionIDs() ([]string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	files, err := filepath.Glob(filepath.Join(h.dir, "*.jsonl"))
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(files))
	for _, f := range files {
		id := strings.TrimSuffix(filepath.Base(f), ".jsonl")
		if id == noConnection {
			id = ""
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// Clear deletes the connection's entries.
func (h *History) Clear(connectionID string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.log(idFile(connectionID))
	l.entries, l.loaded = nil, true
	if err := os.Remove(l.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (l *historyLog) load() error {
	if l.loaded {
		return nil
	}
	b, err := os.ReadFile(l.path)
	if errors.Is(err, fs.ErrNotExist) {
		l.loaded = true
		return nil
	}
	if err != nil {
		return err
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 64*1024), 4*MaxHistorySQL+64*1024)
	for sc.Scan() {
		var e HistoryEntry
		// A line cut short by a crash is skipped, not fatal.
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			l.entries = append(l.entries, e)
		}
	}
	if len(l.entries) > l.max {
		l.entries = l.entries[len(l.entries)-l.max:]
	}
	l.loaded = true
	return nil
}

// rewrite replaces the file with the entries, atomically.
func (l *historyLog) rewrite() error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, e := range l.entries {
		if err := enc.Encode(e); err != nil {
			return err
		}
	}
	tmp := l.path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, l.path)
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }
