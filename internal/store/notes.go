package store

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"go.yaml.in/yaml/v4"
)

// TermKind is what a term names: a number to compute, or rows to pick.
type TermKind string

const (
	// TermMetric is computed: its SQL is an aggregate expression, such as
	// sum(orders.total) FILTER (WHERE orders.status = 'paid').
	TermMetric TermKind = "metric"
	// TermFilter picks rows: its SQL is a condition, such as
	// orders.status = 'pending' AND orders.created_at < now() - interval '1 day'.
	TermFilter TermKind = "filter"
)

// Term is a word the team uses about its data, and how to compute it.
// Ask Rida reads terms to answer questions in the team's own words.
type Term struct {
	Name    string   `yaml:"name" json:"name"`
	Kind    TermKind `yaml:"kind" json:"kind"`
	Meaning string   `yaml:"meaning,omitempty" json:"meaning"`
	// SQL is how to calculate it, with columns named table.column.
	SQL string `yaml:"sql,omitempty" json:"sql"`
	// Aliases are other words for it, as "revenue" for "Paid revenue".
	Aliases []string `yaml:"aliases,omitempty,flow" json:"aliases"`
	// TimeColumn is the column that dates it, as orders.created_at.
	TimeColumn string `yaml:"time_column,omitempty" json:"timeColumn"`
	// Draft marks a term Rida wrote that nobody has reviewed. Ask Rida
	// does not use drafts.
	Draft bool `yaml:"draft,omitempty" json:"draft"`
}

// ColumnNote says what a column holds, beyond its name and type.
type ColumnNote struct {
	Note string `json:"note"`
	// Draft marks a note Rida wrote that nobody has reviewed.
	Draft bool `json:"draft"`
}

// MarshalYAML writes a reviewed note as a plain string, so the file reads
// as column: note.
func (c ColumnNote) MarshalYAML() (any, error) {
	if !c.Draft {
		return c.Note, nil
	}
	return struct {
		Note  string `yaml:"note"`
		Draft bool   `yaml:"draft"`
	}{c.Note, true}, nil
}

// UnmarshalYAML reads a note written either way.
func (c *ColumnNote) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		*c = ColumnNote{Note: n.Value}
		return nil
	}
	var v struct {
		Note  string `yaml:"note"`
		Draft bool   `yaml:"draft"`
	}
	if err := n.Decode(&v); err != nil {
		return err
	}
	*c = ColumnNote{Note: v.Note, Draft: v.Draft}
	return nil
}

// TableNotes are the notes on one table.
type TableNotes struct {
	// Note is about the table as a whole.
	Note    string                `yaml:"note,omitempty" json:"note"`
	Columns map[string]ColumnNote `yaml:"columns,omitempty" json:"columns"`
}

// Notes are a connection's semantic notes: its terms, and notes on its
// tables keyed by schema.table (or table, for engines without schemas).
type Notes struct {
	Terms  []Term                `yaml:"terms,omitempty" json:"terms"`
	Tables map[string]TableNotes `yaml:"tables,omitempty" json:"tables"`
}

// Term finds a term by name, ignoring case.
func (n Notes) Term(name string) (Term, bool) {
	for _, t := range n.Terms {
		if strings.EqualFold(t.Name, name) {
			return t, true
		}
	}
	return Term{}, false
}

// Reviewed is the notes without drafts: what Ask Rida may rely on.
func (n Notes) Reviewed() Notes {
	out := Notes{Tables: map[string]TableNotes{}}
	for _, t := range n.Terms {
		if !t.Draft {
			out.Terms = append(out.Terms, t)
		}
	}
	for name, t := range n.Tables {
		cols := map[string]ColumnNote{}
		for c, cn := range t.Columns {
			if !cn.Draft && strings.TrimSpace(cn.Note) != "" {
				cols[c] = cn
			}
		}
		if len(cols) > 0 || strings.TrimSpace(t.Note) != "" {
			out.Tables[name] = TableNotes{Note: t.Note, Columns: cols}
		}
	}
	return out
}

// Empty reports whether there is nothing in the notes.
func (n Notes) Empty() bool { return len(n.Terms) == 0 && len(n.Tables) == 0 }

// NotesStore keeps each connection's notes in a file a team can review in
// git: <root>/<connection>/notes.yaml.
type NotesStore struct {
	root, shown string
	mu          sync.Mutex
}

// NewNotes keeps notes under root, shown to the user as shown.
func NewNotes(root, shown string) *NotesStore { return &NotesStore{root: root, shown: shown} }

// DefaultNotesDir is ~/rida/notes.
func DefaultNotesDir() (dir, shown string, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", err
	}
	return filepath.Join(home, "rida", "notes"), "~/rida/notes", nil
}

// Root is the folder holding a folder per connection.
func (s *NotesStore) Root() string { return s.root }

func (s *NotesStore) file(connection string) string {
	return filepath.Join(s.root, ConnectionFolder(connection), "notes.yaml")
}

// Shown is how to show the connection's notes file.
func (s *NotesStore) Shown(connection string) string {
	return path.Join(s.shown, ConnectionFolder(connection), "notes.yaml")
}

// Load reads the connection's notes; a missing file has none.
func (s *NotesStore) Load(connection string) (Notes, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.load(connection)
}

func (s *NotesStore) load(connection string) (Notes, error) {
	b, err := os.ReadFile(s.file(connection))
	if errors.Is(err, fs.ErrNotExist) {
		return Notes{Terms: []Term{}, Tables: map[string]TableNotes{}}, nil
	}
	if err != nil {
		return Notes{}, err
	}
	var n Notes
	if err := yaml.Unmarshal(b, &n); err != nil {
		return Notes{}, fmt.Errorf("%s is not valid YAML: %w", s.Shown(connection), err)
	}
	return tidy(n), nil
}

// Save writes the connection's notes, whole.
func (s *NotesStore) Save(connection string, n Notes) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.save(connection, n)
}

func (s *NotesStore) save(connection string, n Notes) error {
	n = tidy(n)
	if err := validate(n); err != nil {
		return err
	}
	var b bytes.Buffer
	b.WriteString("# Semantic notes for " + strings.TrimSpace(connection) + ".\n")
	b.WriteString("# Ask Rida reads them to answer in your team's words. Entries marked draft\n")
	b.WriteString("# were written by Rida and are not used until someone reviews them.\n")
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(n); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	f := s.file(connection)
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		return err
	}
	tmp := f + ".tmp"
	if err := os.WriteFile(tmp, b.Bytes(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, f)
}

// Update reads, changes and writes the connection's notes as one step.
func (s *NotesStore) Update(connection string, f func(*Notes) error) (Notes, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.load(connection)
	if err != nil {
		return Notes{}, err
	}
	if err := f(&n); err != nil {
		return Notes{}, err
	}
	if err := s.save(connection, n); err != nil {
		return Notes{}, err
	}
	return tidy(n), nil
}

// RenameConnection moves the notes to the connection's new name.
func (s *NotesStore) RenameConnection(from, to string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return MoveConnectionFolder(s.root, from, to)
}

// tidy trims what was typed, drops empty notes and keeps terms in a
// stable order, so the file changes only where the notes do.
func tidy(n Notes) Notes {
	out := Notes{Terms: []Term{}, Tables: map[string]TableNotes{}}
	for _, t := range n.Terms {
		t.Name = strings.TrimSpace(t.Name)
		t.Meaning = strings.TrimSpace(t.Meaning)
		t.SQL = strings.TrimSpace(t.SQL)
		t.TimeColumn = strings.TrimSpace(t.TimeColumn)
		if t.Kind != TermFilter {
			t.Kind = TermMetric
		}
		var aliases []string
		for _, a := range t.Aliases {
			if a = strings.TrimSpace(a); a != "" && !slices.ContainsFunc(aliases, func(b string) bool { return strings.EqualFold(a, b) }) {
				aliases = append(aliases, a)
			}
		}
		t.Aliases = aliases
		if t.Name != "" {
			out.Terms = append(out.Terms, t)
		}
	}
	slices.SortStableFunc(out.Terms, func(a, b Term) int { return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) })
	for name, t := range n.Tables {
		name = strings.TrimSpace(name)
		cols := map[string]ColumnNote{}
		for c, cn := range t.Columns {
			cn.Note = strings.TrimSpace(cn.Note)
			if c = strings.TrimSpace(c); c != "" && cn.Note != "" {
				cols[c] = cn
			}
		}
		t.Note = strings.TrimSpace(t.Note)
		if name == "" || (len(cols) == 0 && t.Note == "") {
			continue
		}
		if len(cols) == 0 {
			cols = nil
		}
		out.Tables[name] = TableNotes{Note: t.Note, Columns: cols}
	}
	return out
}

func validate(n Notes) error {
	seen := map[string]int{}
	for i, t := range n.Terms {
		for _, w := range append([]string{t.Name}, t.Aliases...) {
			k := strings.ToLower(w)
			if j, ok := seen[k]; ok && j != i {
				if strings.EqualFold(n.Terms[j].Name, t.Name) {
					return fmt.Errorf("there are two terms called %s", t.Name)
				}
				return fmt.Errorf("%q is used by both %s and %s; a word can mean one term", w, n.Terms[j].Name, t.Name)
			}
			seen[k] = i
		}
	}
	return nil
}
