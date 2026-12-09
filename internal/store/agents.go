package store

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// AgentAccess is how long an agent's token works before it is rotated.
const AgentAccess = 30 * 24 * time.Hour

// AgentTools are the groups of tools an agent may call.
type AgentTools struct {
	// Schema: list_tables and describe.
	Schema bool `json:"schema"`
	// Sample: a few rows of a table, masked.
	Sample bool `json:"sample"`
	// Read: explain and run_readonly.
	Read bool `json:"read"`
	// Write: propose_write, which never runs without approval.
	Write bool `json:"write"`
	// Saved: saved queries tagged "agent", each a tool of its own.
	Saved bool `json:"saved"`
	// SchemaChange: propose_schema_change.
	SchemaChange bool `json:"schemaChange"`
	// Organize: list_saved_queries, save_query, create_board and
	// add_to_board, which keep queries that only read, and boards of
	// them, for the user. They never touch the database.
	Organize bool `json:"organize"`
}

// UnmarshalJSON turns Organize on when the key is missing: agents saved
// before it existed get it as new ones do, since it never touches the
// database. One switched off is saved as false and stays off.
func (t *AgentTools) UnmarshalJSON(b []byte) error {
	type plain AgentTools
	p := plain{Organize: true}
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*t = AgentTools(p)
	return nil
}

// Agent is a program that uses Rida's tools over MCP, with an identity of
// its own so its actions are told apart.
type Agent struct {
	// ID names the agent in `rida mcp --agent <id>`: lower case letters,
	// digits and dashes.
	ID    string     `json:"id"`
	Name  string     `json:"name"`
	Tools AgentTools `json:"tools"`
	// Connections are the IDs of the saved connections it may use.
	Connections []string `json:"connections"`
	// Policy names the policy its sessions follow; empty follows each
	// connection's own.
	Policy string `json:"policy"`
	Paused bool   `json:"paused"`
	// Token proves the bridge speaks for this agent. It is kept here,
	// readable only by the user, like the agent's own MCP settings.
	Token   string    `json:"token"`
	Expires time.Time `json:"expires"`
	Created time.Time `json:"created"`
}

// Expired says whether the agent's token no longer works.
func (a Agent) Expired(now time.Time) bool { return !a.Expires.IsZero() && now.After(a.Expires) }

// DefaultAgentTools are what a new agent may call: everything that reads,
// and proposing writes.
var DefaultAgentTools = AgentTools{Schema: true, Sample: true, Read: true, Write: true, Saved: true, Organize: true}

var agentIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// AgentID makes an ID from a name: "Claude Code" is "claude-code".
func AgentID(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case b.Len() > 0 && !dash:
			b.WriteByte('-')
			dash = true
		}
	}
	id := strings.Trim(b.String(), "-")
	if len(id) > 40 {
		id = strings.TrimRight(id[:40], "-")
	}
	if id == "" {
		id = "agent"
	}
	return id
}

func newToken() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return "rida_" + base64.RawURLEncoding.EncodeToString(b)
}

// Errors from Agents.
var (
	ErrNoAgent      = errors.New("no agent with this ID")
	ErrAgentToken   = errors.New("this agent's token is not the one Rida gave it; copy its settings from Rida again")
	ErrAgentIDTaken = errors.New("another agent already has this ID")
)

// Agents keeps the agents in a file only the user can read.
type Agents struct {
	path string
	mu   sync.Mutex
}

// NewAgents keeps agents in dir/agents.json.
func NewAgents(dir string) *Agents {
	return &Agents{path: filepath.Join(dir, "agents.json")}
}

func (s *Agents) load() ([]Agent, error) {
	b, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return []Agent{}, nil
	}
	if err != nil {
		return nil, err
	}
	var all []Agent
	if err := json.Unmarshal(b, &all); err != nil {
		return nil, fmt.Errorf("read %s: %w", s.path, err)
	}
	return all, nil
}

func (s *Agents) write(all []Agent) error {
	b, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// List lists the agents in the order they were added.
func (s *Agents) List() ([]Agent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.load()
}

// Get finds an agent by ID.
func (s *Agents) Get(id string) (Agent, error) {
	all, err := s.List()
	if err != nil {
		return Agent{}, err
	}
	for _, a := range all {
		if a.ID == id {
			return a, nil
		}
	}
	return Agent{}, ErrNoAgent
}

// Add adds an agent with a new token. Its ID is made from its name when
// empty.
func (s *Agents) Add(a Agent, now time.Time) (Agent, error) {
	a.Name = strings.TrimSpace(a.Name)
	if a.Name == "" {
		return a, errors.New("give the agent a name")
	}
	if a.ID == "" {
		a.ID = AgentID(a.Name)
	}
	if !agentIDRe.MatchString(a.ID) {
		return a, errors.New("an agent's ID is lower case letters, digits and dashes")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.load()
	if err != nil {
		return a, err
	}
	for _, x := range all {
		if x.ID == a.ID {
			return a, ErrAgentIDTaken
		}
	}
	a.Token, a.Created, a.Expires = newToken(), now.UTC().Truncate(time.Second), now.Add(AgentAccess).UTC().Truncate(time.Second)
	if a.Connections == nil {
		a.Connections = []string{}
	}
	return a, s.write(append(all, a))
}

// Update changes an agent with f and saves it.
func (s *Agents) Update(id string, f func(*Agent) error) (Agent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.load()
	if err != nil {
		return Agent{}, err
	}
	for i := range all {
		if all[i].ID != id {
			continue
		}
		a := all[i]
		if err := f(&a); err != nil {
			return all[i], err
		}
		a.ID, a.Token, a.Created = all[i].ID, all[i].Token, all[i].Created
		a.Name = strings.TrimSpace(a.Name)
		if a.Name == "" {
			return all[i], errors.New("give the agent a name")
		}
		if a.Connections == nil {
			a.Connections = []string{}
		}
		all[i] = a
		return a, s.write(all)
	}
	return Agent{}, ErrNoAgent
}

// Rotate gives an agent a new token, good for AgentAccess; the old one
// stops working.
func (s *Agents) Rotate(id string, now time.Time) (Agent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.load()
	if err != nil {
		return Agent{}, err
	}
	for i := range all {
		if all[i].ID == id {
			all[i].Token, all[i].Expires = newToken(), now.Add(AgentAccess).UTC().Truncate(time.Second)
			return all[i], s.write(all)
		}
	}
	return Agent{}, ErrNoAgent
}

// Delete removes an agent; its token stops working.
func (s *Agents) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.load()
	if err != nil {
		return err
	}
	for i := range all {
		if all[i].ID == id {
			return s.write(append(all[:i], all[i+1:]...))
		}
	}
	return ErrNoAgent
}

// Authenticate finds the agent a bridge speaks for, checking its token.
func (s *Agents) Authenticate(id, token string) (Agent, error) {
	a, err := s.Get(id)
	if err != nil {
		return a, err
	}
	if subtle.ConstantTimeCompare([]byte(a.Token), []byte(token)) != 1 {
		return Agent{}, ErrAgentToken
	}
	return a, nil
}

// AgentCounts are what an agent did on one day.
type AgentCounts struct {
	Reads    int `json:"reads"`
	Proposed int `json:"proposed"`
	Approved int `json:"approved"`
	Rejected int `json:"rejected"`
	Blocked  int `json:"blocked"`
}

// AgentDay is each agent's counts for one day, and when each was last
// active.
type AgentDay struct {
	Day    string                 `json:"day"`
	Counts map[string]AgentCounts `json:"counts"`
	Last   map[string]time.Time   `json:"last"`
}

// AgentActivity counts what agents do each day.
type AgentActivity struct {
	path string
	mu   sync.Mutex
	day  *AgentDay
}

// NewAgentActivity keeps the counts in dir/agent-activity.json.
func NewAgentActivity(dir string) *AgentActivity {
	return &AgentActivity{path: filepath.Join(dir, "agent-activity.json")}
}

func (s *AgentActivity) current(now time.Time) *AgentDay {
	if s.day == nil {
		s.day = &AgentDay{}
		if b, err := os.ReadFile(s.path); err == nil {
			_ = json.Unmarshal(b, s.day)
		}
	}
	today := now.Local().Format("2006-01-02")
	if s.day.Day != today {
		s.day.Day, s.day.Counts = today, map[string]AgentCounts{}
	}
	if s.day.Counts == nil {
		s.day.Counts = map[string]AgentCounts{}
	}
	if s.day.Last == nil {
		s.day.Last = map[string]time.Time{}
	}
	return s.day
}

// Add counts one thing an agent did, with f, and marks it active now.
func (s *AgentActivity) Add(agent string, now time.Time, f func(*AgentCounts)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.current(now)
	c := d.Counts[agent]
	if f != nil {
		f(&c)
	}
	d.Counts[agent] = c
	d.Last[agent] = now.UTC().Truncate(time.Second)
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return writeAtomic(s.path, b)
}

// Today is the counts for today.
func (s *AgentActivity) Today(now time.Time) AgentDay {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.current(now)
	out := AgentDay{Day: d.Day, Counts: map[string]AgentCounts{}, Last: map[string]time.Time{}}
	for k, v := range d.Counts {
		out.Counts[k] = v
	}
	for k, v := range d.Last {
		out.Last[k] = v
	}
	return out
}
