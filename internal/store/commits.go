package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// Commit is a commit of row changes made in Rida, kept on this computer so
// it can be undone later and a row's history shown. It holds the values the
// rows had and were given, as History holds the statements.
type Commit struct {
	// ID is the commit's history entry.
	ID           string        `json:"id"`
	At           time.Time     `json:"at"`
	ConnectionID string        `json:"connectionId"`
	Connection   string        `json:"connection"`
	Environment  Environment   `json:"environment"`
	Object       driver.Object `json:"object"`
	// Changes are as the database kept them (driver.RowsResult.Applied), in
	// commit order.
	Changes []driver.RowChange `json:"changes"`
}

const (
	// MaxCommitChanges and MaxCommitBytes bound a commit that is kept; a
	// larger one can still be undone from the script saved when it commits.
	MaxCommitChanges = 5_000
	MaxCommitBytes   = 8 << 20
)

// ErrCommitTooLarge is returned for a commit beyond the limits above.
var ErrCommitTooLarge = fmt.Errorf("too many rows to keep for undo (over %d changes or %d MB)", MaxCommitChanges, MaxCommitBytes>>20)

// ErrNoCommit is returned for a commit that is not kept, or no longer.
var ErrNoCommit = errors.New("that commit is no longer kept, so it cannot be undone from here")

// Commits keeps the latest commits, one file each, named by time so the
// newest sort last.
type Commits struct {
	dir string
	max int
	mu  sync.Mutex
}

var commitID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// NewCommits keeps up to max commits in dir/commits.
func NewCommits(dir string, max int) (*Commits, error) {
	d := filepath.Join(dir, "commits")
	if err := os.MkdirAll(d, 0o700); err != nil {
		return nil, err
	}
	return &Commits{dir: d, max: max}, nil
}

// Add keeps a commit, and drops the oldest past the limit.
func (c *Commits) Add(m Commit) error {
	if !commitID.MatchString(m.ID) {
		return errors.New("commit: bad id")
	}
	if len(m.Changes) > MaxCommitChanges {
		return ErrCommitTooLarge
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if len(b) > MaxCommitBytes {
		return ErrCommitTooLarge
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	name := m.At.UTC().Format("20060102T150405.000000000") + "-" + m.ID + ".json"
	tmp := filepath.Join(c.dir, name+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(c.dir, name)); err != nil {
		return err
	}
	names, err := c.names()
	if err != nil {
		return err
	}
	for len(names) > c.max {
		if err := os.Remove(filepath.Join(c.dir, names[0])); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		names = names[1:]
	}
	return nil
}

// Get returns a kept commit.
func (c *Commits) Get(id string) (Commit, error) {
	if !commitID.MatchString(id) {
		return Commit{}, ErrNoCommit
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	names, err := c.names()
	if err != nil {
		return Commit{}, err
	}
	for _, n := range names {
		if strings.HasSuffix(n, "-"+id+".json") {
			return c.read(n)
		}
	}
	return Commit{}, ErrNoCommit
}

// Each calls f with each kept commit, newest first, until f returns false.
// A file that cannot be read is skipped.
func (c *Commits) Each(f func(Commit) bool) error {
	c.mu.Lock()
	names, err := c.names()
	c.mu.Unlock()
	if err != nil {
		return err
	}
	for i := len(names) - 1; i >= 0; i-- {
		c.mu.Lock()
		m, err := c.read(names[i])
		c.mu.Unlock()
		if err != nil {
			continue
		}
		if !f(m) {
			return nil
		}
	}
	return nil
}

// Clear deletes every kept commit.
func (c *Commits) Clear() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	names, err := c.names()
	if err != nil {
		return err
	}
	for _, n := range names {
		if err := os.Remove(filepath.Join(c.dir, n)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// names lists the commit files, oldest first.
func (c *Commits) names() ([]string, error) {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			out = append(out, e.Name())
		}
	}
	slices.Sort(out)
	return out, nil
}

func (c *Commits) read(name string) (Commit, error) {
	b, err := os.ReadFile(filepath.Join(c.dir, name))
	if err != nil {
		return Commit{}, err
	}
	var m Commit
	if err := json.Unmarshal(b, &m); err != nil {
		return Commit{}, err
	}
	return m, nil
}
