package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suberahq/rida/internal/policy"
	"github.com/suberahq/rida/internal/store"
)

func TestPolicyService(t *testing.T) {
	dir := t.TempDir()
	conns, err := store.NewConnections(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []store.Connection{
		{ID: "p", Name: "shop-prod", Driver: "postgres", Host: "h", Port: 5432, Database: "shop", User: "u", Environment: store.EnvProduction},
		{ID: "r", Name: "analytics-replica", Driver: "postgres", Host: "h", Port: 5432, Database: "a", User: "u", Environment: store.EnvProduction},
		{ID: "l", Name: "laptop", Driver: "postgres", Host: "h", Port: 5432, Database: "l", User: "u", Environment: store.EnvLocal},
	} {
		if err := conns.Save(c); err != nil {
			t.Fatal(err)
		}
	}
	r := newHistoryRecorder(nil, func(store.HistoryEntry) {}, nil)
	c, _ := conns.Get("p")
	r.track("s1", c)
	file := filepath.Join(dir, "policies.yaml")
	ps := store.NewPolicies(file, "~/rida/policies.yaml")
	s := &PolicyService{store: ps, conns: conns, history: r, log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	v, err := s.List()
	if err != nil || v.Saved || len(v.Policies) != 4 {
		t.Fatalf("defaults: %+v %v", v, err)
	}
	if got := len(v.Policies[0].Uses); got != 2 {
		t.Fatalf("production-default is used by %d connections, want 2", got)
	}
	if p, _ := s.forSession("s1"); p.Name != "production-default" {
		t.Fatalf("session policy: %s", p.Name)
	}

	// Naming a connection moves it to the policy.
	agents := v.Policies[3].Policy
	agents.Connections = []string{"shop-prod"}
	if v, err = s.Save(agents, agents.Name); err != nil {
		t.Fatal(err)
	}
	if !v.Saved || len(v.Policies[0].Uses) != 1 || len(v.Policies[3].Uses) != 1 || !v.Policies[3].Uses[0].Named {
		t.Fatalf("after naming: %+v", v.Policies)
	}
	if p, _ := s.forSession("s1"); p.Name != "agents-read-only" {
		t.Fatalf("session policy after naming: %s", p.Name)
	}
	text, _ := os.ReadFile(file)
	if !strings.Contains(string(text), "- shop-prod") || !strings.Contains(string(text), "max_rows: 1000") {
		t.Fatalf("the file:\n%s", text)
	}

	// A new policy takes a name no other has, and is for no environment.
	strict := v.Policies[0].Policy
	strict.Name, strict.For, strict.Connections = "agents-read-only", "", nil
	if _, err := s.Save(strict, ""); err == nil {
		t.Fatal("a second policy with the same name")
	}
	strict.Name = "strict"
	strict.Connections = []string{"shop-prod"}
	if v, err = s.Save(strict, ""); err != nil {
		t.Fatal(err)
	}
	if len(v.Policies) != 5 || len(v.Policies[3].Uses) != 0 {
		t.Fatalf("shop-prod moved to strict: %+v", v.Policies)
	}
	if _, err := s.Delete("production-default"); err == nil {
		t.Fatal("the policy for an environment stays")
	}
	if v, err = s.Delete("strict"); err != nil || len(v.Policies) != 4 {
		t.Fatalf("delete: %v", err)
	}
	if p, _ := s.forSession("s1"); p.Name != "production-default" {
		t.Fatalf("back to the environment's policy: %s", p.Name)
	}

	// A renamed connection keeps its policy.
	agents.Connections = []string{"laptop"}
	if _, err := s.Save(agents, agents.Name); err != nil {
		t.Fatal(err)
	}
	if err := ps.RenameConnection("laptop", "macbook"); err != nil {
		t.Fatal(err)
	}
	list, _ := ps.Load()
	if list[3].Connections[0] != "macbook" {
		t.Fatalf("rename: %+v", list[3].Connections)
	}

	// Import replaces by name, and the one for an environment.
	in := filepath.Join(dir, "in.yaml")
	os.WriteFile(in, []byte("policies:\n  - name: prod-strict\n    for: production\n    you: read-only\n    ai: read-only\n    schema: blocked\n"), 0o644)
	if v, err = s.importFile(in); err != nil {
		t.Fatal(err)
	}
	if v.Policies[0].Name != "prod-strict" || len(v.Policies) != 4 {
		t.Fatalf("import: %+v", v.Policies[0].Policy)
	}
	os.WriteFile(in, []byte("policies:\n  - name: x\n    you: sometimes\n"), 0o644)
	if _, err := s.importFile(in); err == nil {
		t.Fatal("a bad policy is refused")
	}

	// A broken file falls back to the defaults, never to no rules.
	os.WriteFile(file, []byte("policies: [\n"), 0o644)
	if p, ok := s.forSession("s1"); !ok || p.Name != "production-default" {
		t.Fatalf("broken file: %s %v", p.Name, ok)
	}
}

func TestPolicyTest(t *testing.T) {
	s := &PolicyService{}
	p := policy.Defaults()[0]
	test := func(sql string, a policy.Actor) PolicyTestResult {
		t.Helper()
		res, err := s.Test(context.Background(), PolicyTest{Policy: p, SQL: sql, Actor: a})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := test("DELETE FROM orders;", policy.ActorAI)
	if res.Outcome != "blocked" || !strings.Contains(res.Detail, "No WHERE clause") {
		t.Fatalf("delete everything: %+v", res)
	}
	if len(res.Steps) != 6 || res.Steps[2].State != "failed" || res.Steps[3].State != "skipped" || res.Steps[0].State != "passed" {
		t.Fatalf("steps: %+v", res.Steps)
	}
	if res := test("UPDATE orders SET status = 'paid' WHERE id = 1", policy.ActorYou); res.Outcome != "approval" || res.Steps[3].State != "later" {
		t.Fatalf("an update on production: %+v", res)
	}
	if res := test("SELECT 1", policy.ActorYou); res.Outcome != "runs" {
		t.Fatalf("a read: %+v", res)
	}
	if res := test("ALTER TABLE orders ADD COLUMN x int", policy.ActorYou); res.Outcome != "review" {
		t.Fatalf("a schema change: %+v", res)
	}
}
