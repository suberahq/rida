package store

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/suberahq/rida/internal/policy"
)

// Policies keeps the policies in one YAML file, to review in git. Until
// the file is written, Rida's defaults apply.
type Policies struct {
	path, shown string

	mu     sync.Mutex
	cached []policy.Policy
	mod    time.Time
	size   int64
}

// NewPolicies keeps policies in the file at p, shown to the user as shown.
func NewPolicies(p, shown string) *Policies { return &Policies{path: p, shown: shown} }

// DefaultPoliciesFile is ~/rida/policies.yaml.
func DefaultPoliciesFile() (p, shown string, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", err
	}
	return filepath.Join(home, "rida", "policies.yaml"), "~/rida/policies.yaml", nil
}

// Saved says whether the file is written; until it is, the defaults apply.
func (s *Policies) Saved() bool {
	_, err := os.Stat(s.path)
	return err == nil
}

// Shown is how to show the file.
func (s *Policies) Shown() string { return s.shown }

type policiesFile struct {
	Policies []policy.Policy `yaml:"policies"`
}

// Load reads the policies, or the defaults when the file does not exist.
// It reads the file again only when it changed.
func (s *Policies) Load() ([]policy.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.load()
}

func (s *Policies) load() ([]policy.Policy, error) {
	st, err := os.Stat(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		s.cached = nil
		return policy.Defaults(), nil
	}
	if err != nil {
		return nil, err
	}
	if s.cached != nil && st.ModTime().Equal(s.mod) && st.Size() == s.size {
		return slices.Clone(s.cached), nil
	}
	b, err := os.ReadFile(s.path)
	if err != nil {
		return nil, err
	}
	ps, err := ParsePolicies(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", s.shown, err)
	}
	s.cached, s.mod, s.size = ps, st.ModTime(), st.Size()
	return slices.Clone(ps), nil
}

// ParsePolicies reads policies from YAML, checking each.
func ParsePolicies(b []byte) ([]policy.Policy, error) {
	var f policiesFile
	if err := yaml.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("not valid YAML: %w", err)
	}
	return checkPolicies(f.Policies)
}

func checkPolicies(in []policy.Policy) ([]policy.Policy, error) {
	out := make([]policy.Policy, 0, len(in))
	names := map[string]bool{}
	envs := map[string]bool{}
	conns := map[string]string{}
	for _, p := range in {
		p = p.Tidy()
		if err := p.Validate(); err != nil {
			return nil, err
		}
		if names[p.Name] {
			return nil, fmt.Errorf("two policies are named %s", p.Name)
		}
		names[p.Name] = true
		if p.For != "" {
			if envs[p.For] {
				return nil, fmt.Errorf("two policies are for %s connections", p.For)
			}
			envs[p.For] = true
		}
		for _, c := range p.Connections {
			if other, ok := conns[c]; ok {
				return nil, fmt.Errorf("%s is named by both %s and %s", c, other, p.Name)
			}
			conns[c] = p.Name
		}
		if p.Connections == nil {
			p.Connections = []string{}
		}
		if p.Blocked == nil {
			p.Blocked = []string{}
		}
		out = append(out, p)
	}
	return out, nil
}

// Save writes the policies, whole, after checking them.
func (s *Policies) Save(ps []policy.Policy) ([]policy.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.save(ps)
}

func (s *Policies) save(ps []policy.Policy) ([]policy.Policy, error) {
	ps, err := checkPolicies(ps)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	b.WriteString("# Rida policies: who may write to each connection, and the limits on\n")
	b.WriteString("# every write. A connection uses the policy that names it, or else the\n")
	b.WriteString("# one for its environment. Rida's core enforces them; models and agents\n")
	b.WriteString("# cannot read or change them.\n")
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(policiesFile{Policies: ps}); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	if err := writeAtomic(s.path, b.Bytes()); err != nil {
		return nil, err
	}
	s.cached = nil
	return ps, nil
}

// Update reads, changes and writes the policies as one step.
func (s *Policies) Update(f func([]policy.Policy) ([]policy.Policy, error)) ([]policy.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ps, err := s.load()
	if err != nil {
		return nil, err
	}
	ps, err = f(ps)
	if err != nil {
		return nil, err
	}
	return s.save(ps)
}

// RenameConnection follows a connection's new name in the policies that
// name it. The file is written only when one does.
func (s *Policies) RenameConnection(from, to string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := os.Stat(s.path); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	ps, err := s.load()
	if err != nil {
		return err
	}
	changed := false
	for i, p := range ps {
		if j := slices.Index(p.Connections, from); j >= 0 {
			ps[i].Connections = slices.Clone(p.Connections)
			ps[i].Connections[j] = to
			changed = true
		}
	}
	if !changed {
		return nil
	}
	_, err = s.save(ps)
	return err
}
