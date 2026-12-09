// Package policy holds the rules a connection's statements must follow:
// who may write, how much one statement may change, and what never runs.
// Rida's core enforces them; models and agents cannot read or change them.
package policy

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Writes from you: how statements you run that change rows are let through.
const (
	// YouCommit runs them at once.
	YouCommit = "commit"
	// YouPreview runs them first in a transaction that is rolled back, and
	// commits only after you approve what that changed.
	YouPreview = "preview"
	// ReadOnly lets nothing change.
	ReadOnly = "read-only"
)

// Writes from AI and agents.
const (
	// AIApprove runs a proposed change first in a transaction that is
	// rolled back, and commits only after you approve.
	AIApprove = "approve"
)

// Schema changes.
const (
	// SchemaDirect runs them like any other statement.
	SchemaDirect = "direct"
	// SchemaApproval runs them after you approve a review.
	SchemaApproval = "approval"
	// SchemaStaging also needs the same statement to have run on a staging
	// connection first.
	SchemaStaging = "staging"
	// SchemaBlocked runs none.
	SchemaBlocked = "blocked"
)

// Actor is who a statement comes from.
type Actor string

const (
	ActorYou Actor = "you"
	// ActorAI is Ask Rida or an agent: a statement it proposed.
	ActorAI Actor = "ai"
)

// Policy is a set of rules for the connections that use it.
type Policy struct {
	Name string `json:"name" yaml:"name"`
	// For is the environment whose connections use this policy unless
	// another policy names them: production, staging or local.
	For string `json:"for" yaml:"for,omitempty"`
	// Connections are the saved connections, by name, that use it.
	Connections []string `json:"connections" yaml:"connections,omitempty"`
	You         string   `json:"you" yaml:"you"`
	AI          string   `json:"ai" yaml:"ai"`
	Schema      string   `json:"schema" yaml:"schema"`
	// MaxRows is how many rows one statement may change; 0 is no limit.
	// Larger changes are rolled back, not cut short.
	MaxRows      int64 `json:"maxRows" yaml:"max_rows,omitempty"`
	RequireWhere bool  `json:"requireWhere" yaml:"require_where,omitempty"`
	// Timeout, such as "30s", cancels a write on the server; "" is none.
	Timeout string `json:"timeout" yaml:"timeout,omitempty"`
	// MaxCost is the largest plan cost a write may have; 0 is no limit.
	MaxCost float64 `json:"maxCost" yaml:"max_cost,omitempty"`
	// Blocked are statements that never run, by their first words.
	Blocked  []string `json:"blocked" yaml:"blocked,omitempty"`
	SaveUndo bool     `json:"saveUndo" yaml:"save_undo,omitempty"`
}

// Defaults are the policies Rida starts with, one per environment, and
// one for connections that agents should only read.
func Defaults() []Policy {
	return []Policy{
		{
			Name: "production-default", For: "production",
			You: YouPreview, AI: AIApprove, Schema: SchemaApproval,
			MaxRows: 1000, RequireWhere: true, Timeout: "30s", MaxCost: 100000,
			Blocked: []string{"DROP DATABASE", "TRUNCATE", "DROP TABLE"}, SaveUndo: true,
		},
		{
			Name: "staging-default", For: "staging",
			You: YouCommit, AI: AIApprove, Schema: SchemaApproval,
			MaxRows: 100000, RequireWhere: true, Timeout: "5m",
			Blocked: []string{"DROP DATABASE"}, SaveUndo: true,
		},
		{
			Name: "local-default", For: "local",
			You: YouCommit, AI: AIApprove, Schema: SchemaDirect,
		},
		{
			Name: "agents-read-only",
			You:  YouCommit, AI: ReadOnly, Schema: SchemaApproval,
			RequireWhere: true, Timeout: "30s",
			Blocked: []string{"DROP DATABASE", "TRUNCATE", "DROP TABLE"},
		},
	}
}

// TimeoutDuration is Timeout read, or 0 when there is none.
func (p Policy) TimeoutDuration() time.Duration {
	d, _ := ParseTimeout(p.Timeout)
	return d
}

// ParseTimeout reads a timeout such as "30 s", "30s", "5m" or "30", in
// seconds when no unit is given. "" is no timeout.
func ParseTimeout(s string) (time.Duration, error) {
	s = strings.ReplaceAll(strings.TrimSpace(strings.ToLower(s)), " ", "")
	if s == "" || s == "0" || s == "none" {
		return 0, nil
	}
	if n, err := strconv.ParseFloat(s, 64); err == nil {
		s = strconv.FormatFloat(n, 'f', -1, 64) + "s"
	}
	for long, short := range map[string]string{"secs": "s", "sec": "s", "mins": "m", "min": "m", "hours": "h", "hour": "h"} {
		if strings.HasSuffix(s, long) {
			s = strings.TrimSuffix(s, long) + short
			break
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%q is not a timeout; write it like 30 s or 5 m", s)
	}
	if d > 24*time.Hour {
		return 0, errors.New("a timeout is at most 24 h")
	}
	return d, nil
}

// FormatTimeout writes d the way policies.yaml keeps it: "30s", "5m",
// "1h", or "" for none.
func FormatTimeout(d time.Duration) string {
	switch {
	case d <= 0:
		return ""
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d%time.Minute == 0:
		return fmt.Sprintf("%dm", d/time.Minute)
	case d%time.Second == 0:
		return fmt.Sprintf("%ds", d/time.Second)
	}
	return d.String()
}

// Limited says whether writes run inside a transaction that checks them:
// a row limit, a timeout or a cost budget.
func (p Policy) Limited() bool {
	return p.MaxRows > 0 || p.TimeoutDuration() > 0 || p.MaxCost > 0
}

// Validate checks a policy before it is saved.
func (p Policy) Validate() error {
	if strings.TrimSpace(p.Name) == "" {
		return errors.New("a policy needs a name")
	}
	if !slices.Contains([]string{YouCommit, YouPreview, ReadOnly}, p.You) {
		return fmt.Errorf("%s: writes from you must be commit, preview or read-only", p.Name)
	}
	if !slices.Contains([]string{AIApprove, ReadOnly}, p.AI) {
		return fmt.Errorf("%s: writes from AI and agents must be approve or read-only", p.Name)
	}
	if !slices.Contains([]string{SchemaDirect, SchemaApproval, SchemaStaging, SchemaBlocked}, p.Schema) {
		return fmt.Errorf("%s: schema changes must be direct, approval, staging or blocked", p.Name)
	}
	if p.For != "" && !slices.Contains([]string{"production", "staging", "local"}, p.For) {
		return fmt.Errorf("%s: %q is not an environment", p.Name, p.For)
	}
	if p.MaxRows < 0 || p.MaxCost < 0 {
		return fmt.Errorf("%s: limits cannot be negative", p.Name)
	}
	if _, err := ParseTimeout(p.Timeout); err != nil {
		return fmt.Errorf("%s: %w", p.Name, err)
	}
	return nil
}

// Tidy trims a policy's names and lists and writes its timeout one way.
func (p Policy) Tidy() Policy {
	p.Name = strings.TrimSpace(p.Name)
	var conns []string
	for _, c := range p.Connections {
		if c = strings.TrimSpace(c); c != "" && !slices.Contains(conns, c) {
			conns = append(conns, c)
		}
	}
	p.Connections = conns
	var blocked []string
	for _, b := range p.Blocked {
		b = strings.Join(strings.Fields(strings.ToUpper(b)), " ")
		if b != "" && !slices.Contains(blocked, b) {
			blocked = append(blocked, b)
		}
	}
	p.Blocked = blocked
	if d, err := ParseTimeout(p.Timeout); err == nil {
		p.Timeout = FormatTimeout(d)
	}
	return p
}

// Check names one of the checks, in the order they run.
type Check string

const (
	CheckType    Check = "Statement type"
	CheckBlocked Check = "Blocked list"
	CheckWhere   Check = "WHERE clause"
	CheckCost    Check = "Plan cost"
	CheckRows    Check = "Dry run and row count"
	CheckApprove Check = "Approval"
)

// Checks are all checks, in order.
var Checks = []Check{CheckType, CheckBlocked, CheckWhere, CheckCost, CheckRows, CheckApprove}

// Verdict is what the checks that need no database say about statements.
type Verdict struct {
	// Blocked says why they cannot run; empty when they can.
	Blocked string
	// Check is the check that blocked them.
	Check Check
	// Review is true for a schema change to run from a review instead.
	Review bool
	// Approval is true when a dry run and your approval come first.
	Approval bool
	// Guard is true for one write that runs inside a transaction that
	// checks its rows, time and cost.
	Guard bool
	// Writes is true when any statement may change something.
	Writes bool
}

// Check runs the checks that need no database on statements from actor:
// statement type, blocked list and WHERE clause.
func (p Policy) Check(stmts []Statement, actor Actor) Verdict {
	var v Verdict
	block := func(c Check, why string) Verdict {
		v.Blocked, v.Check, v.Approval, v.Guard = why, c, false, false
		return v
	}
	if len(stmts) == 0 {
		return v
	}
	writes, schema := 0, false
	for _, s := range stmts {
		if s.Changes() {
			writes++
			v.Writes = true
		}
		if s.Kind == KindSchema {
			schema = true
		}
	}

	// 1. Statement type.
	readOnly := p.You == ReadOnly
	who := "you"
	if actor == ActorAI {
		readOnly, who = p.AI == ReadOnly, "AI and agents"
	}
	for _, s := range stmts {
		if readOnly && (s.Changes() || s.Unlocks) {
			return block(CheckType, fmt.Sprintf("The policy %s keeps writes from %s read-only; %s changes the database.", p.Name, who, s.Words))
		}
	}
	if schema {
		switch {
		case p.Schema == SchemaBlocked:
			return block(CheckType, fmt.Sprintf("The policy %s blocks schema changes on this connection.", p.Name))
		case p.Schema != SchemaDirect || actor == ActorAI:
			if len(stmts) > 1 {
				return block(CheckType, fmt.Sprintf("Schema changes on this connection run one at a time from Review change (policy %s); this has %d statements.", p.Name, len(stmts)))
			}
			v = block(CheckType, fmt.Sprintf("Schema changes on this connection run from Review change, after you approve them (policy %s).", p.Name))
			v.Review = true
			return v
		}
	}
	approval := v.Writes && (actor == ActorAI || p.You == YouPreview)
	if writes > 0 && len(stmts) > 1 && (approval || p.Limited()) {
		return block(CheckType, fmt.Sprintf("Run writes one statement at a time on this connection: the policy %s checks each one.", p.Name))
	}

	// 2. Blocked list.
	for _, s := range stmts {
		for _, b := range p.Blocked {
			if s.Matches(b) {
				return block(CheckBlocked, fmt.Sprintf("%s is always blocked on this connection; no approval can override it.", b))
			}
		}
	}

	// 3. WHERE clause.
	for _, s := range stmts {
		if p.RequireWhere && (s.Verb == "UPDATE" || s.Verb == "DELETE") && !s.Where {
			return block(CheckWhere, fmt.Sprintf("No WHERE clause: %s would change every row.", s.Verb))
		}
	}

	if writes == 1 && len(stmts) == 1 {
		s := stmts[0]
		if p.MaxRows > 0 && s.Kind != KindWrite && s.Kind != KindSchema {
			return block(CheckRows, fmt.Sprintf("%s does not report how many rows it changes, so the limit of %s rows per statement refuses it.", s.Words, count(p.MaxRows)))
		}
		if p.MaxRows > 0 && s.Verb == "TRUNCATE" {
			return block(CheckRows, fmt.Sprintf("TRUNCATE does not report how many rows it removes, so the limit of %s rows per statement refuses it.", count(p.MaxRows)))
		}
		v.Guard = p.Limited() && s.Kind != KindSchema
	}
	v.Approval = approval && !schema
	return v
}

// count writes n with thousands separators.
func count(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// Count writes n with thousands separators, as messages show it.
func Count(n int64) string { return count(n) }

// For picks the policy a connection uses: the one naming it, or else the
// one for its environment. ok is false when none applies.
func For(policies []Policy, connection, environment string) (Policy, bool) {
	for _, p := range policies {
		if slices.Contains(p.Connections, connection) {
			return p, true
		}
	}
	for _, p := range policies {
		if p.For != "" && p.For == environment {
			return p, true
		}
	}
	return Policy{}, false
}
