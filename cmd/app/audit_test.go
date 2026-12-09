package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/store"
)

func TestAuditEntries(t *testing.T) {
	dir := t.TempDir()
	h, _ := store.NewHistory(dir, 100)
	approvals := store.NewApprovals(dir)
	now := time.Now().UTC()
	at := func(m int) time.Time { return now.Add(-time.Duration(m) * time.Minute) }
	add := func(e store.HistoryEntry) {
		t.Helper()
		if err := h.Add(e); err != nil {
			t.Fatal(err)
		}
	}
	prod := func(e store.HistoryEntry) store.HistoryEntry {
		e.ConnectionID, e.Connection, e.Environment = "c2", "shop-prod", store.EnvProduction
		return e
	}
	add(prod(store.HistoryEntry{ID: "h1", At: at(50), RunBy: "you", SQL: "SELECT * FROM orders", State: "done", Rows: 37}))
	add(prod(store.HistoryEntry{ID: "h2", At: at(40), RunBy: "Claude Code (agent), approved by you", SQL: "-- fix\nUPDATE orders\nSET status = 'cancelled'\n  WHERE id < 10", State: "done", Rows: 9, Write: true, Undoable: true, Policy: "production-default", Request: "r1"}))
	add(prod(store.HistoryEntry{ID: "h3", At: at(30), RunBy: "Cursor (agent)", SQL: "DELETE FROM sessions", State: store.HistoryBlocked, Policy: "production-default", Error: "No WHERE clause"}))
	add(store.HistoryEntry{ID: "h4", At: at(20), ConnectionID: "c1", Connection: "shop-staging", Environment: store.EnvStaging, RunBy: "you (command line)", SQL: "UPDATE products SET price = 1 WHERE id = 2", State: "done", Rows: 1, Write: true})
	add(prod(store.HistoryEntry{ID: "old", At: at(60 * 48), RunBy: "you", SQL: "SELECT 1", State: "done"}))
	approvals.Add(store.Approval{ID: "r1", Kind: RequestWrite, Agent: "a1", AgentName: "Claude Code", ConnectionID: "c2", Connection: "shop-prod", Environment: store.EnvProduction, SQL: "UPDATE orders SET status = 'cancelled' WHERE id < 10", Reason: "Payments failed", Status: RequestApproved, Created: at(45), Decided: at(40), Entry: "h2", UndoFile: "~/undo/1.sql"})
	approvals.Add(store.Approval{ID: "r2", Kind: RequestWrite, Agent: "a2", AgentName: "Rida bot", ConnectionID: "c1", Connection: "shop-staging", Environment: store.EnvStaging, SQL: "UPDATE products SET price = round(price)", Status: RequestRejected, Outcome: "Rejected: not now", Created: at(15), Decided: at(10)})
	src := auditSource{history: h, approvals: approvals, waiting: func() []WriteRequest {
		return []WriteRequest{{ID: "r3", Kind: RequestSchema, Agent: "cli", AgentName: "Command line", ConnID: "c2", Connection: "shop-prod", Environment: store.EnvProduction, SQL: "CREATE INDEX i ON orders (status)", Status: RequestWaiting, Created: at(5)}}
	}}
	since := now.Add(-24 * time.Hour)

	all, err := src.entries(AuditFilter{Since: since})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range all {
		ids = append(ids, e.ID)
	}
	if strings.Join(ids, " ") != "r3 r2 h4 h3 h2 h1" {
		t.Fatalf("order %v", ids)
	}
	byID := map[string]AuditEntry{}
	for _, e := range all {
		byID[e.ID] = e
	}
	if e := byID["h2"]; e.Who != "Claude Code" || !e.Agent || e.ProposedBy != "Claude Code" || e.ApprovedBy != "You, after the dry run" || e.Reason != "Payments failed" ||
		e.Outcome != "Approved · committed" || e.Commit != "h2" || e.UndoFile != "~/undo/1.sql" || e.Action != "UPDATE orders SET status = 'cancelled' WHERE id < 10" {
		t.Fatalf("approved write %+v", e)
	}
	if e := byID["h3"]; e.Outcome != "Blocked by policy" || e.Tone != "bad" || !e.Write || e.Who != "Cursor" {
		t.Fatalf("blocked %+v", e)
	}
	if e := byID["h4"]; e.Who != "You" || e.Via != "command line" || e.Outcome != "Committed" {
		t.Fatalf("command line %+v", e)
	}
	if e := byID["h1"]; e.Outcome != "Read · 37 rows" || e.Write {
		t.Fatalf("read %+v", e)
	}
	if e := byID["r2"]; e.Outcome != "Rejected by you" || e.Error != "not now" {
		t.Fatalf("rejected %+v", e)
	}
	if e := byID["r3"]; e.Outcome != "Waiting for you" || e.Who != "You" || e.Agent {
		t.Fatalf("waiting %+v", e)
	}

	count := func(f AuditFilter) int {
		f.Since = since
		got, err := src.entries(f)
		if err != nil {
			t.Fatal(err)
		}
		return len(got)
	}
	if n := count(AuditFilter{Show: AuditWrites}); n != 5 {
		t.Fatalf("writes %d", n)
	}
	if n := count(AuditFilter{Show: AuditBlocked}); n != 1 {
		t.Fatalf("blocked %d", n)
	}
	if n := count(AuditFilter{Show: AuditAgents}); n != 3 {
		t.Fatalf("agents %d", n)
	}
	if n := count(AuditFilter{Show: AuditProduction}); n != 4 {
		t.Fatalf("production %d", n)
	}
	if n := count(AuditFilter{Search: "SESSIONS"}); n != 1 {
		t.Fatalf("search %d", n)
	}
	if n := count(AuditFilter{Connection: "c1"}); n != 2 {
		t.Fatalf("connection %d", n)
	}
	if got, _ := src.entries(AuditFilter{}); len(got) != 7 {
		t.Fatalf("all time %d", len(got))
	}

	var b bytes.Buffer
	if err := auditCSV(&b, all[:1]); err != nil || !strings.HasPrefix(b.String(), "time,who,") || !strings.Contains(b.String(), "Waiting for you") {
		t.Fatalf("csv %q %v", b.String(), err)
	}
}

func TestWhoRan(t *testing.T) {
	for runBy, want := range map[string][3]string{
		"you":                                  {"You", "", "false"},
		"you (command line), approved in Rida": {"You", "command line", "false"},
		"Cursor (agent)":                       {"Cursor", "MCP", "true"},
		"Board":                                {"You", "board", "false"},
		"Ask Rida":                             {"Ask Rida", "", "false"},
	} {
		who, via, agent := whoRan(runBy)
		if who != want[0] || via != want[1] || (agent && want[2] != "true") || (!agent && want[2] != "false") {
			t.Fatalf("%s: %s %s %v", runBy, who, via, agent)
		}
	}
}
