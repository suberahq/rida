package main

import (
	"cmp"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/store"
	"github.com/wailsapp/wails/v3/pkg/application"
)

// AuditEntry is one thing done to a database, or asked of it, as the
// audit log lists it: a statement from history, or an agent's request
// that was rejected, expired or is waiting.
type AuditEntry struct {
	ID string    `json:"id"`
	At time.Time `json:"at"`
	// Who is who did it: You, an agent's name, or Ask Rida. Via is where
	// from, such as the command line or a board; RunBy is history's own
	// words.
	Who   string `json:"who"`
	Via   string `json:"via"`
	RunBy string `json:"runBy"`
	// Agent is true for what an agent did or asked.
	Agent        bool              `json:"agent"`
	ConnectionID string            `json:"connectionId"`
	Connection   string            `json:"connection"`
	Environment  store.Environment `json:"environment"`
	// Action is the statement's first line; SQL is all of it.
	Action string `json:"action"`
	SQL    string `json:"sql"`
	// Outcome is what happened in words, and Tone its color: ok, wait,
	// bad or plain.
	Outcome string `json:"outcome"`
	Tone    string `json:"tone"`
	// State is history's: done, failed, cancelled or blocked; or for a
	// request, waiting, rejected, expired or approved.
	State string `json:"state"`
	Rows  int64  `json:"rows"`
	Write bool   `json:"write"`
	Error string `json:"error"`
	// Policy blocked it, or let it run.
	Policy string `json:"policy"`
	// ProposedBy and ApprovedBy are set for a write that waited for
	// approval; Reason is why it was asked for.
	ProposedBy string `json:"proposedBy"`
	ApprovedBy string `json:"approvedBy"`
	Reason     string `json:"reason"`
	Question   string `json:"question"`
	Answer     string `json:"answer"`
	// Request is the agent's request it came from.
	Request string `json:"request"`
	// Commit is the kept commit that undoes it from here; UndoFile is the
	// undo script kept when it ran.
	Commit   string `json:"commit"`
	UndoFile string `json:"undoFile"`
}

// Audit filters, as the page's buttons name them.
const (
	AuditAll        = "all"
	AuditWrites     = "writes"
	AuditBlocked    = "blocked"
	AuditAgents     = "agents"
	AuditProduction = "production"
)

// AuditFilter picks entries: since a time (the zero time for all), one of
// the filters above, and text in the statement, connection or who.
type AuditFilter struct {
	Since  time.Time `json:"since"`
	Show   string    `json:"show"`
	Search string    `json:"search"`
	// Connection is a connection's ID, or "" for every connection.
	Connection string `json:"connection"`
}

// AuditLog is the entries a filter picks, newest first, up to
// maxAuditShown; Total counts them all.
type AuditLog struct {
	Entries []AuditEntry `json:"entries"`
	Total   int          `json:"total"`
}

// maxAuditShown is the most entries the page lists; Export writes all.
const maxAuditShown = 2000

// auditSource is where the audit reads from: history, the requests kept
// once decided, and those waiting.
type auditSource struct {
	history   *store.History
	approvals *store.Approvals
	waiting   func() []WriteRequest
}

// entries is every entry f picks, newest first.
func (src auditSource) entries(f AuditFilter) ([]AuditEntry, error) {
	ids, err := src.history.ConnectionIDs()
	if err != nil {
		return nil, err
	}
	// Approved writes are folded into the history entry they ran as.
	var kept []store.Approval
	if src.approvals != nil {
		if kept, err = src.approvals.Since(f.Since); err != nil {
			return nil, err
		}
	}
	byEntry := map[string]store.Approval{}
	for _, a := range kept {
		if a.Entry != "" {
			byEntry[a.Entry] = a
		}
	}
	var out []AuditEntry
	for _, id := range ids {
		if f.Connection != "" && id != f.Connection {
			continue
		}
		list, err := src.history.For(id)
		if err != nil {
			return nil, err
		}
		for _, e := range list {
			if e.At.Before(f.Since) {
				continue
			}
			out = append(out, historyAudit(e, byEntry))
		}
	}
	seen := map[string]bool{}
	if src.waiting != nil {
		for _, r := range src.waiting() {
			seen[r.ID] = true
			if r.Status == RequestWaiting && (f.Connection == "" || r.ConnID == f.Connection) {
				out = append(out, requestAudit(store.Approval{
					ID: r.ID, Kind: r.Kind, Agent: r.Agent, AgentName: r.AgentName, ConnectionID: r.ConnID,
					Connection: r.Connection, Environment: r.Environment, SQL: r.SQL, Reason: r.Reason,
					Policy: r.Gate.Policy, Rows: int64(r.DiffRows), Created: r.Created, Status: r.Status,
					Question: r.Question, Answer: r.Answer,
				}))
			}
		}
	}
	for _, a := range kept {
		if a.Entry != "" || (f.Connection != "" && a.ConnectionID != f.Connection) {
			continue
		}
		out = append(out, requestAudit(a))
	}
	out = slices.DeleteFunc(out, func(e AuditEntry) bool { return !f.picks(e) })
	slices.SortStableFunc(out, func(a, b AuditEntry) int { return b.At.Compare(a.At) })
	return out, nil
}

// picks says whether the filter keeps e.
func (f AuditFilter) picks(e AuditEntry) bool {
	switch f.Show {
	case AuditWrites:
		if !e.Write {
			return false
		}
	case AuditBlocked:
		if e.State != store.HistoryBlocked {
			return false
		}
	case AuditAgents:
		if !e.Agent {
			return false
		}
	case AuditProduction:
		if e.Environment != store.EnvProduction {
			return false
		}
	}
	q := strings.ToLower(strings.TrimSpace(f.Search))
	if q == "" {
		return true
	}
	for _, s := range []string{e.SQL, e.Connection, e.Who, e.RunBy, e.Reason, e.Policy} {
		if strings.Contains(strings.ToLower(s), q) {
			return true
		}
	}
	return false
}

// historyAudit is a history entry as the audit lists it, with the
// request it ran from, when an agent asked for it.
func historyAudit(e store.HistoryEntry, byEntry map[string]store.Approval) AuditEntry {
	a := AuditEntry{
		ID: e.ID, At: e.At, RunBy: e.RunBy, ConnectionID: e.ConnectionID, Connection: e.Connection,
		Environment: e.Environment, Action: sqlAction(e.SQL), SQL: e.SQL, State: e.State, Rows: e.Rows,
		Write: e.Write || isChange(e.Driver, e.SQL), Error: e.Error, Policy: e.Policy, Request: e.Request,
	}
	a.Who, a.Via, a.Agent = whoRan(e.RunBy)
	if e.Undoable {
		a.Commit = e.ID
	}
	approved := ""
	if _, by, ok := strings.Cut(e.RunBy, ", approved "); ok {
		approved = "You, " + strings.TrimPrefix(by, "by you")
		if by == "by you" {
			approved = "You, after the dry run"
		}
	}
	if r, ok := byEntry[e.ID]; ok {
		a.ProposedBy, a.Reason, a.Question, a.Answer, a.UndoFile, a.Request = r.AgentName, r.Reason, r.Question, r.Answer, r.UndoFile, r.ID
		a.Policy = cmp.Or(a.Policy, r.Policy)
		if r.Agent == cliAgent.ID {
			a.ProposedBy = "You, from the command line"
		}
	} else if a.Agent && approved != "" {
		a.ProposedBy = a.Who
	}
	a.ApprovedBy = approved
	switch e.State {
	case store.HistoryBlocked:
		a.Outcome, a.Tone = "Blocked by policy", "bad"
	case "failed":
		a.Outcome, a.Tone = "Failed", "bad"
	case "cancelled":
		a.Outcome, a.Tone = "Cancelled", "plain"
	default:
		switch {
		case a.Write && approved != "":
			a.Outcome, a.Tone = "Approved · committed", "ok"
		case a.Write:
			a.Outcome, a.Tone = "Committed", "ok"
		default:
			a.Outcome, a.Tone = "Read · "+plural(int(e.Rows), "row"), "plain"
		}
	}
	return a
}

// requestAudit is an agent's request that ran nothing (yet).
func requestAudit(r store.Approval) AuditEntry {
	a := AuditEntry{
		ID: r.ID, At: r.Decided, Who: r.AgentName, Agent: r.Agent != cliAgent.ID, RunBy: r.AgentName + " (agent)",
		ConnectionID: r.ConnectionID, Connection: r.Connection, Environment: r.Environment,
		Action: sqlAction(r.SQL), SQL: r.SQL, State: r.Status, Rows: r.Rows, Write: true, Policy: r.Policy,
		ProposedBy: r.AgentName, Reason: r.Reason, Question: r.Question, Answer: r.Answer, Request: r.ID,
		UndoFile: r.UndoFile,
	}
	if r.Agent == cliAgent.ID {
		a.Who, a.Via, a.RunBy, a.ProposedBy = "You", "command line", cliRunBy, "You, from the command line"
	}
	switch r.Status {
	case RequestWaiting:
		a.At, a.Outcome, a.Tone = r.Created, "Waiting for you", "wait"
	case RequestRejected:
		a.Outcome, a.Tone = "Rejected by you", "bad"
		if _, why, ok := strings.Cut(r.Outcome, ": "); ok {
			a.Error = why
		}
	case RequestExpired:
		a.Outcome, a.Tone = "Expired, nothing ran", "plain"
	default:
		a.Outcome, a.Tone, a.ApprovedBy = "Approved", "ok", "You"
		if r.Kind == RequestSchema {
			a.Outcome = "Approved · run from Review change"
		}
	}
	return a
}

// whoRan reads history's RunBy: who ran it, from where, and whether an
// agent did.
func whoRan(runBy string) (who, via string, agent bool) {
	head, _, _ := strings.Cut(runBy, ", approved ")
	switch {
	case head == "" || head == "you":
		return "You", "", false
	case head == cliRunBy:
		return "You", "command line", false
	case strings.HasSuffix(head, " (agent)"):
		return strings.TrimSuffix(head, " (agent)"), "MCP", true
	case head == "Ask Rida":
		return "Ask Rida", "", false
	}
	// Boards, backups, restores and the structure and schema change
	// pages run what you asked for.
	return "You", strings.ToLower(head[:1]) + head[1:], false
}

// AuditService serves the audit log: everything run on any connection,
// and what agents asked for, from what Rida keeps on this computer.
type AuditService struct {
	src   auditSource
	clock func() time.Time
}

func newAuditService(history *store.History, approvals *store.Approvals, agents *AgentService) *AuditService {
	src := auditSource{history: history, approvals: approvals}
	if agents != nil {
		src.waiting = agents.Requests
	}
	return &AuditService{src: src, clock: time.Now}
}

// List is the entries f picks, newest first, the first maxAuditShown.
func (s *AuditService) List(f AuditFilter) (AuditLog, error) {
	all, err := s.src.entries(f)
	if err != nil {
		return AuditLog{Entries: []AuditEntry{}}, err
	}
	log := AuditLog{Entries: all, Total: len(all)}
	if len(all) > maxAuditShown {
		log.Entries = all[:maxAuditShown]
	}
	if log.Entries == nil {
		log.Entries = []AuditEntry{}
	}
	return log, nil
}

// Export asks where to save the entries f picks, all of them, and writes
// them as CSV, or JSON for a .json file. It returns the file, as shown,
// or "" when the dialog was cancelled.
func (s *AuditService) Export(f AuditFilter) (string, error) {
	all, err := s.src.entries(f)
	if err != nil {
		return "", err
	}
	dir, _ := os.UserHomeDir()
	path, err := application.Get().Dialog.SaveFile().
		SetFilename("rida-audit-" + s.clock().Format("2006-01-02") + ".csv").
		SetDirectory(filepath.Join(dir, "Downloads")).
		CanCreateDirectories(true).
		PromptForSingleSelection()
	if err != nil || path == "" {
		return "", err
	}
	return shownPath(path), writeAudit(path, all)
}

// writeAudit writes entries to path: JSON for a .json file, else CSV.
func writeAudit(path string, entries []AuditEntry) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if strings.EqualFold(filepath.Ext(path), ".json") {
		enc := json.NewEncoder(f)
		enc.SetIndent("", "  ")
		err = enc.Encode(entries)
	} else {
		err = auditCSV(f, entries)
	}
	return errors.Join(err, f.Close())
}

func auditCSV(w interface{ Write([]byte) (int, error) }, entries []AuditEntry) error {
	c := csv.NewWriter(w)
	_ = c.Write([]string{"time", "who", "run by", "connection", "environment", "outcome", "rows", "policy", "proposed by", "approved by", "reason", "error", "sql"})
	for _, e := range entries {
		_ = c.Write([]string{
			e.At.UTC().Format(time.RFC3339), e.Who, e.RunBy, e.Connection, string(e.Environment), e.Outcome,
			strconv.FormatInt(e.Rows, 10), e.Policy, e.ProposedBy, e.ApprovedBy, e.Reason, e.Error, e.SQL,
		})
	}
	c.Flush()
	if err := c.Error(); err != nil {
		return fmt.Errorf("write the audit: %w", err)
	}
	return nil
}

// maxAction is the longest an action is listed, in characters.
const maxAction = 160

// sqlAction is a statement on one line, without its comments, to list it.
func sqlAction(sql string) string {
	var words []string
	for _, line := range strings.Split(sql, "\n") {
		if t := strings.TrimSpace(line); t != "" && !strings.HasPrefix(t, "--") {
			words = append(words, strings.Fields(t)...)
		}
	}
	s := strings.Join(words, " ")
	if r := []rune(s); len(r) > maxAction {
		s = strings.TrimSpace(string(r[:maxAction-1])) + "…"
	}
	return s
}
