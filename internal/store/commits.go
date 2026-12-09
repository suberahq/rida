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

// Commits keeps each connection's latest commits in a folder of its own,
// commits/<connection id>/, one file each, named by time so the newest sort
// last. A commit is only undone on its own connection.
type Commits struct {
	root string
	max  int
	mu   sync.Mutex
}

var commitID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// NewCommits keeps up to max commits per connection in dir/commits.
// Commits kept directly there, from before each connection had its own
// folder, move to their connection's.
func NewCommits(dir string, max int) (*Commits, error) {
	d := filepath.Join(dir, "commits")
	if err := os.MkdirAll(d, 0o700); err != nil {
		return nil, err
	}
	c := &Commits{root: d, max: max}
	entries, err := os.ReadDir(d)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		m, err := c.read(d, e.Name())
		if err != nil {
			continue
		}
		sub := c.dir(m.ConnectionID)
		if err := os.MkdirAll(sub, 0o700); err != nil {
			return nil, err
		}
		if err := os.Rename(filepath.Join(d, e.Name()), filepath.Join(sub, e.Name())); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// dir is the folder of the connection's commits.
func (c *Commits) dir(connectionID string) string { return filepath.Join(c.root, idFile(connectionID)) }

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
	dir := c.dir(m.ConnectionID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	name := m.At.UTC().Format("20060102T150405.000000000") + "-" + m.ID + ".json"
	tmp := filepath.Join(dir, name+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		return err
	}
	names, err := c.names(dir)
	if err != nil {
		return err
	}
	for len(names) > c.max {
		if err := os.Remove(filepath.Join(dir, names[0])); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		names = names[1:]
	}
	return nil
}

// Get returns a commit kept for the connection.
func (c *Commits) Get(connectionID, id string) (Commit, error) {
	if !commitID.MatchString(id) {
		return Commit{}, ErrNoCommit
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	dir := c.dir(connectionID)
	names, err := c.names(dir)
	if err != nil {
		return Commit{}, err
	}
	for _, n := range names {
		if strings.HasSuffix(n, "-"+id+".json") {
			return c.read(dir, n)
		}
	}
	return Commit{}, ErrNoCommit
}

// Each calls f with each commit kept for the connection, newest first,
// until f returns false. A file that cannot be read is skipped.
func (c *Commits) Each(connectionID string, f func(Commit) bool) error {
	dir := c.dir(connectionID)
	c.mu.Lock()
	names, err := c.names(dir)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	for i := len(names) - 1; i >= 0; i-- {
		c.mu.Lock()
		m, err := c.read(dir, names[i])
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

// Clear deletes every commit kept for the connection.
func (c *Commits) Clear(connectionID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := os.RemoveAll(c.dir(connectionID)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// names lists the commit files in dir, oldest first.
func (c *Commits) names(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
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

func (c *Commits) read(dir, name string) (Commit, error) {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return Commit{}, err
	}
	var m Commit
	if err := json.Unmarshal(b, &m); err != nil {
		return Commit{}, err
	}
	return m, nil
}
