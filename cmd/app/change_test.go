package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/policy"
	"github.com/suberahq/rida/internal/store"
)

// changeMgr is a core that records what it was asked.
type changeMgr struct {
	opts    driver.ChangeOptions
	ran     string
	runErr  error
	onCfg   driver.ConnConfig
	onDrv   string
	onSQL   string
	review  driver.ChangeReview
	reviews int
}

func (m *changeMgr) ReviewChange(_ context.Context, _, sql string, opts driver.ChangeOptions) (driver.ChangeReview, error) {
	m.opts, m.reviews = opts, m.reviews+1
	rv := m.review
	rv.Original = sql
	return rv, nil
}

func (m *changeMgr) RunChange(_ context.Context, _, statement string) (driver.ChangeRun, error) {
	m.ran = statement
	return driver.ChangeRun{Ms: 12}, m.runErr
}

func (m *changeMgr) RunChangeOn(_ context.Context, drv string, cfg driver.ConnConfig, statement string, _ *policy.Policy) (driver.ChangeReview, driver.ChangeRun, error) {
	m.onDrv, m.onCfg, m.onSQL = drv, cfg, statement
	return driver.ChangeReview{Checks: []driver.ChangeCheck{{Name: "Table size", Value: "8 kB"}}}, driver.ChangeRun{Ms: 3}, nil
}

func (m *changeMgr) ChangeProgress(context.Context, string, string, string) (driver.ChangeProgress, error) {
	return driver.ChangeProgress{}, nil
}

func (m *changeMgr) LeftInvalid(context.Context, string, string) (string, error) { return "", nil }
func (m *changeMgr) ChangeAllowed(string, string) error                          { return nil }

func TestChangeService(t *testing.T) {
	dir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h, _ := store.NewHistory(dir, 100)
	r := newHistoryRecorder(h, func(store.HistoryEntry) {}, logger)
	prod := store.Connection{ID: "c1", Name: "shop-prod", Driver: "postgres", Environment: store.EnvProduction}
	r.track("s1", prod)
	conns, _ := store.NewConnections(dir)
	staging := store.Connection{ID: "c2", Name: "shop-staging", Driver: "postgres", Host: "stage", Port: 5432, Database: "shop", User: "app", Environment: store.EnvStaging}
	for _, c := range []store.Connection{prod, staging, {ID: "c3", Name: "laptop", Driver: "postgres", Environment: store.EnvLocal}} {
		if err := conns.Save(c); err != nil {
			t.Fatal(err)
		}
	}
	secrets := &store.MemorySecrets{}
	_ = secrets.Set(staging.SecretKey(), "s3cret")
	saved := store.NewSavedQueries(dir+"/queries", "~/rida/queries", dir)
	if _, err := saved.For("shop-prod").Save(store.SavedQuery{Name: "Unpaid orders", SQL: "SELECT * FROM orders WHERE status = 'unpaid'"}, ""); err != nil {
		t.Fatal(err)
	}
	_, _ = saved.For("shop-prod").Save(store.SavedQuery{Name: "Clean up", SQL: "DELETE FROM orders WHERE status = 'void'"}, "")
	_, _ = saved.For("shop-prod").Save(store.SavedQuery{Name: "By status", SQL: "SELECT * FROM orders WHERE status = :status"}, "")
	mgr := &changeMgr{review: driver.ChangeReview{Summary: "Add an index to orders", Statement: "CREATE INDEX CONCURRENTLY x ON orders (status)"}}
	s := &ChangeService{mgr: mgr, history: r, saved: saved, conns: conns, secrets: secrets, log: logger}

	v, err := s.Review(context.Background(), "s1", ReviewRequest{SQL: "CREATE INDEX x ON orders (status)", Context: "SELECT id FROM orders WHERE status = 'unpaid' ORDER BY id"})
	if err != nil {
		t.Fatal(err)
	}
	if !mgr.opts.Production || v.Environment != store.EnvProduction || v.Connection != "shop-prod" {
		t.Errorf("production %+v %+v", mgr.opts, v)
	}
	if len(v.Staging) != 1 || v.Staging[0].Name != "shop-staging" {
		t.Errorf("staging %+v", v.Staging)
	}
	// The query looked at comes first; a write and a query with a
	// parameter are left out.
	if q := mgr.opts.Queries; len(q) != 2 || q[0].Label != "The query you were looking at" || q[1].Label != "Unpaid orders" {
		t.Errorf("queries %+v", q)
	}

	if out, err := s.Run(context.Background(), "s1", v.Statement); err != nil || out.Error != "" || mgr.ran != v.Statement {
		t.Fatalf("run %q %+v %v", mgr.ran, out, err)
	}
	mgr.runErr = errors.New("boom")
	if out, err := s.Run(context.Background(), "s1", "DROP INDEX y"); err != nil || out.Error != "boom" {
		t.Errorf("a failure is told, not thrown: %+v %v", out, err)
	}
	all, _ := h.For("c1")
	if len(all) != 2 || all[0].RunBy != "Schema change" || all[1].Error == "" {
		t.Errorf("history %+v", all)
	}

	run, err := s.RunOnStaging(context.Background(), "c2", v.Statement)
	if err != nil || run.Error != "" || run.Connection != "shop-staging" || mgr.onCfg.Password != "s3cret" || mgr.onCfg.Host != "stage" || mgr.onSQL != v.Statement || len(run.Checks) != 1 {
		t.Errorf("staging %+v %+v %v", run, mgr.onCfg, err)
	}
	if _, err := s.RunOnStaging(context.Background(), "c3", v.Statement); err == nil {
		t.Error("a local connection is not staging")
	}
}

func TestChangeFile(t *testing.T) {
	now := time.Date(2026, 12, 9, 14, 20, 0, 0, time.UTC)
	if got := changeFile("Add an index to orders", now); got != "20261209142000_add_an_index_to_orders.sql" {
		t.Errorf("file %q", got)
	}
	text := changeText(driver.ChangeReview{
		Summary: "Add an index to orders", Statement: "CREATE INDEX CONCURRENTLY x ON orders (status)",
		Rollback: "DROP INDEX CONCURRENTLY IF EXISTS public.x;",
	}, now)
	for _, want := range []string{"-- Add an index to orders\n", "-- It cannot run inside a transaction.", "\nCREATE INDEX CONCURRENTLY x ON orders (status);\n", "-- To undo:\n-- DROP INDEX CONCURRENTLY IF EXISTS public.x;\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in\n%s", want, text)
		}
	}
	if strings.Contains(text, "BEGIN") {
		t.Error("a concurrent build cannot run in a transaction")
	}
	text = changeText(driver.ChangeReview{Summary: "Change orders", Statement: "ALTER TABLE orders ADD COLUMN x int;", InTransaction: true}, now)
	if !strings.Contains(text, "BEGIN;\n\nALTER TABLE orders ADD COLUMN x int;\n\nCOMMIT;") {
		t.Errorf("transaction\n%s", text)
	}
}
