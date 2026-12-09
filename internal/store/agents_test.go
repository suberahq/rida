package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAgents(t *testing.T) {
	dir := t.TempDir()
	s := NewAgents(dir)
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	a, err := s.Add(Agent{Name: "Claude Code", Tools: DefaultAgentTools}, now)
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != "claude-code" || a.Token == "" || !a.Expires.Equal(now.Add(AgentAccess)) {
		t.Fatalf("%+v", a)
	}
	if _, err := s.Add(Agent{Name: "claude code"}, now); !errors.Is(err, ErrAgentIDTaken) {
		t.Fatalf("same id: %v", err)
	}
	if _, err := s.Add(Agent{Name: "x", ID: "Bad ID"}, now); err == nil {
		t.Fatal("a bad id was taken")
	}
	if fi, err := os.Stat(filepath.Join(dir, "agents.json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file mode: %v %v", fi.Mode(), err)
	}
	if _, err := s.Authenticate("claude-code", a.Token); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate("claude-code", "nope"); !errors.Is(err, ErrAgentToken) {
		t.Fatalf("bad token: %v", err)
	}
	r, err := s.Rotate("claude-code", now.Add(40*24*time.Hour))
	if err != nil || r.Token == a.Token || r.Expired(now.Add(41*24*time.Hour)) {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := s.Authenticate("claude-code", a.Token); !errors.Is(err, ErrAgentToken) {
		t.Fatal("the old token still works")
	}
	u, err := s.Update("claude-code", func(a *Agent) error {
		a.Paused, a.Token, a.Connections = true, "stolen", nil
		return nil
	})
	if err != nil || !u.Paused || u.Token != r.Token || u.Connections == nil {
		t.Fatalf("%+v %v", u, err)
	}
	if err := s.Delete("claude-code"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get("claude-code"); !errors.Is(err, ErrNoAgent) {
		t.Fatal(err)
	}
	if AgentID("  Nightly report (CLI) ") != "nightly-report-cli" || AgentID("!!") != "agent" {
		t.Fatal(AgentID("  Nightly report (CLI) "))
	}
}

func TestAgentActivity(t *testing.T) {
	dir := t.TempDir()
	s := NewAgentActivity(dir)
	day1 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.Local)
	for range 3 {
		s.Add("cursor", day1, func(c *AgentCounts) { c.Reads++ })
	}
	s.Add("cursor", day1, func(c *AgentCounts) { c.Blocked++ })
	again := NewAgentActivity(dir)
	d := again.Today(day1)
	if d.Counts["cursor"].Reads != 3 || d.Counts["cursor"].Blocked != 1 || d.Last["cursor"].IsZero() {
		t.Fatalf("%+v", d)
	}
	next := again.Today(day1.Add(24 * time.Hour))
	if len(next.Counts) != 0 || next.Last["cursor"].IsZero() {
		t.Fatalf("a new day: %+v", next)
	}
}

// Agents saved before the organize tools existed get them; one switched
// off keeps them off.
func TestAgentToolsOrganizeDefault(t *testing.T) {
	var old, off AgentTools
	if err := json.Unmarshal([]byte(`{"schema":true,"read":true}`), &old); err != nil {
		t.Fatal(err)
	}
	if !old.Organize || !old.Schema || old.Write {
		t.Errorf("saved before organize: %+v", old)
	}
	if err := json.Unmarshal([]byte(`{"schema":true,"organize":false}`), &off); err != nil {
		t.Fatal(err)
	}
	if off.Organize {
		t.Error("organize switched off came back on")
	}
}
