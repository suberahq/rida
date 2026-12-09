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

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/mcp"
	"github.com/suberahq/rida/internal/policy"
	"github.com/suberahq/rida/internal/store"
)

// agentInstructions tell an agent how to use Rida's tools.
const agentInstructions = `Rida is the user's database client. Through it you may use the saved database connections the user gave you, under their policies.

Call list_connections first, then name a connection in every call. Read the schema with list_tables and describe before writing SQL. run_readonly runs one statement that only reads, in a read-only transaction with a 10 second limit, and returns at most 200 rows. Columns that look personal or secret (emails, phones, names, tokens) and those the user masks come back masked.

You cannot change data or schema yourself. propose_write dry-runs one INSERT, UPDATE or DELETE in a transaction that is rolled back and asks the user to approve it in Rida; propose_schema_change asks them to review a schema change. Both return a request ID: call request_status with it to learn whether it ran, and if it says the user asked a question, answer with reply_to_user. Never say a change was made until request_status says it was approved. Row values of a dry run stay in Rida and are not sent to you.

To keep a query for the user, save_query saves one that only reads under the connection's saved queries; create_board and add_to_board show saved queries as numbers, charts, lists and tables on a board. Check list_saved_queries first, so you reuse what is there. These save files only; they run nothing.`

// maxSampleRows is the most rows sample returns.
const maxSampleRows = 20

// savedToolTag marks a saved query an agent may run as a tool.
const savedToolTag = "agent"

// agentTools are the tools one agent may call.
type agentTools struct {
	svc   *AgentService
	agent string
}

func obj(props map[string]any, required ...string) map[string]any {
	if required == nil {
		required = []string{}
	}
	return map[string]any{"type": "object", "properties": props, "required": required}
}

func textArg(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

var connArg = textArg("The connection's name, from list_connections")

// savedTool is a saved query served as a tool.
type savedTool struct {
	tool   mcp.Tool
	connID string
	query  store.SavedQuery
}

var toolNameChars = regexp.MustCompile(`[^a-z0-9]+`)

func toolSlug(s string) string {
	return strings.Trim(toolNameChars.ReplaceAllString(strings.ToLower(s), "_"), "_")
}

// savedTools are the saved queries tagged "agent" on the agent's
// connections that only read.
func (t *agentTools) savedTools(a store.Agent, conns []store.Connection) []savedTool {
	if !a.Tools.Saved || t.svc.saved == nil {
		return nil
	}
	var out []savedTool
	names := map[string]bool{}
	for _, c := range conns {
		list, err := t.svc.saved.For(c.Name).List()
		if err != nil {
			continue
		}
		for _, q := range list.Queries {
			if !slices.Contains(q.Tags, savedToolTag) {
				continue
			}
			reads := true
			for _, st := range core.ClassifyFor(c.Driver, q.SQL) {
				reads = reads && st.Kind == policy.KindRead
			}
			if !reads {
				continue
			}
			name := "saved_" + toolSlug(q.Name)
			if names[name] {
				name += "_" + toolSlug(c.Name)
			}
			if len(name) > 64 {
				name = name[:64]
			}
			names[name] = true
			props := map[string]any{}
			for _, p := range withParams(q) {
				d := map[string]any{"type": "string"}
				var desc []string
				if p.Type != "" {
					desc = append(desc, "a "+p.Type)
				}
				if p.Default != "" {
					desc = append(desc, "default "+p.Default)
				}
				if len(p.Choices) > 0 {
					d["enum"] = p.Choices
				}
				if len(desc) > 0 {
					d["description"] = strings.Join(desc, ", ")
				}
				props[p.Name] = d
			}
			desc := q.Name
			if q.Description != "" {
				desc += ": " + q.Description
			}
			desc += fmt.Sprintf(" A saved query on %s; it only reads.", c.Name)
			out = append(out, savedTool{
				tool:   mcp.Tool{Name: name, Title: q.Name, Description: desc, InputSchema: obj(props), Annotations: &mcp.Annotations{ReadOnlyHint: true}},
				connID: c.ID, query: q,
			})
		}
	}
	return out
}

// Tools lists what the agent may call now.
func (t *agentTools) Tools() []mcp.Tool {
	a, err := t.svc.agents.Get(t.agent)
	if err != nil || t.svc.refusal(a) != "" {
		return []mcp.Tool{}
	}
	read := &mcp.Annotations{ReadOnlyHint: true}
	tools := []mcp.Tool{{
		Name: "list_connections", Title: "List connections",
		Description: "List the database connections you may use, with each one's environment and policy.",
		InputSchema: obj(map[string]any{}), Annotations: read,
	}}
	if a.Tools.Schema {
		tools = append(tools,
			mcp.Tool{Name: "list_tables", Title: "List tables", Description: "List a connection's tables and views, with each table's estimated row count.",
				InputSchema: obj(map[string]any{"connection": connArg}, "connection"), Annotations: read},
			mcp.Tool{Name: "describe", Title: "Describe tables", Description: "Read tables' columns, types, keys, indexes, constraints and the team's notes. Name tables as table or schema.table.",
				InputSchema: obj(map[string]any{"connection": connArg, "tables": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}, "connection", "tables"), Annotations: read},
		)
	}
	if a.Tools.Sample {
		tools = append(tools, mcp.Tool{Name: "sample", Title: "Sample rows",
			Description: fmt.Sprintf("Read up to %d rows of a table. Columns that look personal or secret, and those the user masks, come back masked.", maxSampleRows),
			InputSchema: obj(map[string]any{"connection": connArg, "table": textArg("table or schema.table"), "limit": map[string]any{"type": "integer", "minimum": 1, "maximum": maxSampleRows}}, "connection", "table"),
			Annotations: read})
	}
	if a.Tools.Read {
		tools = append(tools,
			mcp.Tool{Name: "run_readonly", Title: "Run a read-only query",
				Description: "Run one statement that only reads (SELECT, WITH, VALUES, TABLE, SHOW, EXPLAIN) and get at most 200 rows. Aggregate or add LIMIT.",
				InputSchema: obj(map[string]any{"connection": connArg, "sql": textArg("One statement that only reads")}, "connection", "sql"), Annotations: read},
			mcp.Tool{Name: "explain", Title: "Explain a query",
				Description: "Show how the database would run a statement, with the planner's costs and row estimates. It does not run it.",
				InputSchema: obj(map[string]any{"connection": connArg, "sql": textArg("One SELECT, INSERT, UPDATE, DELETE or MERGE")}, "connection", "sql"), Annotations: read},
		)
	}
	if a.Tools.Write {
		tools = append(tools, mcp.Tool{Name: "propose_write", Title: "Propose a write",
			Description: "Propose one INSERT, UPDATE or DELETE. Rida checks it against the connection's policy, dry-runs it in a transaction that is rolled back, and asks the user to approve it. It never runs without approval. Returns a request ID for request_status.",
			InputSchema: obj(map[string]any{"connection": connArg, "sql": textArg("One INSERT, UPDATE or DELETE"), "reason": textArg("Why, in one sentence; the user reads it")}, "connection", "sql", "reason"),
			Annotations: &mcp.Annotations{DestructiveHint: true}})
	}
	if a.Tools.SchemaChange {
		tools = append(tools, mcp.Tool{Name: "propose_schema_change", Title: "Propose a schema change",
			Description: "Propose one CREATE, ALTER, DROP or REINDEX for the user to review in Rida, which shows its locks, time and effect. It never runs without the user. Returns a request ID for request_status.",
			InputSchema: obj(map[string]any{"connection": connArg, "sql": textArg("One schema change"), "reason": textArg("Why, in one sentence; the user reads it")}, "connection", "sql", "reason"),
			Annotations: &mcp.Annotations{DestructiveHint: true}})
	}
	if a.Tools.Write || a.Tools.SchemaChange {
		tools = append(tools, mcp.Tool{Name: "request_status", Title: "Check a request",
			Description: "Say whether a proposed write or schema change is waiting, approved and run, rejected or expired. wait_seconds waits up to 60 seconds for the user to decide.",
			InputSchema: obj(map[string]any{"request_id": textArg("The ID propose_write or propose_schema_change returned"), "wait_seconds": map[string]any{"type": "integer", "minimum": 0, "maximum": 60}}, "request_id"),
			Annotations: read},
			mcp.Tool{Name: "reply_to_user", Title: "Answer the user",
				Description: "Answer a question the user asked about a request that is waiting, which request_status shows. The user reads the answer beside the request in Rida.",
				InputSchema: obj(map[string]any{"request_id": textArg("The request the question is about"), "answer": textArg("Your answer, in a few sentences")}, "request_id", "answer"),
				Annotations: read})
	}
	if a.Tools.Organize {
		tools = append(tools, organizeTools()...)
	}
	conns, _ := t.connections(a)
	for _, st := range t.savedTools(a, conns) {
		tools = append(tools, st.tool)
	}
	return tools
}

// connections are the saved connections the agent may use.
func (t *agentTools) connections(a store.Agent) ([]store.Connection, error) {
	all, err := t.svc.conns.List()
	if err != nil {
		return nil, err
	}
	var out []store.Connection
	for _, c := range all {
		if slices.Contains(a.Connections, c.ID) {
			out = append(out, c)
		}
	}
	return out, nil
}

type toolError string

func (e toolError) Error() string { return string(e) }

// Call runs a tool for the agent.
func (t *agentTools) Call(ctx context.Context, name string, args json.RawMessage) mcp.Result {
	text, err := t.call(ctx, name, args)
	if err != nil {
		return mcp.Result{Text: err.Error(), IsError: true}
	}
	return mcp.Result{Text: text}
}

func (t *agentTools) call(ctx context.Context, name string, raw json.RawMessage) (string, error) {
	a, err := t.svc.agents.Get(t.agent)
	if err != nil {
		return "", toolError("This agent was removed from Rida.")
	}
	if why := t.svc.refusal(a); why != "" {
		return "", toolError(why)
	}
	var in struct {
		Connection string   `json:"connection"`
		Tables     []string `json:"tables"`
		Table      string   `json:"table"`
		Limit      int      `json:"limit"`
		SQL        string   `json:"sql"`
		Reason     string   `json:"reason"`
		RequestID  string   `json:"request_id"`
		Wait       int      `json:"wait_seconds"`
		Answer     string   `json:"answer"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", toolError("The arguments are not what " + name + " takes: " + err.Error())
	}
	conns, err := t.connections(a)
	if err != nil {
		return "", err
	}
	allowed := func(on bool) error {
		if !on {
			return toolError(fmt.Sprintf("%s may not call %s; the user can allow it on Rida's Agents page.", a.Name, name))
		}
		return nil
	}
	// open is the agent's session on the named connection.
	open := func() (string, store.Connection, error) {
		want := strings.TrimSpace(in.Connection)
		for _, c := range conns {
			if strings.EqualFold(c.Name, want) {
				sid, err := t.svc.session(ctx, a, c)
				return sid, c, err
			}
		}
		if want == "" {
			return "", store.Connection{}, toolError("Name a connection; list_connections lists them.")
		}
		return "", store.Connection{}, toolError(fmt.Sprintf("%s may not use a connection called %q; list_connections lists those it may.", a.Name, want))
	}
	runBy := a.Name + " (agent)"

	if isOrganizeTool(name) {
		if err := allowed(a.Tools.Organize); err != nil {
			return "", err
		}
		c, err := agentConnection(conns, in.Connection, a)
		if err != nil {
			return "", err
		}
		return t.organize(a, name, c, raw)
	}

	switch name {
	case "list_connections":
		if len(conns) == 0 {
			return "The user has given you no connections yet; they choose them on Rida's Agents page.", nil
		}
		var b strings.Builder
		for _, c := range conns {
			env := string(c.Environment)
			if env == "" {
				env = "no environment"
			}
			fmt.Fprintf(&b, "%s (%s, %s)", c.Name, env, c.Driver)
			if p, ok := t.agentPolicy(a, c); ok {
				rule := "writes are dry-run, then wait for the user's approval"
				if p.AI == policy.ReadOnly {
					rule = "read-only for agents"
				}
				fmt.Fprintf(&b, ": policy %s, %s", p.Name, rule)
				if p.MaxRows > 0 {
					fmt.Fprintf(&b, ", at most %s rows per write", policy.Count(p.MaxRows))
				}
			}
			b.WriteString("\n")
			if note := engineNote(c.Driver); note != "" {
				b.WriteString("  " + strings.TrimSpace(note) + "\n")
			}
		}
		return b.String(), nil

	case "list_tables":
		if err := allowed(a.Tools.Schema); err != nil {
			return "", err
		}
		sid, _, err := open()
		if err != nil {
			return "", err
		}
		text, _, err := t.listTables(ctx, sid)
		t.svc.count(a.ID, func(c *store.AgentCounts) { c.Reads++ })
		return text, err

	case "describe":
		if err := allowed(a.Tools.Schema); err != nil {
			return "", err
		}
		if len(in.Tables) == 0 {
			return "", toolError(`describe needs "tables"`)
		}
		sid, c, err := open()
		if err != nil {
			return "", err
		}
		t.svc.count(a.ID, func(c *store.AgentCounts) { c.Reads++ })
		return t.describe(ctx, sid, c, in.Tables[:min(len(in.Tables), 20)])

	case "sample":
		if err := allowed(a.Tools.Sample); err != nil {
			return "", err
		}
		sid, _, err := open()
		if err != nil {
			return "", err
		}
		objs, err := t.svc.mgr.Objects(ctx, sid)
		if err != nil {
			return "", err
		}
		o, ok := findObject(objs, in.Table)
		if !ok {
			return "", toolError(fmt.Sprintf("There is no table or view called %q.", in.Table))
		}
		n := in.Limit
		if n <= 0 || n > maxSampleRows {
			n = maxSampleRows
		}
		started := time.Now()
		cols, rows, err := t.svc.mgr.Lookup(ctx, sid, driver.Select{Schema: o.Schema, Name: o.Name, Limit: n})
		t.svc.count(a.ID, func(c *store.AgentCounts) { c.Reads++ })
		if err != nil {
			return "", err
		}
		_ = started
		return t.result(cols, rows, false, o.Name), nil

	case "run_readonly":
		if err := allowed(a.Tools.Read); err != nil {
			return "", err
		}
		if err := readOnlyPolicy(in.SQL); err != nil {
			return "", toolError(strings.Replace(err.Error(), "Ask Rida runs", "run_readonly runs", 1) + "; use propose_write for a change.")
		}
		sid, _, err := open()
		if err != nil {
			return "", err
		}
		started := time.Now()
		cols, rows, truncated, err := t.svc.mgr.QueryReadOnly(ctx, sid, in.SQL, nil, maxReadRows, readTimeout)
		t.svc.history.recordRun(sid, runBy, in.SQL, started, int64(len(rows)), err)
		t.svc.count(a.ID, func(c *store.AgentCounts) { c.Reads++ })
		if err != nil {
			if errors.Is(err, core.ErrBusy) {
				return "", toolError("The connection is busy with another of your queries; try again when it ends.")
			}
			return "", err
		}
		return t.result(cols, rows, truncated, ""), nil

	case "explain":
		if err := allowed(a.Tools.Read); err != nil {
			return "", err
		}
		if err := plannable(in.SQL); err != nil {
			return "", toolError("explain plans " + err.Error())
		}
		sid, _, err := open()
		if err != nil {
			return "", err
		}
		p, err := t.svc.mgr.Explain(ctx, sid, in.SQL, nil, nil, false, readTimeout)
		t.svc.count(a.ID, func(c *store.AgentCounts) { c.Reads++ })
		if err != nil {
			return "", err
		}
		var b strings.Builder
		if p.NoShares {
			// The engine neither costs nor counts its steps: its own plan says more.
			b.WriteString(p.Raw + "\n")
		} else {
			planText(&b, p.Root, 0)
		}
		for _, f := range p.Findings {
			fmt.Fprintf(&b, "%s: %s %s\n", f.Severity, f.Title, f.Detail)
		}
		return b.String(), nil

	case "propose_write":
		if err := allowed(a.Tools.Write); err != nil {
			return "", err
		}
		return t.proposeWrite(ctx, a, in.SQL, in.Reason, open)

	case "propose_schema_change":
		if err := allowed(a.Tools.SchemaChange); err != nil {
			return "", err
		}
		return t.proposeSchema(ctx, a, in.SQL, in.Reason, open)

	case "request_status":
		if err := allowed(a.Tools.Write || a.Tools.SchemaChange); err != nil {
			return "", err
		}
		return t.status(ctx, a, in.RequestID, in.Wait)

	case "reply_to_user":
		if err := allowed(a.Tools.Write || a.Tools.SchemaChange); err != nil {
			return "", err
		}
		if err := t.svc.reply(a.ID, strings.TrimSpace(in.RequestID), in.Answer); err != nil {
			return "", toolError(err.Error() + ".")
		}
		return "The user can read your answer in Rida. Call request_status to learn whether they approve.", nil
	}

	for _, st := range t.savedTools(a, conns) {
		if st.tool.Name != name {
			continue
		}
		var c store.Connection
		for _, x := range conns {
			if x.ID == st.connID {
				c = x
			}
		}
		sid, err := t.svc.session(ctx, a, c)
		if err != nil {
			return "", err
		}
		var given map[string]any
		_ = json.Unmarshal(raw, &given)
		values, types := map[string]*string{}, map[string]string{}
		for _, p := range withParams(st.query) {
			v := p.Default
			if g, ok := given[p.Name]; ok && g != nil {
				v = fmt.Sprint(g)
			}
			values[p.Name] = &v
			if p.Type != "" {
				types[p.Name] = p.Type
			}
		}
		started := time.Now()
		cols, rows, truncated, err := t.svc.mgr.QueryReadOnlyParams(ctx, sid, st.query.SQL, values, types, maxReadRows, readTimeout)
		t.svc.history.recordRun(sid, runBy, st.query.SQL, started, int64(len(rows)), err)
		t.svc.count(a.ID, func(c *store.AgentCounts) { c.Reads++ })
		if err != nil {
			return "", err
		}
		return t.result(cols, rows, truncated, ""), nil
	}
	return "", toolError("Rida has no tool called " + name + " for this agent.")
}

// agentConnection is the connection named want among conns, which the agent may use.
func agentConnection(conns []store.Connection, want string, a store.Agent) (store.Connection, error) {
	want = strings.TrimSpace(want)
	for _, c := range conns {
		if strings.EqualFold(c.Name, want) {
			return c, nil
		}
	}
	if want == "" {
		return store.Connection{}, toolError("Name a connection; list_connections lists them.")
	}
	return store.Connection{}, toolError(fmt.Sprintf("%s may not use a connection called %q; list_connections lists those it may.", a.Name, want))
}

// agentPolicy is the policy an agent's session on c follows.
func (t *agentTools) agentPolicy(a store.Agent, c store.Connection) (policy.Policy, bool) {
	if a.Policy != "" {
		if p, ok := t.svc.policies.named(a.Policy); ok {
			return p, true
		}
	}
	if p, ok := t.svc.policies.forConnection(c); ok {
		return p, true
	}
	return agentFallback, true
}

// result is rows as the agent sees them: columns masked under Settings ›
// AI, and columns that look personal or secret, are masked; table names
// the table read, when known, so a person's "name" is seen as one.
func (t *agentTools) result(cols []driver.Column, rows [][]*string, truncated bool, table string) string {
	var masks []maskRule
	if t.svc.ai != nil {
		if settings, err := t.svc.ai.file.Load(); err == nil {
			masks = maskRules(settings)
		}
	}
	return resultForModel(cols, rows, truncated, true, agentMasks(cols, masks, table), t.svc.masker)
}

// agentMasks adds a rule for each column that looks personal or secret
// and no rule masks yet.
func agentMasks(cols []driver.Column, masks []maskRule, table string) []maskRule {
	out := slices.Clone(masks)
	for _, c := range cols {
		if _, ok := ruleFor(c.Name, out); ok {
			continue
		}
		if sensitive(table, c.Name) != "" {
			out = append(out, maskRule{column: c.Name, mode: store.MaskFake})
		}
	}
	return out
}

func (t *agentTools) listTables(ctx context.Context, sid string) (string, int, error) {
	a := &AskService{mgr: t.svc.mgr}
	return a.listTables(ctx, sid)
}

// describe writes tables' columns, keys, indexes and constraints, with
// the team's reviewed notes.
func (t *agentTools) describe(ctx context.Context, sid string, c store.Connection, names []string) (string, error) {
	ch := &chat{keys: true}
	if t.svc.notes != nil {
		if n, err := t.svc.notes.Load(c.Name); err == nil {
			ch.notes = n.Reviewed()
		}
	}
	ch.state.SessionID = sid
	a := &AskService{mgr: t.svc.mgr}
	text, _, err := a.describe(ctx, ch, names)
	return text, err
}

// planText writes a plan as an indented tree.
func planText(b *strings.Builder, n driver.PlanNode, depth int) {
	label := n.Label
	if label == "" {
		label = n.Op
	}
	fmt.Fprintf(b, "%s%s (cost %.0f, about %.0f rows)", strings.Repeat("  ", depth), label, n.TotalCost, n.EstRows)
	if n.Cond != "" {
		b.WriteString(" " + n.Cond)
	}
	b.WriteString("\n")
	for _, c := range n.Children {
		planText(b, c, depth+1)
	}
}

var triggerWhen = regexp.MustCompile(`(?i)\b(BEFORE|AFTER|INSTEAD OF)\s+(.+?)\s+ON\s.*?\bFOR EACH (ROW|STATEMENT).*?EXECUTE (?:FUNCTION|PROCEDURE)\s+(.+)$`)

// firingTriggers are the enabled triggers on a table that a verb sets off,
// in words.
func firingTriggers(st driver.TableStructure, verb string) []string {
	out := []string{}
	for _, tr := range st.Triggers {
		if !tr.Enabled {
			continue
		}
		m := triggerWhen.FindStringSubmatch(tr.Definition)
		if m == nil {
			if strings.Contains(strings.ToUpper(tr.Definition), verb) {
				out = append(out, tr.Name)
			}
			continue
		}
		events := strings.ToUpper(m[2])
		if !strings.Contains(events, verb) {
			continue
		}
		out = append(out, fmt.Sprintf("%s · %s %s, for each %s · %s", tr.Name, strings.ToLower(m[1]), strings.ToLower(events), strings.ToLower(m[3]), m[4]))
	}
	return out
}

// proposeWrite dry-runs a write and keeps it for the user's approval.
func (t *agentTools) proposeWrite(ctx context.Context, a store.Agent, sql, reason string, open func() (string, store.Connection, error)) (string, error) {
	text, _, err := t.proposeWriteID(ctx, a, sql, reason, open)
	return text, err
}

// proposeWriteID is proposeWrite, with the ID of the request it made.
func (t *agentTools) proposeWriteID(ctx context.Context, a store.Agent, sql, reason string, open func() (string, store.Connection, error)) (string, string, error) {
	sql = strings.TrimSpace(sql)
	sid, c, err := open()
	if err != nil {
		return "", "", err
	}
	stmts := t.svc.mgr.Classify(sid, sql)
	switch {
	case len(stmts) != 1:
		return "", "", toolError("Propose one statement at a time.")
	case stmts[0].Kind == policy.KindRead:
		return "", "", toolError("This statement only reads; use run_readonly.")
	case stmts[0].Kind == policy.KindSchema:
		return "", "", toolError("This is a schema change; use propose_schema_change.")
	}
	runBy := a.Name + " (agent)"
	g, diff, noDiff, err := t.svc.mgr.GateDiff(ctx, sid, sql)
	if err != nil {
		return "", "", err
	}
	if g.Blocked != "" {
		t.svc.count(a.ID, func(c *store.AgentCounts) { c.Blocked++ })
		t.svc.history.recordBlocked(sid, runBy, sql, g.Policy, g.Blocked)
		where := "It never reached the database."
		if g.DryRun {
			where = "Its dry run was rolled back; nothing changed."
		}
		return "", "", toolError(fmt.Sprintf("Blocked by the policy %s: %s %s", g.Policy, g.Blocked, where))
	}
	if g.Approval == "" {
		return "", "", toolError("Rida could not dry-run this write, so it cannot ask for approval.")
	}
	r := &agentRequest{diff: diff, view: WriteRequest{
		Kind: RequestWrite, Agent: a.ID, AgentName: a.Name, Connection: c.Name, ConnID: c.ID, Environment: c.Environment,
		SQL: sql, Reason: strings.TrimSpace(reason), Gate: g, Diff: shownDiff(diff), NoDiff: noDiff, Where: stmts[0].Where,
		Triggers: []string{},
	}}
	r.view.Gate.Approval = "" // the approval runs on a session of its own
	if diff != nil {
		r.view.DiffRows = len(diff.Changes)
		if st, err := t.svc.mgr.Structure(ctx, sid, diff.Table); err == nil {
			r.view.Triggers = firingTriggers(st, diff.Verb)
		}
	}
	t.svc.addRequest(r)
	t.svc.count(a.ID, func(c *store.AgentCounts) { c.Proposed++ })
	return fmt.Sprintf("Request %s is waiting for the user's approval in Rida. The dry run (%s, %s rows) was rolled back; nothing has changed. Requests expire after 30 minutes. Call request_status with request_id %q to learn the outcome.",
		r.view.ID, g.Tag, policy.Count(g.Rows), r.view.ID), r.view.ID, nil
}

// proposeSchema keeps a schema change for the user to review.
func (t *agentTools) proposeSchema(ctx context.Context, a store.Agent, sql, reason string, open func() (string, store.Connection, error)) (string, error) {
	text, _, err := t.proposeSchemaID(ctx, a, sql, reason, open)
	return text, err
}

// proposeSchemaID is proposeSchema, with the ID of the request it made.
func (t *agentTools) proposeSchemaID(ctx context.Context, a store.Agent, sql, reason string, open func() (string, store.Connection, error)) (string, string, error) {
	sql = strings.TrimSpace(sql)
	sid, c, err := open()
	if err != nil {
		return "", "", err
	}
	stmts := t.svc.mgr.Classify(sid, sql)
	if len(stmts) != 1 {
		return "", "", toolError("Propose one statement at a time.")
	}
	if k := stmts[0].Kind; k != policy.KindSchema && k != policy.KindMaintenance {
		return "", "", toolError("This is not a schema change; use propose_write or run_readonly.")
	}
	g, err := t.svc.mgr.Gate(ctx, sid, sql, nil, nil)
	if err != nil {
		return "", "", err
	}
	if g.Blocked != "" && !g.Review {
		t.svc.count(a.ID, func(c *store.AgentCounts) { c.Blocked++ })
		t.svc.history.recordBlocked(sid, a.Name+" (agent)", sql, g.Policy, g.Blocked)
		return "", "", toolError(fmt.Sprintf("Blocked by the policy %s: %s It never reached the database.", g.Policy, g.Blocked))
	}
	r := &agentRequest{view: WriteRequest{
		Kind: RequestSchema, Agent: a.ID, AgentName: a.Name, Connection: c.Name, ConnID: c.ID, Environment: c.Environment,
		SQL: sql, Reason: strings.TrimSpace(reason), Gate: g, Triggers: []string{},
	}}
	t.svc.addRequest(r)
	t.svc.count(a.ID, func(c *store.AgentCounts) { c.Proposed++ })
	return fmt.Sprintf("Request %s is waiting for the user to review it in Rida; nothing has changed. Requests expire after 30 minutes. Call request_status with request_id %q to learn the outcome.", r.view.ID, r.view.ID), r.view.ID, nil
}

// status says how a request stands, waiting up to wait seconds for the
// user to decide.
func (t *agentTools) status(ctx context.Context, a store.Agent, id string, wait int) (string, error) {
	s := t.svc
	s.mu.Lock()
	s.expireLocked()
	r := s.find(strings.TrimSpace(id))
	if r == nil || r.view.Agent != a.ID {
		s.mu.Unlock()
		return "", toolError(fmt.Sprintf("There is no request %q from %s.", id, a.Name))
	}
	done, asked := r.done, r.asked
	// A question asked already is answered before waiting.
	if r.view.Question != "" && r.view.Answer == "" {
		wait = 0
	}
	s.mu.Unlock()
	if wait > 0 {
		wait = min(wait, 60)
		timer := time.NewTimer(time.Duration(wait) * time.Second)
		defer timer.Stop()
		select {
		case <-done:
		case <-asked:
		case <-timer.C:
		case <-ctx.Done():
		}
	}
	v, err := s.Request(id)
	if err != nil {
		return "", err
	}
	switch v.Status {
	case RequestWaiting:
		if v.Question != "" && v.Answer == "" {
			return fmt.Sprintf("Waiting for the user's approval; it expires at %s. The user asks: %q. Answer with reply_to_user, request_id %q, then call request_status again.", v.Expires.Local().Format("15:04"), v.Question, v.ID), nil
		}
		return fmt.Sprintf("Waiting for the user's approval; it expires at %s.", v.Expires.Local().Format("15:04")), nil
	case RequestApproved:
		return "Approved by the user and run. " + v.Outcome, nil
	case RequestRejected:
		return "The user did not approve it; nothing changed. " + v.Outcome, nil
	case RequestExpired:
		return "Expired: nobody approved it in time, so nothing ran.", nil
	}
	return v.Status + ": " + v.Outcome, nil
}
