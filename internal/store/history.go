package store

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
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
	// RunBy is who ran it: "you" for now; AI and agents come later.
	RunBy string `json:"runBy"`
	// Browse marks rows read by opening a table rather than typed SQL.
	Browse bool   `json:"browse"`
	SQL    string `json:"sql"`
	// State is done, failed or cancelled.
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
}

// MaxHistorySQL caps the SQL text kept per entry; a pasted script beyond it
// is cut, with "…" at the end.
const MaxHistorySQL = 20_000

// History keeps the latest statements in a JSON-lines file, oldest first,
// appending one line per statement. Past max entries, the file is rewritten
// with the newest max.
type History struct {
	path    string
	max     int
	mu      sync.Mutex
	entries []HistoryEntry
	loaded  bool
}

// NewHistory keeps up to max entries in dir.
func NewHistory(dir string, max int) (*History, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &History{path: filepath.Join(dir, "history.jsonl"), max: max}, nil
}

// Add appends an entry.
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
	if err := h.load(); err != nil {
		return err
	}
	h.entries = append(h.entries, e)
	// Rewrite once a fifth over the limit, so most adds only append.
	if len(h.entries) > h.max+h.max/5 {
		h.entries = append([]HistoryEntry(nil), h.entries[len(h.entries)-h.max:]...)
		return h.rewrite()
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(h.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// All returns every entry, oldest first.
func (h *History) All() ([]HistoryEntry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.load(); err != nil {
		return nil, err
	}
	return append([]HistoryEntry(nil), h.entries...), nil
}

// Clear deletes every entry.
func (h *History) Clear() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.entries, h.loaded = nil, true
	if err := os.Remove(h.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (h *History) load() error {
	if h.loaded {
		return nil
	}
	b, err := os.ReadFile(h.path)
	if errors.Is(err, fs.ErrNotExist) {
		h.loaded = true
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
			h.entries = append(h.entries, e)
		}
	}
	if len(h.entries) > h.max {
		h.entries = h.entries[len(h.entries)-h.max:]
	}
	h.loaded = true
	return nil
}

// rewrite replaces the file with the entries, atomically.
func (h *History) rewrite() error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, e := range h.entries {
		if err := enc.Encode(e); err != nil {
			return err
		}
	}
	tmp := h.path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, h.path)
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }
