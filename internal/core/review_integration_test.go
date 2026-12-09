package core_test

import (
	"context"
	"errors"
	"testing"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/policy"
)

// TestReviewedWriteOnPostgres dry-runs an agent's write, reads back the
// rows it would change, and runs it only on the rows reviewed.
func TestReviewedWriteOnPostgres(t *testing.T) {
	cfg := pgConfig(t)
	ctx := context.Background()
	ev := events{ch: make(chan core.Progress, 1024)}
	pol := policy.Policy{Name: "agents", You: policy.YouCommit, AI: policy.AIApprove, Schema: policy.SchemaApproval, MaxRows: 5, RequireWhere: true}
	var agent string
	m := core.NewManager(core.Options{OnProgress: ev.on, SpoolDir: t.TempDir(), Policy: func(id string) (policy.Policy, bool) {
		return pol, id == agent
	}})
	defer m.Shutdown(ctx)

	admin, err := m.Connect(ctx, "postgres", cfg)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string) {
		t.Helper()
		id, err := m.Run(admin.ID, sql)
		if err != nil {
			t.Fatal(err)
		}
		if p := ev.await(t, id, ended); p.State != core.StateDone {
			t.Fatalf("%s: %s", sql, p.Error)
		}
		_ = m.CloseQuery(id)
	}
	value := func(sql string) string {
		t.Helper()
		_, rows, _, err := m.QueryReadOnly(ctx, admin.ID, sql, nil, 10, 0)
		if err != nil || len(rows) == 0 || rows[0][0] == nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return *rows[0][0]
	}
	exec(`DROP SCHEMA IF EXISTS rida_review CASCADE; CREATE SCHEMA rida_review;
		CREATE TABLE rida_review.orders (id int PRIMARY KEY, status text NOT NULL, twice int GENERATED ALWAYS AS (id * 2) STORED);
		INSERT INTO rida_review.orders (id, status) SELECT g, CASE WHEN g <= 3 THEN 'failed' ELSE 'paid' END FROM generate_series(1, 10) g`)
	defer exec("DROP SCHEMA rida_review CASCADE")

	s, err := m.Connect(ctx, "postgres", cfg)
	if err != nil {
		t.Fatal(err)
	}
	agent = s.ID
	m.SetAgent(s.ID)
	if a := m.Actor(s.ID, "SELECT 1"); a != policy.ActorAI {
		t.Fatalf("actor %s", a)
	}

	update := "UPDATE rida_review.orders SET status = 'cancelled' WHERE status = 'failed' -- stale"
	g, diff, why, err := m.GateDiff(ctx, s.ID, update)
	if err != nil || g.Blocked != "" || diff == nil || g.Approval == "" {
		t.Fatalf("gate %+v %+v %q %v", g, diff, why, err)
	}
	if g.Rows != 3 || len(diff.Changes) != 3 || !diff.Complete || len(diff.Columns) != 1 || diff.Columns[0] != "status" {
		t.Fatalf("diff %+v", diff)
	}
	ch := diff.Changes[0]
	if *ch.Original["status"] != "failed" || *ch.Values["status"] != "cancelled" {
		t.Fatalf("change %+v", ch)
	}
	if n := value("SELECT count(*) FROM rida_review.orders WHERE status = 'failed'"); n != "3" {
		t.Fatalf("the dry run changed rows: %s failed left", n)
	}

	t.Run("stale", func(t *testing.T) {
		// Another row now matches: the reviewed rows no longer are the
		// ones it changes, so nothing changes.
		exec("UPDATE rida_review.orders SET status = 'failed' WHERE id = 4")
		g, _, _, err := m.GateDiff(ctx, s.ID, update)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.RunReviewed(ctx, s.ID, update, g.Approval, diff); !errors.Is(err, core.ErrReviewStale) {
			t.Fatalf("got %v", err)
		}
		if n := value("SELECT count(*) FROM rida_review.orders WHERE status = 'failed'"); n != "4" {
			t.Fatalf("%s failed left", n)
		}
		exec("UPDATE rida_review.orders SET status = 'paid' WHERE id = 4")
	})

	t.Run("approved", func(t *testing.T) {
		if _, err := m.RunReviewed(ctx, s.ID, update, "", diff); !errors.Is(err, core.ErrNeedsApproval) {
			t.Fatalf("without approval: %v", err)
		}
		g, _, _, err := m.GateDiff(ctx, s.ID, update)
		if err != nil {
			t.Fatal(err)
		}
		res, err := m.RunReviewed(ctx, s.ID, update, g.Approval, diff)
		if err != nil {
			t.Fatal(err)
		}
		if res.Rows != 3 || res.Diff == nil || len(res.Diff.Changes) != 3 || *res.Diff.Changes[0].Original["status"] != "failed" {
			t.Fatalf("ran %+v", res)
		}
		if n := value("SELECT count(*) FROM rida_review.orders WHERE status = 'cancelled'"); n != "3" {
			t.Fatalf("%s cancelled", n)
		}
	})

	t.Run("delete", func(t *testing.T) {
		del := "DELETE FROM rida_review.orders WHERE id IN (9, 10)"
		g, diff, _, err := m.GateDiff(ctx, s.ID, del)
		if err != nil || diff == nil || len(diff.Changes) != 2 {
			t.Fatalf("%+v %v", diff, err)
		}
		if _, ok := diff.Changes[0].Values["twice"]; ok {
			t.Fatal("a generated column is in what undo inserts")
		}
		if _, err := m.RunReviewed(ctx, s.ID, del, g.Approval, diff); err != nil {
			t.Fatal(err)
		}
		if n := value("SELECT count(*) FROM rida_review.orders"); n != "8" {
			t.Fatalf("%s rows", n)
		}
	})

	t.Run("over the limit", func(t *testing.T) {
		g, _, _, err := m.GateDiff(ctx, s.ID, "UPDATE rida_review.orders SET status = 'x' WHERE id > 0")
		if err != nil || g.Check != policy.CheckRows || g.Approval != "" {
			t.Fatalf("%+v %v", g, err)
		}
	})

	t.Run("no key", func(t *testing.T) {
		exec("CREATE TABLE rida_review.log (msg text)")
		g, diff, why, err := m.GateDiff(ctx, s.ID, "INSERT INTO rida_review.log VALUES ('a')")
		if err != nil || diff != nil || why == "" || g.Rows != 1 {
			t.Fatalf("%+v %+v %q %v", g, diff, why, err)
		}
		if _, err := m.RunReviewed(ctx, s.ID, "INSERT INTO rida_review.log VALUES ('a')", g.Approval, nil); err != nil {
			t.Fatal(err)
		}
	})
}
