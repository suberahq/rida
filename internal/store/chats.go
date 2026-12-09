package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Chats keeps Ask Rida's conversations, a JSON file each, in a folder per
// connection under dir/chats, so a chat can be read again and carried on.
// They are kept without the rows the model read: only what was said, the
// statements it ran and what came of them.
type Chats struct {
	dir string
	max int
	mu  sync.Mutex
}

// MaxChats is how many chats a connection keeps; older ones go.
const MaxChats = 50

// NewChats keeps up to max chats per connection under dir/chats.
func NewChats(dir string, max int) *Chats {
	return &Chats{dir: filepath.Join(dir, "chats"), max: max}
}

// Chat is a kept conversation. Items are the lines of the chat as the
// panel shows them, which this package does not read.
type Chat struct {
	ID       string          `json:"id"`
	Title    string          `json:"title"`
	Started  time.Time       `json:"started"`
	Updated  time.Time       `json:"updated"`
	Provider string          `json:"provider"`
	Model    string          `json:"model"`
	Items    json.RawMessage `json:"items"`
}

// ChatInfo is a kept chat as a list shows it.
type ChatInfo struct {
	ID       string    `json:"id"`
	Title    string    `json:"title"`
	Started  time.Time `json:"started"`
	Updated  time.Time `json:"updated"`
	Provider string    `json:"provider"`
	Model    string    `json:"model"`
}

// ErrNoChat is returned for a chat that is not kept.
var ErrNoChat = errors.New("there is no such chat")

func (c *Chats) file(connectionID, id string) (string, error) {
	if !safeID.MatchString(id) {
		return "", ErrNoChat
	}
	return filepath.Join(c.dir, idFile(connectionID), id+".json"), nil
}

// Save keeps a chat, writing over the one with its ID, then lets the
// oldest go past the limit.
func (c *Chats) Save(connectionID string, ch Chat) error {
	p, err := c.file(connectionID, ch.ID)
	if err != nil {
		return err
	}
	data, err := json.Marshal(ch)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	if err := writeAtomic(p, data); err != nil {
		return err
	}
	if err := os.Chmod(p, 0o600); err != nil {
		return err
	}
	list, err := c.list(connectionID)
	if err != nil {
		return err
	}
	for _, old := range list[min(len(list), c.max):] {
		if q, err := c.file(connectionID, old.ID); err == nil {
			_ = os.Remove(q)
		}
	}
	return nil
}

// List is a connection's chats, the latest first.
func (c *Chats) List(connectionID string) ([]ChatInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.list(connectionID)
}

func (c *Chats) list(connectionID string) ([]ChatInfo, error) {
	dir := filepath.Join(c.dir, idFile(connectionID))
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return []ChatInfo{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []ChatInfo{}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || e.IsDir() || !safeID.MatchString(id) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var info ChatInfo
		if json.Unmarshal(data, &info) != nil || info.ID != id {
			continue // not one of ours, or cut short
		}
		out = append(out, info)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Updated.After(out[j].Updated) })
	return out, nil
}

// Get reads a kept chat.
func (c *Chats) Get(connectionID, id string) (Chat, error) {
	p, err := c.file(connectionID, id)
	if err != nil {
		return Chat{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	data, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return Chat{}, ErrNoChat
	}
	if err != nil {
		return Chat{}, err
	}
	var ch Chat
	if err := json.Unmarshal(data, &ch); err != nil {
		return Chat{}, fmt.Errorf("read the chat: %w", err)
	}
	return ch, nil
}

// Delete forgets a kept chat; one not kept is no error.
func (c *Chats) Delete(connectionID, id string) error {
	p, err := c.file(connectionID, id)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// DeleteConnection forgets every chat of a connection.
func (c *Chats) DeleteConnection(connectionID string) error {
	if idFile(connectionID) == noConnection {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return os.RemoveAll(filepath.Join(c.dir, idFile(connectionID)))
}
