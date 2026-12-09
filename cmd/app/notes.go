package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/ai"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

// NotesService serves the semantic notes page: the terms a team uses about
// its data and notes on its columns, kept per connection in a YAML file
// Ask Rida reads.
type NotesService struct {
	mgr     coreManager
	history *historyRecorder
	notes   *store.NotesStore
	uses    *store.TermUses
	saved   *store.SavedQueries
	ai      *AIService
	log     *slog.Logger
	now     func() time.Time
}

// coreManager is what notes need of the session manager.
type coreManager interface {
	Objects(ctx context.Context, sessionID string) ([]driver.Object, error)
	Structure(ctx context.Context, sessionID string, o driver.Object) (driver.TableStructure, error)
	QueryReadOnly(ctx context.Context, sessionID, sql string, args []any, maxRows int, timeout time.Duration) ([]driver.Column, [][]*string, bool, error)
}

// NotesView is a connection's notes, with where they are kept and how
// often each term was used.
type NotesView struct {
	store.Notes
	// File is the notes file, as shown to the user.
	File       string `json:"file"`
	Connection string `json:"connection"`
	// Asked counts the Ask Rida questions that used each term in the last
	// 30 days, by lower-case name.
	Asked map[string]int `json:"asked"`
	// Saved counts the connection's saved queries that name each term, by
	// lower-case name.
	Saved map[string]int `json:"saved"`
}

// notesTimeout bounds drafting and trying, which call the model.
const notesTimeout = 2 * time.Minute

func (s *NotesService) connection(sessionID string) (store.Connection, error) {
	c, ok := s.history.connection(sessionID)
	if !ok || strings.TrimSpace(c.Name) == "" {
		return store.Connection{}, errors.New("notes are kept for saved connections; save this connection first")
	}
	return c, nil
}

func (s *NotesService) view(c store.Connection, n store.Notes) NotesView {
	v := NotesView{Notes: n, File: s.notes.Shown(c.Name), Connection: c.Name, Saved: map[string]int{}}
	if s.uses != nil {
		v.Asked = s.uses.Counts(c.ID, s.clock())
	} else {
		v.Asked = map[string]int{}
	}
	if s.saved != nil {
		if list, err := s.saved.For(c.Name).List(); err == nil {
			for _, t := range n.Terms {
				for _, q := range list.Queries {
					if len(matchTerms([]store.Term{t}, q.Name+"\n"+q.Description)) > 0 || (t.SQL != "" && strings.Contains(squash(q.SQL), squash(t.SQL))) {
						v.Saved[strings.ToLower(t.Name)]++
					}
				}
			}
		}
	}
	return v
}

func (s *NotesService) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// squash lowers and drops spaces, to find a term's SQL inside a query.
func squash(sql string) string {
	return strings.Join(strings.Fields(strings.ToLower(sql)), "")
}

// Get reads the session's connection's notes.
func (s *NotesService) Get(sessionID string) (NotesView, error) {
	c, err := s.connection(sessionID)
	if err != nil {
		return NotesView{}, err
	}
	n, err := s.notes.Load(c.Name)
	if err != nil {
		return NotesView{}, err
	}
	return s.view(c, n), nil
}

// SaveTerm saves a term as reviewed. previous is the name it was saved
// under, to rename it; empty for a new term.
func (s *NotesService) SaveTerm(sessionID, previous string, t store.Term) (NotesView, error) {
	c, err := s.connection(sessionID)
	if err != nil {
		return NotesView{}, err
	}
	t.Name = strings.TrimSpace(t.Name)
	if t.Name == "" {
		return NotesView{}, errors.New("give the term a name")
	}
	t.Draft = false
	n, err := s.notes.Update(c.Name, func(n *store.Notes) error {
		i := slices.IndexFunc(n.Terms, func(x store.Term) bool { return previous != "" && strings.EqualFold(x.Name, previous) })
		if j := slices.IndexFunc(n.Terms, func(x store.Term) bool { return strings.EqualFold(x.Name, t.Name) }); j >= 0 && j != i {
			return fmt.Errorf("there is already a term called %s", n.Terms[j].Name)
		}
		if i >= 0 {
			n.Terms[i] = t
		} else {
			n.Terms = append(n.Terms, t)
		}
		return nil
	})
	if err != nil {
		return NotesView{}, err
	}
	if previous != "" && s.uses != nil {
		_ = s.uses.Rename(c.ID, previous, t.Name)
	}
	return s.view(c, n), nil
}

// DeleteTerm removes a term.
func (s *NotesService) DeleteTerm(sessionID, name string) (NotesView, error) {
	c, err := s.connection(sessionID)
	if err != nil {
		return NotesView{}, err
	}
	n, err := s.notes.Update(c.Name, func(n *store.Notes) error {
		n.Terms = slices.DeleteFunc(n.Terms, func(x store.Term) bool { return strings.EqualFold(x.Name, name) })
		return nil
	})
	if err != nil {
		return NotesView{}, err
	}
	return s.view(c, n), nil
}

// SaveTable replaces a table's notes. table is schema.table.
func (s *NotesService) SaveTable(sessionID, table string, notes store.TableNotes) (NotesView, error) {
	c, err := s.connection(sessionID)
	if err != nil {
		return NotesView{}, err
	}
	if strings.TrimSpace(table) == "" {
		return NotesView{}, errors.New("no table to save notes for")
	}
	n, err := s.notes.Update(c.Name, func(n *store.Notes) error {
		if n.Tables == nil {
			n.Tables = map[string]store.TableNotes{}
		}
		n.Tables[table] = notes
		return nil
	})
	if err != nil {
		return NotesView{}, err
	}
	return s.view(c, n), nil
}

// tableKey is how notes name a table: schema.table, or table alone for
// engines without schemas.
func tableKey(o driver.Object) string {
	if o.Schema == "" {
		return o.Name
	}
	return o.Schema + "." + o.Name
}

// termWord finds a whole word or phrase, ignoring case.
func termWord(w string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)(^|[^\pL\pN_])` + regexp.QuoteMeta(strings.TrimSpace(w)) + `($|[^\pL\pN_])`)
}

// matchTerms is the names of the terms a text uses, by name or another
// name, in order.
func matchTerms(terms []store.Term, text string) []string {
	var out []string
	for _, t := range terms {
		for _, w := range append([]string{t.Name}, t.Aliases...) {
			if strings.TrimSpace(w) != "" && termWord(w).MatchString(text) {
				out = append(out, t.Name)
				break
			}
		}
	}
	return out
}

// columnRef finds table.column and schema.table.column in a term's SQL.
var columnRef = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*)\.([A-Za-z_][A-Za-z0-9_]*)(?:\.([A-Za-z_][A-Za-z0-9_]*))?\b`)

// termTables is the tables a term's SQL and time column name.
func termTables(objs []driver.Object, terms ...store.Term) []driver.Object {
	var out []driver.Object
	for _, t := range terms {
		for _, m := range columnRef.FindAllStringSubmatch(t.SQL+" "+t.TimeColumn, -1) {
			name := m[1]
			if m[3] != "" {
				name = m[1] + "." + m[2]
			}
			if o, ok := findObject(objs, name); ok && !slices.ContainsFunc(out, func(x driver.Object) bool { return sameObj(x, o) }) {
				out = append(out, o)
			}
		}
	}
	return out
}

func sameObj(a, b driver.Object) bool { return a.Schema == b.Schema && a.Name == b.Name }

// notesText writes notes for the model: reviewed terms, then column notes.
func notesText(n store.Notes) string {
	var b strings.Builder
	if len(n.Terms) > 0 {
		b.WriteString("Terms the team uses. When a question uses a term or one of its other names, use the term's SQL as written:\n")
		for i, t := range n.Terms {
			if i == 80 {
				b.WriteString("… and more terms.\n")
				break
			}
			fmt.Fprintf(&b, "- %s (%s", t.Name, t.Kind)
			if len(t.Aliases) > 0 {
				fmt.Fprintf(&b, "; also called %s", strings.Join(t.Aliases, ", "))
			}
			b.WriteString(")")
			if t.Meaning != "" {
				b.WriteString(": " + oneLine(t.Meaning))
			}
			if t.SQL != "" {
				b.WriteString("\n  SQL: " + oneLine(t.SQL))
			}
			if t.TimeColumn != "" {
				b.WriteString("\n  Dated by " + t.TimeColumn)
			}
			b.WriteString("\n")
		}
	}
	keys := make([]string, 0, len(n.Tables))
	for k := range n.Tables {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if len(keys) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString("Notes on tables and columns:\n")
		for _, k := range keys {
			t := n.Tables[k]
			fmt.Fprintf(&b, "- %s", k)
			if t.Note != "" {
				b.WriteString(": " + oneLine(t.Note))
			}
			b.WriteString("\n")
			cols := make([]string, 0, len(t.Columns))
			for c := range t.Columns {
				cols = append(cols, c)
			}
			slices.Sort(cols)
			for _, c := range cols {
				fmt.Fprintf(&b, "  %s: %s\n", c, oneLine(t.Columns[c].Note))
			}
		}
	}
	return b.String()
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// model is the client notes use: the one Ask Rida would use for this
// connection, under the same rules for production.
func (s *NotesService) model(c store.Connection) (ai.Client, error) {
	settings, err := s.ai.file.Load()
	if err != nil {
		return nil, err
	}
	p, err := pickProvider(settings, c.Environment == store.EnvProduction)
	if err != nil {
		return nil, err
	}
	client, _, err := s.ai.client(p)
	return client, err
}

// describeTables writes tables' columns for the model: names, types,
// keys and allowed values. No rows.
func (s *NotesService) describeTables(ctx context.Context, sessionID string, objs []driver.Object) string {
	var b strings.Builder
	for _, o := range objs {
		st, err := s.mgr.Structure(ctx, sessionID, o)
		if err != nil {
			continue
		}
		fmt.Fprintf(&b, "%s (%s)\n", tableKey(o), o.Kind)
		for _, col := range st.Columns {
			fmt.Fprintf(&b, "  %s %s", col.Name, col.Type)
			if col.NotNull {
				b.WriteString(" not null")
			}
			if len(col.Keys) > 0 {
				b.WriteString(" [" + strings.Join(col.Keys, ", ") + "]")
			}
			if len(col.Choices) > 0 {
				b.WriteString(" one of: " + strings.Join(col.Choices, ", "))
			}
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// askOnce asks the model once and returns the input of the tool it called.
func askOnce(ctx context.Context, client ai.Client, system, prompt string, tool ai.Tool, into any) error {
	resp, err := client.Chat(ctx, ai.Request{
		System:   system,
		Messages: []ai.Message{{Role: ai.RoleUser, Text: prompt}},
		Tools:    []ai.Tool{tool},
	})
	if err != nil {
		return err
	}
	switch resp.Stop {
	case ai.StopRefusal:
		return errors.New("the model declined this")
	case ai.StopMaxTokens:
		return errors.New("the model's answer was cut off at its length limit; try fewer tables")
	}
	for _, c := range resp.Message.ToolCalls {
		if c.Name == tool.Name {
			if err := json.Unmarshal(c.Input, into); err != nil {
				return fmt.Errorf("the model's answer could not be read: %w", err)
			}
			return nil
		}
	}
	return errors.New("the model answered without using its form; try again")
}

// DraftResult is what drafting added.
type DraftResult struct {
	Notes   NotesView `json:"notes"`
	Terms   int       `json:"terms"`
	Columns int       `json:"columns"`
}

// maxDraftTables bounds one draft, to keep the request small.
const maxDraftTables = 12

// Draft asks the model to write notes for tables, from their structure
// alone, and keeps them as drafts to review. With no tables named, it
// drafts for the tables with the fewest notes. Notes already written are
// never replaced.
func (s *NotesService) Draft(ctx context.Context, sessionID string, tables []string) (DraftResult, error) {
	c, err := s.connection(sessionID)
	if err != nil {
		return DraftResult{}, err
	}
	client, err := s.model(c)
	if err != nil {
		return DraftResult{}, err
	}
	cur, err := s.notes.Load(c.Name)
	if err != nil {
		return DraftResult{}, err
	}
	objs, err := s.mgr.Objects(ctx, sessionID)
	if err != nil {
		return DraftResult{}, err
	}
	var pick []driver.Object
	if len(tables) > 0 {
		for _, t := range tables {
			if o, ok := findObject(objs, t); ok {
				pick = append(pick, o)
			}
		}
	} else {
		for _, o := range objs {
			if o.Kind == driver.KindTable {
				pick = append(pick, o)
			}
		}
		slices.SortStableFunc(pick, func(a, b driver.Object) int {
			return len(cur.Tables[tableKey(a)].Columns) - len(cur.Tables[tableKey(b)].Columns)
		})
	}
	if len(pick) == 0 {
		return DraftResult{}, errors.New("there are no tables to write notes for")
	}
	pick = pick[:min(len(pick), maxDraftTables)]

	ctx, cancel := context.WithTimeout(ctx, notesTimeout)
	defer cancel()
	prompt := "Tables:\n\n" + s.describeTables(ctx, sessionID, pick)
	if !cur.Empty() {
		prompt += "\nNotes already written (do not repeat them):\n" + notesText(cur)
	}
	var out struct {
		Columns []struct {
			Table, Column, Note string
		} `json:"columns"`
		Terms []struct {
			Name       string   `json:"name"`
			Kind       string   `json:"kind"`
			Meaning    string   `json:"meaning"`
			SQL        string   `json:"sql"`
			Aliases    []string `json:"aliases"`
			TimeColumn string   `json:"time_column"`
		} `json:"terms"`
	}
	if err := askOnce(ctx, client, draftPrompt, prompt, draftTool, &out); err != nil {
		return DraftResult{}, err
	}

	res := DraftResult{}
	n, err := s.notes.Update(c.Name, func(n *store.Notes) error {
		if n.Tables == nil {
			n.Tables = map[string]store.TableNotes{}
		}
		for _, d := range out.Columns {
			o, ok := findObject(pick, d.Table)
			if !ok || strings.TrimSpace(d.Note) == "" || strings.TrimSpace(d.Column) == "" {
				continue
			}
			k := tableKey(o)
			t := n.Tables[k]
			if t.Columns == nil {
				t.Columns = map[string]store.ColumnNote{}
			}
			if _, has := t.Columns[d.Column]; has {
				continue
			}
			t.Columns[d.Column] = store.ColumnNote{Note: d.Note, Draft: true}
			n.Tables[k] = t
			res.Columns++
		}
		words := map[string]bool{}
		for _, t := range n.Terms {
			for _, w := range append([]string{t.Name}, t.Aliases...) {
				words[strings.ToLower(w)] = true
			}
		}
		for _, d := range out.Terms {
			name := strings.TrimSpace(d.Name)
			if name == "" || words[strings.ToLower(name)] || strings.TrimSpace(d.SQL) == "" {
				continue
			}
			words[strings.ToLower(name)] = true
			var aliases []string
			for _, a := range d.Aliases {
				if a = strings.TrimSpace(a); a != "" && !words[strings.ToLower(a)] {
					words[strings.ToLower(a)] = true
					aliases = append(aliases, a)
				}
			}
			n.Terms = append(n.Terms, store.Term{
				Name: name, Kind: store.TermKind(d.Kind), Meaning: d.Meaning, SQL: d.SQL,
				Aliases: aliases, TimeColumn: d.TimeColumn, Draft: true,
			})
			res.Terms++
		}
		return nil
	})
	if err != nil {
		return DraftResult{}, err
	}
	res.Notes = s.view(c, n)
	return res, nil
}

const draftPrompt = `You write semantic notes for a database, for the people who query it and for Ask Rida, an assistant that writes SQL for them. You see only the tables' structure, never their rows.

Write a note for a column only where its name and type leave something out: units and currency, what each status or code means, time zones, whether an amount includes tax, which of two similar columns to use, a trap to avoid. Do not restate the name or the type. Keep each note to one sentence, in plain words. Where you are guessing from the name, say "probably".

Then suggest up to five terms the team likely uses about this data: metrics (a number such as revenue or refund rate; SQL is an aggregate expression) and filters (a set of rows such as active customer; SQL is a condition). Name columns as table.column in the SQL. Give other names people would say, and the column that dates the term.

Everything you write is kept as a draft for the team to review. Call save_notes once.`

var draftTool = ai.Tool{
	Name:        "save_notes",
	Description: "Save the drafted notes and terms for the team to review.",
	Schema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"columns": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"table":  map[string]any{"type": "string", "description": "schema.table as given"},
						"column": map[string]any{"type": "string"},
						"note":   map[string]any{"type": "string", "description": "One sentence"},
					},
					"required": []string{"table", "column", "note"},
				},
			},
			"terms": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"name":        map[string]any{"type": "string", "description": "As people say it, as \"Paid revenue\""},
						"kind":        map[string]any{"type": "string", "enum": []string{"metric", "filter"}},
						"meaning":     map[string]any{"type": "string", "description": "What it means, in one or two sentences"},
						"sql":         map[string]any{"type": "string", "description": "An aggregate expression for a metric, a condition for a filter, columns as table.column"},
						"aliases":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"time_column": map[string]any{"type": "string", "description": "table.column that dates it"},
					},
					"required": []string{"name", "kind", "sql"},
				},
			},
		},
		"required": []string{"columns", "terms"},
	},
}

// TermOption is one way to settle a question a term leaves open.
type TermOption struct {
	Label string `json:"label"`
	// Note is the sentence to add to the term's meaning.
	Note string `json:"note"`
}

// TermTry is the SQL Ask Rida would write for a question with a term.
type TermTry struct {
	SQL string `json:"sql"`
	// Explanation says how the term was used, and what the SQL would have
	// been without it.
	Explanation string `json:"explanation"`
	// Decision is a question the term leaves open; empty when none.
	Decision string       `json:"decision"`
	Options  []TermOption `json:"options"`
	// Checked is true when the database planned the SQL without errors.
	Checked     bool   `json:"checked"`
	CheckDetail string `json:"checkDetail"`
}

// Try asks the model for the SQL it would write for a question, given the
// connection's terms with t as edited, so a term can be tried before it
// is saved. The SQL is planned, not run.
func (s *NotesService) Try(ctx context.Context, sessionID, previous string, t store.Term, question string) (TermTry, error) {
	c, err := s.connection(sessionID)
	if err != nil {
		return TermTry{}, err
	}
	question = strings.TrimSpace(question)
	if question == "" {
		return TermTry{}, errors.New("write a question to try")
	}
	client, err := s.model(c)
	if err != nil {
		return TermTry{}, err
	}
	cur, err := s.notes.Load(c.Name)
	if err != nil {
		return TermTry{}, err
	}
	n := cur.Reviewed()
	n.Terms = slices.DeleteFunc(n.Terms, func(x store.Term) bool {
		return strings.EqualFold(x.Name, t.Name) || (previous != "" && strings.EqualFold(x.Name, previous))
	})
	t.Draft = false
	n.Terms = append([]store.Term{t}, n.Terms...)

	objs, err := s.mgr.Objects(ctx, sessionID)
	if err != nil {
		return TermTry{}, err
	}
	used := []store.Term{t}
	for _, name := range matchTerms(n.Terms, question) {
		if x, ok := n.Term(name); ok && !strings.EqualFold(name, t.Name) {
			used = append(used, x)
		}
	}
	tables := termTables(objs, used...)
	ctx, cancel := context.WithTimeout(ctx, notesTimeout)
	defer cancel()
	prompt := fmt.Sprintf("Question: %s\n\nToday is %s.\n\n%s\nTables:\n\n%s", question, s.clock().Format("2006-01-02"), notesText(n), s.describeTables(ctx, sessionID, tables))
	var out struct {
		SQL         string       `json:"sql"`
		Explanation string       `json:"explanation"`
		Decision    string       `json:"decision"`
		Options     []TermOption `json:"options"`
	}
	if err := askOnce(ctx, client, tryPrompt(engineLabel(c.Driver))+engineNote(c.Driver), prompt, tryTool, &out); err != nil {
		return TermTry{}, err
	}
	res := TermTry{SQL: strings.TrimSpace(out.SQL), Explanation: strings.TrimSpace(out.Explanation), Decision: strings.TrimSpace(out.Decision)}
	if res.Decision != "" {
		for _, o := range out.Options {
			if strings.TrimSpace(o.Label) != "" && strings.TrimSpace(o.Note) != "" {
				res.Options = append(res.Options, o)
			}
		}
	}
	if res.Options == nil {
		res.Options = []TermOption{}
	}
	if res.SQL == "" {
		return res, errors.New("the model wrote no SQL for this question")
	}
	if err := readOnlyPolicy(res.SQL); err != nil {
		res.CheckDetail = err.Error()
		return res, nil
	}
	// EXPLAIN plans it without running it, in a read-only transaction.
	_, _, _, err = s.mgr.QueryReadOnly(ctx, sessionID, "EXPLAIN "+res.SQL, nil, 1000, readTimeout)
	res.Checked = err == nil
	if err != nil {
		res.CheckDetail = err.Error()
	}
	return res, nil
}

func tryPrompt(engine string) string {
	return `You are Ask Rida, the assistant in Rida, a database client. The user is writing a term for their team's semantic notes and wants to see the SQL you would write with it. Write one read-only ` + engine + ` statement that answers the question, using the terms' SQL as written when the question uses a term or one of its other names. Return the label or date first and the numbers after, ordered by the label.

In explanation, say in one or two sentences which term you matched and to what word, and what you would have written without it. If the term leaves a real question open for this question, such as amounts in several currencies, or whether refunds count, put it in decision as one question, with two or three options, each with a short label and the sentence to add to the term's meaning. Otherwise leave decision empty. Call answer once.`
}

var tryTool = ai.Tool{
	Name:        "answer",
	Description: "Give the SQL for the question, and how the terms were used.",
	Schema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"sql":         map[string]any{"type": "string", "description": "One SELECT or WITH statement"},
			"explanation": map[string]any{"type": "string"},
			"decision":    map[string]any{"type": "string", "description": "A question the term leaves open, or empty"},
			"options": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"label": map[string]any{"type": "string", "description": "A few words, for a button"},
						"note":  map[string]any{"type": "string", "description": "The sentence to add to the term's meaning"},
					},
					"required": []string{"label", "note"},
				},
			},
		},
		"required": []string{"sql", "explanation"},
	},
}
