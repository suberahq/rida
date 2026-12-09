package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/policy"
	"github.com/suberahq/rida/internal/store"
)

func TestParseArgs(t *testing.T) {
	a, err := parseArgs([]string{"shop", "--saved", "unpaid", "--days", "14", "--param=x=1", "--writes", "-f", "a.sql"}, []string{"saved", "f"}, []string{"writes"})
	if err != nil {
		t.Fatal(err)
	}
	if len(a.pos) != 1 || a.flags["saved"] != "unpaid" || a.flags["f"] != "a.sql" || a.flags["writes"] != "true" || a.params["days"] != "14" || a.params["x"] != "1" {
		t.Fatalf("%+v", a)
	}
	if _, err := parseArgs([]string{"--saved"}, []string{"saved"}, nil); err == nil {
		t.Fatal("a flag without its value")
	}
}

func TestParseSince(t *testing.T) {
	for in, want := range map[string]time.Duration{"24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "90m": 90 * time.Minute} {
		if got, err := parseSince(in); err != nil || got != want {
			t.Fatalf("%s: %v %v", in, got, err)
		}
	}
	if _, err := parseSince("soon"); err == nil {
		t.Fatal("soon")
	}
}

// TestCLIOnPostgres runs each command against the test database, with the
// app's socket open for the requests that need approval.
func TestCLIOnPostgres(t *testing.T) {
	if os.Getenv("RIDA_TEST_PG") == "" {
		t.Skip("set RIDA_TEST_PG=1 with the compose database running")
	}
	ctx := context.Background()
	sockDir, err := os.MkdirTemp("", "rida")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	dir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	conns, _ := store.NewConnections(dir)
	staging := store.Connection{ID: "c1", Name: "shop-staging", Driver: "postgres", Host: "localhost", Port: 5432, Database: "rida", User: "rida", Environment: store.EnvStaging, TLS: "off"}
	prod := store.Connection{ID: "c2", Name: "shop-prod", Driver: "postgres", Host: "localhost", Port: 5432, Database: "rida", User: "rida", Environment: store.EnvProduction, TLS: "off"}
	conns.Save(staging)
	conns.Save(prod)
	secrets := &store.MemorySecrets{}
	secrets.Set(staging.SecretKey(), "rida")
	secrets.Set(prod.SecretKey(), "rida")
	policyStore := store.NewPolicies(filepath.Join(dir, "policies.yaml"), "policies.yaml")
	history, _ := store.NewHistory(dir, 100)
	commits, _ := store.NewCommits(dir, 10)

	// The app, which takes requests over its socket.
	appRec := newHistoryRecorder(history, func(store.HistoryEntry) {}, logger)
	appRec.commits = commits
	var appPolicies *PolicyService
	appMgr := core.NewManager(core.Options{SpoolDir: t.TempDir(), OnQueryEnd: appRec.record, Policy: func(id string) (policy.Policy, bool) { return appPolicies.forSession(id) }})
	t.Cleanup(func() { appMgr.Shutdown(context.Background()) })
	appPolicies = &PolicyService{store: policyStore, conns: conns, history: appRec, mgr: appMgr, log: logger}
	svc := &AgentService{
		agents: store.NewAgents(dir), activity: store.NewAgentActivity(dir), approvals: store.NewApprovals(dir), conns: conns, secrets: secrets,
		mgr: appMgr, history: appRec, policies: appPolicies, undoDir: filepath.Join(dir, "undo"),
		log: logger, socket: MCPSocket(sockDir), masker: newMasker(),
	}
	if err := svc.listen(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.ServiceShutdown() })

	// The command line, as newCLIApp makes it.
	rec := newHistoryRecorder(history, func(store.HistoryEntry) {}, logger)
	rec.commits, rec.runBy = commits, cliRunBy
	var policies *PolicyService
	mgr := core.NewManager(core.Options{SpoolDir: t.TempDir(), OnQueryEnd: rec.record, Policy: func(id string) (policy.Policy, bool) { return policies.forSession(id) }})
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })
	policies = &PolicyService{store: policyStore, conns: conns, history: rec, mgr: mgr, log: logger}
	queries := filepath.Join(dir, "queries")
	saved := store.NewSavedQueries(queries, "queries", dir)
	run := func(stdin string, tty bool, args ...string) (int, string, string) {
		t.Helper()
		var out, errw bytes.Buffer
		a := &cliApp{
			in: strings.NewReader(stdin), out: &out, err: &errw, tty: tty,
			dir: dir, conns: conns, history: history, approvals: store.NewApprovals(dir), recorder: rec, mgr: mgr, policies: policies,
			saved: saved, secrets: secrets, undoDir: filepath.Join(dir, "undo"), socket: svc.socket,
			getenv: func(string) string { return "" },
		}
		code, err := a.run(ctx, args[0], args[1:])
		if err != nil {
			errw.WriteString(err.Error())
			if code == exitDone {
				code = exitError
			}
		}
		return code, out.String(), errw.String()
	}

	admin, err := mgr.Connect(ctx, "postgres", driver.ConnConfig{Host: "localhost", Port: 5432, Database: "rida", User: "rida", Password: "rida", TLS: driver.TLSOff})
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string) {
		t.Helper()
		g, err := mgr.Gate(ctx, admin.ID, sql, nil, nil)
		if err != nil || g.Blocked != "" {
			t.Fatal(err, g.Blocked)
		}
		if _, err := mgr.RunReviewed(ctx, admin.ID, sql, g.Approval, nil); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec("CREATE TABLE IF NOT EXISTS cli_orders (id int PRIMARY KEY, status text, total numeric)")
	t.Cleanup(func() { exec("DROP TABLE cli_orders") })
	exec("TRUNCATE cli_orders")
	exec("INSERT INTO cli_orders SELECT g, CASE WHEN g <= 3 THEN 'pending' ELSE 'paid' END, g * 10 FROM generate_series(1, 8) g")
	count := func(status string) string {
		_, rows, _, err := mgr.QueryReadOnly(ctx, admin.ID, "SELECT count(*) FROM cli_orders WHERE status = '"+status+"'", nil, 1, 0)
		if err != nil {
			t.Fatal(err)
		}
		return *rows[0][0]
	}

	// query reads, as a table, CSV or JSON, with a saved query's parameters.
	code, out, errText := run("", false, "query", "shop-staging", "SELECT id, status, total FROM cli_orders WHERE id <= 2 ORDER BY id")
	if code != exitDone || !strings.Contains(out, "id   status    total") || !strings.Contains(out, " 2   pending      20") || !strings.Contains(errText, "2 rows") {
		t.Fatalf("query %d:\n%s%s", code, out, errText)
	}
	if code, out, _ := run("", false, "query", "shop-staging", "--format", "csv", "SELECT id, status FROM cli_orders WHERE id = 1"); code != exitDone || out != "id,status\n1,pending\n" {
		t.Fatalf("csv %d: %q", code, out)
	}
	os.MkdirAll(filepath.Join(queries, "shop-staging"), 0o755)
	os.WriteFile(filepath.Join(queries, "shop-staging", "by-status.sql"), []byte("-- name: By status\nSELECT count(*) AS n FROM cli_orders WHERE status = :status"), 0o644)
	if code, out, errText := run("", false, "query", "shop-staging", "--saved", "by-status", "--status", "paid", "--format", "json"); code != exitDone || !strings.Contains(out, `"n": "5"`) {
		t.Fatalf("saved %d: %s%s", code, out, errText)
	}
	if code, _, errText := run("", false, "query", "shop-staging", "DELETE FROM cli_orders"); code != exitError || !strings.Contains(errText, "only reads") {
		t.Fatalf("write in query %d: %s", code, errText)
	}
	if code, _, errText := run("", false, "query", "nowhere", "SELECT 1"); code != exitError || !strings.Contains(errText, "shop-prod") {
		t.Fatalf("unknown connection %d: %s", code, errText)
	}

	// diff dry-runs, even where the policy commits at once, and keeps
	// nothing.
	code, out, errText = run("", false, "diff", "shop-staging", "UPDATE cli_orders SET status = 'paid' WHERE status = 'pending'")
	if code != exitDone || !strings.Contains(out, "3 rows would change") || !strings.Contains(out, "cli_orders 1  status  pending → paid") || count("pending") != "3" {
		t.Fatalf("diff %d:\n%s%s", code, out, errText)
	}
	if code, out, _ := run("", false, "diff", "shop-staging", "DELETE FROM cli_orders"); code != exitBlocked || !strings.Contains(out, "blocked") {
		t.Fatalf("diff without where %d:\n%s", code, out)
	}

	// apply on staging commits at once; without WHERE it is blocked.
	if code, out, errText := run("", false, "apply", "shop-staging", "UPDATE cli_orders SET total = 0 WHERE id = 8"); code != exitDone || !strings.Contains(out, "UPDATE 1") {
		t.Fatalf("apply staging %d:\n%s%s", code, out, errText)
	}
	if code, _, _ := run("", false, "apply", "shop-staging", "DELETE FROM cli_orders"); code != exitBlocked {
		t.Fatalf("apply without where %d", code)
	}

	// On production a write needs approval: with no one at a terminal it
	// waits in Rida's Approvals, from the command line.
	code, out, errText = run("", false, "apply", "shop-prod", "--reason", "Payments captured", "UPDATE cli_orders SET status = 'paid' WHERE status = 'pending'")
	if code != exitWaiting || !strings.Contains(out, "Review opened in Rida's Approvals") || count("pending") != "3" {
		t.Fatalf("apply prod %d:\n%s%s", code, out, errText)
	}
	reqs := svc.Requests()
	if len(reqs) != 1 || reqs[0].Agent != "cli" || reqs[0].AgentName != "Command line" || reqs[0].Reason != "Payments captured" || reqs[0].DiffRows != 3 {
		t.Fatalf("request %+v", reqs)
	}
	v, err := svc.Approve(ctx, reqs[0].ID)
	if err != nil || v.Status != RequestApproved || count("pending") != "0" {
		t.Fatalf("approve %+v %v", v, err)
	}
	// At a terminal, the person there approves it by typing the name.
	exec("UPDATE cli_orders SET status = 'pending' WHERE id <= 3")
	if code, out, _ := run("wrong\n", true, "apply", "shop-prod", "UPDATE cli_orders SET status = 'paid' WHERE id = 1"); code != exitWaiting || !strings.Contains(out, "Not committed") || count("pending") != "3" {
		t.Fatalf("wrong name %d:\n%s", code, out)
	}
	code, out, errText = run("shop-prod\n", true, "apply", "shop-prod", "UPDATE cli_orders SET status = 'paid' WHERE id = 1")
	if code != exitDone || !strings.Contains(out, "committed: UPDATE 1") || !strings.Contains(out, "Undo script:") || count("pending") != "2" {
		t.Fatalf("typed name %d:\n%s%s", code, out, errText)
	}
	// The write approved at the terminal is kept, so it can be undone from
	// its entry in History and the audit log.
	entries, _ := history.For(prod.ID)
	last := entries[len(entries)-1]
	if !last.Undoable || last.RunBy != cliRunBy+", approved at the terminal" || last.Policy != "production-default" {
		t.Fatalf("entry %+v", last)
	}
	undoSID, _, err := (&cliApp{conns: conns, secrets: secrets, mgr: mgr, recorder: rec, getenv: func(string) string { return "" }}).connect(ctx, "shop-prod", "")
	if err != nil {
		t.Fatal(err)
	}
	undo, err := (&QueryService{mgr: mgr, history: rec}).UndoReview(ctx, undoSID, last.ID)
	if err != nil || undo.Restore != 1 || undo.Table == "" {
		t.Fatalf("undo %+v %v", undo, err)
	}
	// A schema change on production waits for review in the app.
	if code, out, _ := run("", true, "apply", "shop-prod", "CREATE INDEX cli_orders_status ON cli_orders (status)"); code != exitWaiting || !strings.Contains(out, "hold") {
		t.Fatalf("schema %d:\n%s", code, out)
	}
	if reqs := svc.Requests(); len(reqs) != 2 || reqs[0].Kind != RequestSchema {
		t.Fatalf("schema request %+v", reqs[0])
	}
	// With the app closed, nothing runs and nothing waits.
	svc.ServiceShutdown()
	if code, out, _ := run("", false, "apply", "shop-prod", "UPDATE cli_orders SET status = 'paid' WHERE id = 2"); code != exitWaiting || !strings.Contains(out, "not running") || count("pending") != "2" {
		t.Fatalf("no app %d:\n%s", code, out)
	}

	// check runs the health checks.
	if code, out, errText := run("", false, "check", "shop-staging"); (code != exitDone && code != exitFailed) || !strings.Contains(out, "pass") {
		t.Fatalf("check %d:\n%s%s", code, out, errText)
	}

	// audit reads history, by whom.
	code, out, _ = run("", false, "audit", "shop-prod", "--by", "you", "--writes")
	if code != exitDone || strings.Count(out, "Approved · committed") != 2 || !strings.Contains(out, "You (command line)") {
		t.Fatalf("audit %d:\n%s", code, out)
	}
	if code, out, _ := run("", false, "audit", "--blocked"); code != exitDone || !strings.Contains(out, "shop-staging") || !strings.Contains(out, "DELETE FROM cli_orders") || strings.Contains(out, "UPDATE") {
		t.Fatalf("audit blocked %d:\n%s", code, out)
	}
	if code, out, _ := run("", false, "audit", "--by", "agents"); code != exitDone || strings.TrimSpace(out) != "" {
		t.Fatalf("audit agents %d:\n%s", code, out)
	}
}

func TestInstallCommand(t *testing.T) {
	if got := installCommand("darwin", "/Applications/Rida.app/Contents/MacOS/rida"); got != "sudo mkdir -p /usr/local/bin && sudo ln -sf '/Applications/Rida.app/Contents/MacOS/rida' /usr/local/bin/rida" {
		t.Fatal(got)
	}
	if got := installCommand("linux", "/opt/it's/rida"); got != `mkdir -p ~/.local/bin && ln -sf '/opt/it'\''s/rida' ~/.local/bin/rida` {
		t.Fatal(got)
	}
}

func TestSQLLine(t *testing.T) {
	if got := sqlLine("-- name: x\n-- param days int\n\nSELECT 1\nFROM t"); got != "SELECT 1" {
		t.Fatal(got)
	}
	if got := lowerFirst("Does not block"); got != "does not block" {
		t.Fatal(got)
	}
	if got := lowerFirst("MB free"); got != "MB free" {
		t.Fatal(got)
	}
}

// TestCLIURLs opens sessions from URLs by their scheme, with the engine's
// own password variable.
func TestCLIURLs(t *testing.T) {
	ctx := context.Background()
	mgr := core.NewManager(core.Options{SpoolDir: t.TempDir()})
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })
	a := &cliApp{mgr: mgr, getenv: func(string) string { return "" }}
	if _, _, err := a.connect(ctx, "oracle://localhost", ""); err == nil || !strings.Contains(err.Error(), "does not read oracle:// URLs") || !strings.Contains(err.Error(), "mysql://") {
		t.Errorf("unknown scheme: %v", err)
	}
	if os.Getenv("RIDA_TEST_MYSQL") != "1" {
		t.Skip("set RIDA_TEST_MYSQL=1 to open a mysql:// URL")
	}
	a.getenv = func(k string) string {
		if k == "MYSQL_PWD" {
			return "rida"
		}
		return ""
	}
	sid, c, err := a.connect(ctx, "mysql://rida@127.0.0.1/rida", "local")
	if err != nil {
		t.Fatal(err)
	}
	if c.Driver != "mysql" || c.Port != 3306 || sid == "" {
		t.Errorf("connection %+v", c)
	}
}

// TestCLISQLServerURL reads a sqlserver:// URL, whose database is a
// parameter.
func TestCLISQLServerURL(t *testing.T) {
	if os.Getenv("RIDA_TEST_MSSQL") != "1" {
		t.Skip("set RIDA_TEST_MSSQL=1 to open a sqlserver:// URL")
	}
	ctx := context.Background()
	mgr := core.NewManager(core.Options{SpoolDir: t.TempDir()})
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })
	a := &cliApp{mgr: mgr, getenv: func(k string) string {
		if k == "SQLCMDPASSWORD" {
			return "rida"
		}
		return ""
	}}
	sid, c, err := a.connect(ctx, "sqlserver://rida@127.0.0.1?database=rida", "local")
	if err != nil {
		t.Fatal(err)
	}
	if c.Driver != "sqlserver" || c.Port != 1433 || c.Database != "rida" || sid == "" {
		t.Errorf("connection %+v", c)
	}
}

// TestCLIWeaviateURL reads a weaviate:// URL, with the key from
// WEAVIATE_API_KEY, and runs a GraphQL query as a read.
func TestCLIWeaviateURL(t *testing.T) {
	if os.Getenv("RIDA_TEST_WEAVIATE") != "1" {
		t.Skip("set RIDA_TEST_WEAVIATE=1 to open a weaviate:// URL")
	}
	ctx := context.Background()
	mgr := core.NewManager(core.Options{SpoolDir: t.TempDir()})
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })
	a := &cliApp{mgr: mgr, getenv: func(k string) string {
		if k == "WEAVIATE_API_KEY" {
			return "rida"
		}
		return ""
	}}
	sid, c, err := a.connect(ctx, "weaviate://127.0.0.1:8080", "local")
	if err != nil {
		t.Fatal(err)
	}
	if c.Driver != "weaviate" || c.Port != 8080 || sid == "" {
		t.Errorf("connection %+v", c)
	}
}

// TestCLIMongoURL reads a mongodb:// URL whose user is defined in admin.
func TestCLIMongoURL(t *testing.T) {
	if os.Getenv("RIDA_TEST_MONGO") != "1" {
		t.Skip("set RIDA_TEST_MONGO=1 to open a mongodb:// URL")
	}
	ctx := context.Background()
	mgr := core.NewManager(core.Options{SpoolDir: t.TempDir()})
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })
	a := &cliApp{mgr: mgr, getenv: func(string) string { return "" }}
	sid, c, err := a.connect(ctx, "mongodb://root:Rida-dev-1@127.0.0.1/rida?authSource=admin", "local")
	if err != nil {
		t.Fatal(err)
	}
	if c.Driver != "mongodb" || c.Port != 27017 || c.Database != "rida" || sid == "" {
		t.Errorf("connection %+v", c)
	}
}

// TestCLIRedisURL reads a redis:// URL with an ACL user.
func TestCLIRedisURL(t *testing.T) {
	if os.Getenv("RIDA_TEST_REDIS") != "1" {
		t.Skip("set RIDA_TEST_REDIS=1 to open a redis:// URL")
	}
	ctx := context.Background()
	mgr := core.NewManager(core.Options{SpoolDir: t.TempDir()})
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })
	a := &cliApp{mgr: mgr, getenv: func(string) string { return "" }}
	sid, c, err := a.connect(ctx, "redis://rida:rida@127.0.0.1/0", "local")
	if err != nil {
		t.Fatal(err)
	}
	if c.Driver != "redis" || c.Port != 6379 || c.Database != "0" || sid == "" {
		t.Errorf("connection %+v", c)
	}
	if st := a.mgr.Classify(sid, "HSET a b c\nGET a"); len(st) != 2 || st[1].Kind != "read" {
		t.Errorf("classified %+v", st)
	}
}
