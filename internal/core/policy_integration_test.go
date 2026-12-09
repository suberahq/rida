package core_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/policy"
)

// TestPolicyOnPostgres holds a session to a policy that changes as the
// test goes, and checks each rule against a real table.
func TestPolicyOnPostgres(t *testing.T) {
	cfg := pgConfig(t)
	ctx := context.Background()
	ev := events{ch: make(chan core.Progress, 1024)}
	var mu sync.Mutex
	var pol *policy.Policy
	var guarded string
	m := core.NewManager(core.Options{OnProgress: ev.on, SpoolDir: t.TempDir(), Policy: func(id string) (policy.Policy, bool) {
		mu.Lock()
		defer mu.Unlock()
		if id != guarded || pol == nil {
			return policy.Policy{}, false
		}
		return *pol, true
	}})
	defer m.Shutdown(ctx)
	set := func(p policy.Policy) {
		mu.Lock()
		pol = &p
		mu.Unlock()
	}

	admin, err := m.Connect(ctx, "postgres", cfg)
	if err != nil {
		t.Fatal(err)
	}
	run := func(session, sql string) core.Progress {
		t.Helper()
		id, err := m.Run(session, sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		p := ev.await(t, id, ended)
		_ = m.CloseQuery(id)
		return p
	}
	value := func(sql string) string {
		t.Helper()
		_, rows, _, err := m.QueryReadOnly(ctx, admin.ID, sql, nil, 10, 0)
		if err != nil || len(rows) == 0 || rows[0][0] == nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return *rows[0][0]
	}
	if p := run(admin.ID, `DROP SCHEMA IF EXISTS rida_policy CASCADE; CREATE SCHEMA rida_policy;
		CREATE TABLE rida_policy.t (id int PRIMARY KEY, v int NOT NULL DEFAULT 0);
		INSERT INTO rida_policy.t (id) SELECT generate_series(1, 20);
		CREATE FUNCTION rida_policy.bump() RETURNS int LANGUAGE sql AS 'UPDATE rida_policy.t SET v = v + 1 WHERE id = 1 RETURNING v'`); p.State != core.StateDone {
		t.Fatal(p.Error)
	}
	defer run(admin.ID, "DROP SCHEMA rida_policy CASCADE")

	s, err := m.Connect(ctx, "postgres", cfg)
	if err != nil {
		t.Fatal(err)
	}
	guarded = s.ID
	base := policy.Policy{Name: "test", You: policy.YouCommit, AI: policy.AIApprove, Schema: policy.SchemaApproval}

	t.Run("read-only", func(t *testing.T) {
		p := base
		p.You = policy.ReadOnly
		set(p)
		var pe *core.PolicyError
		if _, err := m.Run(s.ID, "UPDATE rida_policy.t SET v = 1 WHERE id = 1"); !errors.As(err, &pe) || pe.Check != policy.CheckType {
			t.Fatalf("a write: %v", err)
		}
		if _, err := m.Run(s.ID, "SET default_transaction_read_only = off"); err == nil {
			t.Fatal("turning read-only off must be refused")
		}
		// The server refuses writes too, even from a function a SELECT calls.
		if r := run(s.ID, "SELECT rida_policy.bump()"); r.State != core.StateFailed || !strings.Contains(r.Error, "read-only transaction") {
			t.Fatalf("a writing function: %+v", r)
		}
		p.You = policy.YouCommit
		set(p)
		if r := run(s.ID, "UPDATE rida_policy.t SET v = 0 WHERE id = 1"); r.State != core.StateDone {
			t.Fatalf("writable again: %s", r.Error)
		}
	})

	t.Run("approval", func(t *testing.T) {
		p := base
		p.You, p.MaxRows, p.RequireWhere = policy.YouPreview, 10, true
		set(p)
		sql := "UPDATE rida_policy.t SET v = v + 1 WHERE id <= 3"
		if _, err := m.Run(s.ID, sql); !errors.Is(err, core.ErrNeedsApproval) {
			t.Fatalf("without approval: %v", err)
		}
		g, err := m.Gate(ctx, s.ID, sql, nil, nil)
		if err != nil || g.Blocked != "" || !g.DryRun || g.Rows != 3 || g.Approval == "" || g.Cost <= 0 {
			t.Fatalf("gate: %+v %v", g, err)
		}
		if v := value("SELECT sum(v) FROM rida_policy.t"); v != "0" {
			t.Fatalf("the dry run changed rows: %s", v)
		}
		id, err := m.RunApproved(s.ID, sql, nil, nil, g.Approval)
		if err != nil {
			t.Fatal(err)
		}
		if r := ev.await(t, id, ended); r.State != core.StateDone {
			t.Fatal(r.Error)
		}
		if v := value("SELECT sum(v) FROM rida_policy.t"); v != "3" {
			t.Fatalf("approved run: sum %s", v)
		}
		if _, err := m.RunApproved(s.ID, sql, nil, nil, g.Approval); !errors.Is(err, core.ErrNeedsApproval) {
			t.Fatalf("an approval is used once: %v", err)
		}
		g, _ = m.Gate(ctx, s.ID, "UPDATE rida_policy.t SET v = 0 WHERE id > 0", nil, nil)
		if g.Check != policy.CheckRows || !strings.Contains(g.Blocked, "20 rows") || g.Approval != "" {
			t.Fatalf("over the limit in the dry run: %+v", g)
		}
		g, _ = m.Gate(ctx, s.ID, "DELETE FROM rida_policy.t", nil, nil)
		if g.Check != policy.CheckWhere || g.DryRun {
			t.Fatalf("no where: %+v", g)
		}
		run(admin.ID, "UPDATE rida_policy.t SET v = 0")
	})

	t.Run("row limit", func(t *testing.T) {
		p := base
		p.MaxRows = 5
		set(p)
		r := run(s.ID, "UPDATE rida_policy.t SET v = 9 WHERE id <= 10")
		if r.State != core.StateFailed || !strings.Contains(r.Error, "changed 10 rows, over the limit of 5") {
			t.Fatalf("over the limit: %+v", r)
		}
		if v := value("SELECT sum(v) FROM rida_policy.t"); v != "0" {
			t.Fatalf("rolled back: sum %s", v)
		}
		if r := run(s.ID, "UPDATE rida_policy.t SET v = 1 WHERE id <= 5"); r.State != core.StateDone {
			t.Fatal(r.Error)
		}
		// Inside your own transaction, a savepoint undoes only the write.
		run(s.ID, "BEGIN")
		if r := run(s.ID, "UPDATE rida_policy.t SET v = 9 WHERE id <= 10"); r.State != core.StateFailed {
			t.Fatal("over the limit in a transaction")
		}
		if r := run(s.ID, "UPDATE rida_policy.t SET v = 2 WHERE id = 20"); r.State != core.StateDone {
			t.Fatalf("the transaction goes on: %s", r.Error)
		}
		run(s.ID, "COMMIT")
		if v := value("SELECT sum(v) FROM rida_policy.t"); v != "7" {
			t.Fatalf("after the transaction: sum %s", v)
		}
	})

	t.Run("cost and timeout", func(t *testing.T) {
		p := base
		p.MaxCost = 0.01
		set(p)
		if r := run(s.ID, "UPDATE rida_policy.t SET v = 0 WHERE id = 1"); r.State != core.StateFailed || !strings.Contains(r.Error, "over the budget") {
			t.Fatalf("cost: %+v", r)
		}
		p.MaxCost, p.Timeout = 0, "200ms"
		set(p)
		r := run(s.ID, "UPDATE rida_policy.t SET v = 0 WHERE id = 1 AND (SELECT pg_sleep(2)) IS NULL")
		if r.State != core.StateFailed || !strings.Contains(r.Error, "statement timeout") {
			t.Fatalf("timeout: %+v", r)
		}
		if r := run(s.ID, "SELECT pg_sleep(0.4)"); r.State != core.StateDone {
			t.Fatalf("reads have no timeout: %s", r.Error)
		}
	})

	t.Run("proposed by AI", func(t *testing.T) {
		p := base
		p.AI = policy.ReadOnly
		set(p)
		sql := "UPDATE rida_policy.t SET v = 0 WHERE id = 2"
		m.Proposed(s.ID, sql)
		if _, err := m.Run(s.ID, "update  rida_policy.t set v = 0 where id = 2;"); err == nil {
			t.Fatal("a proposal, as written, follows the rule for AI")
		}
		if r := run(s.ID, "UPDATE rida_policy.t SET v = 0 WHERE id = 3"); r.State != core.StateDone {
			t.Fatalf("your own write: %s", r.Error)
		}
	})

	t.Run("schema", func(t *testing.T) {
		set(base)
		var pe *core.PolicyError
		if _, err := m.Run(s.ID, "CREATE INDEX ON rida_policy.t (v)"); !errors.As(err, &pe) || !pe.Review {
			t.Fatalf("a schema change goes to review: %v", err)
		}
		p := base
		p.Schema = policy.SchemaStaging
		set(p)
		if err := m.ChangeAllowed(s.ID, "CREATE INDEX ON rida_policy.t (v)"); !errors.As(err, &pe) || pe.Check != policy.CheckApprove {
			t.Fatalf("staging first: %v", err)
		}
		m.Staged("create index on rida_policy.t (v);")
		if err := m.ChangeAllowed(s.ID, "CREATE INDEX ON rida_policy.t (v)"); err != nil {
			t.Fatalf("after staging: %v", err)
		}
		p.Blocked = []string{"DROP TABLE"}
		set(p)
		if err := m.ChangeAllowed(s.ID, "drop table rida_policy.t"); !errors.As(err, &pe) || pe.Check != policy.CheckBlocked {
			t.Fatalf("blocked list: %v", err)
		}
		if err := m.WriteAllowed(s.ID, 0, true); err == nil {
			t.Fatal("the structure editor waits for staging too")
		}
	})
}
