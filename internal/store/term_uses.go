package store

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// TermUses counts the Ask Rida questions that used each term, over the
// last 30 days, in a file per connection: term-uses/<connection id>.json.
// It holds term names and times only, never the questions.
type TermUses struct {
	dir string
	mu  sync.Mutex
}

// termUseWindow is how far back uses are kept.
const termUseWindow = 30 * 24 * time.Hour

// NewTermUses keeps counts under dir/term-uses.
func NewTermUses(dir string) *TermUses { return &TermUses{dir: filepath.Join(dir, "term-uses")} }

func (u *TermUses) path(connectionID string) string {
	return filepath.Join(u.dir, idFile(connectionID)+".json")
}

func (u *TermUses) load(connectionID string) map[string][]time.Time {
	m := map[string][]time.Time{}
	b, err := os.ReadFile(u.path(connectionID))
	if err == nil {
		// A damaged file loses the counts, nothing else.
		_ = json.Unmarshal(b, &m)
	}
	return m
}

// Add records that a question at at used the terms.
func (u *TermUses) Add(connectionID string, at time.Time, terms []string) error {
	if len(terms) == 0 {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	m := u.load(connectionID)
	for _, t := range terms {
		k := strings.ToLower(t)
		m[k] = append(m[k], at.UTC())
	}
	for k, times := range m {
		kept := times[:0]
		for _, t := range times {
			if at.Sub(t) <= termUseWindow {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(m, k)
		} else {
			m[k] = kept
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(u.dir, 0o700); err != nil {
		return err
	}
	tmp := u.path(connectionID) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, u.path(connectionID))
}

// Counts is how many questions used each term, by lower-case name, in the
// 30 days before now.
func (u *TermUses) Counts(connectionID string, now time.Time) map[string]int {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := map[string]int{}
	for k, times := range u.load(connectionID) {
		for _, t := range times {
			if now.Sub(t) <= termUseWindow {
				out[k]++
			}
		}
	}
	return out
}

// Rename moves a term's count to its new name.
func (u *TermUses) Rename(connectionID, from, to string) error {
	from, to = strings.ToLower(from), strings.ToLower(to)
	if from == to {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	m := u.load(connectionID)
	if len(m[from]) == 0 {
		return nil
	}
	m[to] = append(m[to], m[from]...)
	delete(m, from)
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := os.WriteFile(u.path(connectionID), b, 0o600); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else {
		return err
	}
}
