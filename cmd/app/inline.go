package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/ai"
	"github.com/suberahq/rida/internal/policy"
)

// What the query editor asks Ask Rida for.
const (
	// InlineWrite writes a statement from what the user describes.
	InlineWrite = "write"
	// InlineFix corrects the editor's statement, given its error.
	InlineFix = "fix"
	// InlineExplain says what the editor's statement does, in words.
	InlineExplain = "explain"
)

// InlineRequest is one question from the query editor.
type InlineRequest struct {
	// Mode is write, fix or explain.
	Mode string `json:"mode"`
	// Prompt is what the user typed: the query they want, or what to change.
	Prompt string `json:"prompt"`
	// SQL is the editor's text, and Error the error it ended with.
	SQL   string `json:"sql"`
	Error string `json:"error"`
}

// InlineAnswer is Ask Rida's suggestion for the editor, which the user
// accepts or rejects; nothing runs until they do.
type InlineAnswer struct {
	// SQL is the suggested statement; empty for an explanation.
	SQL string `json:"sql"`
	// Note is a line on what it does or what changed, or the explanation.
	Note string `json:"note"`
	// Tables are the tables it uses that the model read.
	Tables []string `json:"tables"`
	// ReadOnly is true when every statement only reads.
	ReadOnly bool `json:"readOnly"`
	// Notes is true when the team's notes were sent with the schema.
	Notes    bool   `json:"notes"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Local    bool   `json:"local"`
}

const (
	// inlineSteps is how many calls the model gets to read the schema and
	// answer.
	inlineSteps = 8
	// inlineTimeout bounds one question.
	inlineTimeout = 2 * time.Minute
	// maxInlineSQL is the most of the editor's text sent.
	maxInlineSQL = 20_000
)

// ErrNoSuggestion is returned when the model answered without a statement.
var ErrNoSuggestion = errors.New("Ask Rida did not suggest a statement")

// Inline asks Ask Rida to write, fix or explain one statement in the query
// editor. It shares the schema, and the team's notes, but never rows: the
// model reads tables' columns, not their values. Nothing runs.
func (s *AskService) Inline(ctx context.Context, sessionID string, req InlineRequest) (InlineAnswer, error) {
	req.Prompt, req.SQL = strings.TrimSpace(req.Prompt), strings.TrimSpace(req.SQL)
	switch req.Mode {
	case InlineWrite:
		if req.Prompt == "" {
			return InlineAnswer{}, errors.New("describe the query you want")
		}
	case InlineFix, InlineExplain:
		if req.SQL == "" {
			return InlineAnswer{}, errors.New("there is no statement in the editor")
		}
	default:
		return InlineAnswer{}, fmt.Errorf("no such request: %q", req.Mode)
	}
	if len(req.SQL) > maxInlineSQL {
		return InlineAnswer{}, fmt.Errorf("the editor holds more than %d characters; ask about one statement", maxInlineSQL)
	}
	c, err := s.newChat(sessionID)
	if err != nil {
		return InlineAnswer{}, err
	}
	// The editor's helper reads the schema only.
	c.rows, c.recent = false, nil
	c.system = inlineSystem(c.env, c.engine, req.Mode) + c.note
	if c.notesText != "" {
		c.system += "\n\nThe team's semantic notes on this database:\n\n" + c.notesText
	}
	c.history = []ai.Message{{Role: ai.RoleUser, Text: inlinePrompt(req)}}
	ctx, cancel := context.WithTimeout(ctx, inlineTimeout)
	defer cancel()

	tools := inlineTools(req.Mode)
	for step := 0; step < inlineSteps; step++ {
		r := ai.Request{System: c.system, Messages: c.history, Tools: tools, MaxTokens: 4096}
		s.recordSent(c, r)
		resp, err := c.client.Chat(ctx, r)
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return InlineAnswer{}, errors.New("Ask Rida took too long and stopped")
			}
			return InlineAnswer{}, err
		}
		c.history = append(c.history, resp.Message)
		switch resp.Stop {
		case ai.StopRefusal:
			return InlineAnswer{}, errors.New("the model declined to answer this")
		case ai.StopMaxTokens:
			return InlineAnswer{}, errors.New("the answer was cut off at the model's length limit")
		}
		var results []ai.ToolResult
		for _, call := range resp.Message.ToolCalls {
			if call.Name == "suggest_sql" {
				var in struct {
					SQL  string `json:"sql"`
					Note string `json:"note"`
				}
				if err := json.Unmarshal(call.Input, &in); err != nil || strings.TrimSpace(in.SQL) == "" {
					results = append(results, ai.ToolResult{CallID: call.ID, Content: `suggest_sql needs {"sql": "...", "note": "..."}`, IsError: true})
					continue
				}
				return s.inlineAnswer(c, in.SQL, in.Note), nil
			}
			results = append(results, s.inlineTool(ctx, c, call))
		}
		if len(resp.Message.ToolCalls) == 0 {
			text := strings.TrimSpace(resp.Message.Text)
			if req.Mode == InlineExplain {
				if text == "" {
					return InlineAnswer{}, errors.New("Ask Rida did not explain it")
				}
				a := s.inlineAnswer(c, "", text)
				return a, nil
			}
			// A model that wrote the statement in its text, not the tool.
			if sql := fencedSQL(text); sql != "" {
				return s.inlineAnswer(c, sql, ""), nil
			}
			if text != "" {
				return InlineAnswer{}, fmt.Errorf("%w: %s", ErrNoSuggestion, oneLine(text))
			}
			return InlineAnswer{}, ErrNoSuggestion
		}
		c.history = append(c.history, ai.Message{Role: ai.RoleUser, ToolResults: results})
	}
	return InlineAnswer{}, fmt.Errorf("Ask Rida stopped after %d steps without an answer", inlineSteps)
}

// inlineTool runs a schema tool for the editor's helper.
func (s *AskService) inlineTool(ctx context.Context, c *chat, call ai.ToolCall) ai.ToolResult {
	fail := func(msg string) ai.ToolResult { return ai.ToolResult{CallID: call.ID, Content: msg, IsError: true} }
	switch call.Name {
	case "list_tables":
		text, _, err := s.listTables(ctx, c.state.SessionID)
		if err != nil {
			return fail(err.Error())
		}
		return ai.ToolResult{CallID: call.ID, Content: text}
	case "describe":
		var in struct {
			Tables []string `json:"tables"`
		}
		if err := json.Unmarshal(call.Input, &in); err != nil || len(in.Tables) == 0 {
			return fail(`describe needs {"tables": ["name", ...]}`)
		}
		if len(in.Tables) > 20 {
			in.Tables = in.Tables[:20]
		}
		text, found, err := s.describe(ctx, c, in.Tables)
		if err != nil {
			return fail(err.Error())
		}
		for _, t := range found {
			if !slices.Contains(c.tables, t) {
				c.tables = append(c.tables, t)
			}
		}
		return ai.ToolResult{CallID: call.ID, Content: text}
	}
	return fail("no such tool: " + call.Name)
}

// inlineAnswer is a suggestion, with what it uses and what was shared.
func (s *AskService) inlineAnswer(c *chat, sql, note string) InlineAnswer {
	sql = strings.TrimSpace(sql)
	a := InlineAnswer{
		SQL: sql, Note: strings.TrimSpace(note), Tables: []string{}, ReadOnly: true,
		Provider: c.provider.Name, Model: c.provider.Model, Local: c.state.Local,
		Notes: c.notesText != "",
	}
	if sql == "" {
		return a
	}
	for _, st := range s.mgr.Classify(c.state.SessionID, sql) {
		if st.Kind != policy.KindRead {
			a.ReadOnly = false
		}
	}
	lower := strings.ToLower(sql)
	for _, t := range c.tables {
		if regexp.MustCompile(`\b` + regexp.QuoteMeta(strings.ToLower(t)) + `\b`).MatchString(lower) {
			a.Tables = append(a.Tables, t)
		}
	}
	return a
}

var fence = regexp.MustCompile("(?s)```(?:sql|SQL|postgresql)?\\s*\\n(.*?)```")

// fencedSQL is the first ```sql block in text, or "".
func fencedSQL(text string) string {
	m := fence.FindStringSubmatch(text)
	if m == nil {
		return ""
	}
	return strings.TrimSpace(m[1])
}

func inlinePrompt(req InlineRequest) string {
	var b strings.Builder
	switch req.Mode {
	case InlineWrite:
		b.WriteString("Write a statement for: " + req.Prompt + "\n")
		if req.SQL != "" {
			b.WriteString("\nThe editor holds this now; change it if the request is about it, otherwise write a new statement:\n" + req.SQL + "\n")
		}
	case InlineFix:
		b.WriteString("This statement failed. Fix it.\n\n" + req.SQL + "\n")
		if req.Error != "" {
			b.WriteString("\nThe database said: " + req.Error + "\n")
		}
		if req.Prompt != "" {
			b.WriteString("\nThe user adds: " + req.Prompt + "\n")
		}
	case InlineExplain:
		b.WriteString("Explain what this statement does:\n\n" + req.SQL + "\n")
		if req.Prompt != "" {
			b.WriteString("\nThe user asks: " + req.Prompt + "\n")
		}
	}
	return b.String()
}

func inlineSystem(environment, engine, mode string) string {
	head := `You help write SQL in the query editor of Rida, a desktop database client. The connection is to ` + engine + `, in ` + environment + `; write SQL as ` + engine + ` reads it. Use list_tables and describe to read the schema; you see tables' columns, never their rows. Use only tables and columns that describe showed you.`
	switch mode {
	case InlineExplain:
		return head + `

Explain the statement the user gives in plain words for someone who knows SQL: what it returns or changes, which tables it reads and how they are joined and filtered, and anything surprising, such as a filter that drops NULLs or a join that repeats rows. Four sentences at most, no headings, no SQL.`
	case InlineFix:
		return head + `

The user's statement failed. Find the cause from the error and the schema, then call suggest_sql once with the corrected statement, changing as little as you can, and a note of one short sentence saying what you changed. Keep the user's formatting.`
	}
	return head + `

Write one statement for what the user asks and call suggest_sql once with it and a note of one short sentence saying what it returns. Prefer statements that only read; write an INSERT, UPDATE, DELETE or schema change only when the user asks for one, and then always with a WHERE clause for UPDATE and DELETE. Rida checks every statement against the connection's policy before it runs. Format it on several lines, keywords in capitals, and add LIMIT to a query that may return many rows unless the user asks for all of them.`
}

func inlineTools(mode string) []ai.Tool {
	tools := slices.DeleteFunc(askTools(), func(t ai.Tool) bool { return t.Name != "list_tables" && t.Name != "describe" })
	if mode == InlineExplain {
		return tools
	}
	return append(tools, ai.Tool{
		Name:        "suggest_sql",
		Description: "Put a statement in the editor for the user to accept or reject. Nothing runs until they run it.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"sql":  map[string]any{"type": "string", "description": "One SQL statement"},
				"note": map[string]any{"type": "string", "description": "One short sentence: what it returns, or what you changed"},
			},
			"required": []string{"sql", "note"},
		},
	})
}
