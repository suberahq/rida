package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/mcp"
	"github.com/suberahq/rida/internal/policy"
	"github.com/suberahq/rida/internal/store"
)

// mcpClient speaks MCP to Rida's socket, as an agent's bridge does.
type mcpClient struct {
	t    *testing.T
	conn net.Conn
	r    *bufio.Reader
	id   int
}

func dialAgent(t *testing.T, socket, agent, token string) (*mcpClient, error) {
	t.Helper()
	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(mcp.Hello{Agent: agent, Token: token})
	conn.Write(append(b, '\n'))
	r := bufio.NewReader(conn)
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	var reply mcp.HelloReply
	json.Unmarshal([]byte(line), &reply)
	if !reply.OK {
		conn.Close()
		return nil, fmt.Errorf("%s", reply.Error)
	}
	t.Cleanup(func() { conn.Close() })
	return &mcpClient{t: t, conn: conn, r: r}, nil
}

func (c *mcpClient) rpc(method string, params any) map[string]any {
	c.t.Helper()
	c.id++
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": c.id, "method": method, "params": params})
	c.conn.Write(append(b, '\n'))
	c.conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	line, err := c.r.ReadString('\n')
	if err != nil {
		c.t.Fatalf("%s: %v", method, err)
	}
	var m map[string]any
	json.Unmarshal([]byte(line), &m)
	res, _ := m["result"].(map[string]any)
	if res == nil {
		c.t.Fatalf("%s: %s", method, line)
	}
	return res
}

// tool calls a tool and returns its text and whether it failed.
func (c *mcpClient) tool(name string, args map[string]any) (string, bool) {
	c.t.Helper()
	res := c.rpc("tools/call", map[string]any{"name": name, "arguments": args})
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	return text, res["isError"] == true
}

func TestAgentsEndToEnd(t *testing.T) {
	if os.Getenv("RIDA_TEST_PG") != "1" {
		t.Skip("set RIDA_TEST_PG=1 to test against PostgreSQL")
	}
	ctx := context.Background()
	// A socket's path must be short, so not under t.TempDir.
	sockDir, err := os.MkdirTemp("", "rida")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	dir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h, _ := store.NewHistory(dir, 100)
	rec := newHistoryRecorder(h, func(store.HistoryEntry) {}, logger)
	rec.commits, _ = store.NewCommits(dir, 10)
	conns, _ := store.NewConnections(dir)
	staging := store.Connection{ID: "c1", Name: "shop-staging", Driver: "postgres", Host: "localhost", Port: 5432, Database: "rida", User: "rida", Environment: store.EnvStaging, TLS: "off"}
	prod := store.Connection{ID: "c2", Name: "shop-prod", Driver: "postgres", Host: "localhost", Port: 5432, Database: "rida", User: "rida", Environment: store.EnvProduction, TLS: "off"}
	conns.Save(staging)
	conns.Save(prod)
	secrets := &store.MemorySecrets{}
	secrets.Set(staging.SecretKey(), "rida")
	secrets.Set(prod.SecretKey(), "rida")
	var policies *PolicyService
	mgr := core.NewManager(core.Options{SpoolDir: t.TempDir(), Policy: func(id string) (policy.Policy, bool) { return policies.forSession(id) }})
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })
	policies = &PolicyService{store: store.NewPolicies(filepath.Join(dir, "policies.yaml"), "policies.yaml"), conns: conns, history: rec, mgr: mgr, log: logger}
	aiFile, _ := store.NewAIFile(dir)
	_ = aiFile.Save(store.AISettings{Masked: []string{"agent_orders.email"}})
	svc := &AgentService{
		agents: store.NewAgents(dir), activity: store.NewAgentActivity(dir), approvals: store.NewApprovals(dir), conns: conns, secrets: secrets,
		mgr: mgr, history: rec, policies: policies, ai: newAIService(aiFile, secrets), undoDir: filepath.Join(dir, "undo"),
		log: logger, socket: MCPSocket(sockDir), command: "/Applications/Rida.app/Contents/MacOS/rida", masker: newMasker(),
	}
	if err := svc.listen(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.ServiceShutdown() })
	if fi, err := os.Stat(svc.socket); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode %v %v", fi.Mode(), err)
	}

	admin, err := mgr.Connect(ctx, "postgres", driver.ConnConfig{Host: "localhost", Port: 5432, Database: "rida", User: "rida", Password: "rida", TLS: driver.TLSOff})
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string) {
		t.Helper()
		if _, _, _, err := mgr.QueryReadOnly(ctx, admin.ID, "SELECT 1", nil, 1, 0); err != nil {
			t.Fatal(err)
		}
		g, err := mgr.Gate(ctx, admin.ID, sql, nil, nil)
		if err != nil || g.Blocked != "" {
			t.Fatal(err, g.Blocked)
		}
		if _, err := mgr.RunReviewed(ctx, admin.ID, sql, g.Approval, nil); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec("CREATE TABLE IF NOT EXISTS agent_orders (id int PRIMARY KEY, email text, status text)")
	t.Cleanup(func() { exec("DROP TABLE agent_orders") })
	exec("TRUNCATE agent_orders")
	exec("INSERT INTO agent_orders SELECT g, 'p' || g || '@example.com', CASE WHEN g <= 503 THEN 'failed' ELSE 'paid' END FROM generate_series(1, 510) g")
	count := func(status string) string {
		_, rows, _, err := mgr.QueryReadOnly(ctx, admin.ID, "SELECT count(*) FROM agent_orders WHERE status = '"+status+"'", nil, 1, 0)
		if err != nil {
			t.Fatal(err)
		}
		return *rows[0][0]
	}

	a, err := svc.Add("Claude Code")
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != "claude-code" || len(a.Connections) != 1 || a.Connections[0] != "c1" || !strings.Contains(a.Config, "RIDA_AGENT_TOKEN") {
		t.Fatalf("new agent %+v", a)
	}
	if _, err := dialAgent(t, svc.socket, "claude-code", "wrong"); err == nil {
		t.Fatal("a wrong token connected")
	}
	if _, err := dialAgent(t, svc.socket, "nobody", a.Token); err == nil || !strings.Contains(err.Error(), "Agents page") {
		t.Fatalf("unknown agent: %v", err)
	}

	c, err := dialAgent(t, svc.socket, "claude-code", a.Token)
	if err != nil {
		t.Fatal(err)
	}
	init := c.rpc("initialize", map[string]any{"protocolVersion": "2025-06-18"})
	if init["serverInfo"].(map[string]any)["name"] != "rida" {
		t.Fatalf("%v", init)
	}
	tools := c.rpc("tools/list", nil)["tools"].([]any)
	names := map[string]bool{}
	for _, x := range tools {
		names[x.(map[string]any)["name"].(string)] = true
	}
	if !names["propose_write"] || !names["run_readonly"] || names["propose_schema_change"] {
		t.Fatalf("tools %v", names)
	}

	if text, _ := c.tool("list_connections", nil); !strings.Contains(text, "shop-staging") || strings.Contains(text, "shop-prod") {
		t.Fatalf("connections: %s", text)
	}
	if _, failed := c.tool("list_tables", map[string]any{"connection": "shop-prod"}); !failed {
		t.Fatal("a connection it was not given worked")
	}
	text, failed := c.tool("run_readonly", map[string]any{"connection": "shop-staging", "sql": "SELECT id, email FROM agent_orders ORDER BY id LIMIT 2"})
	if failed || strings.Contains(text, "p1@example.com") || !strings.Contains(text, "2 rows") {
		t.Fatalf("read (email masked): %s", text)
	}
	if _, failed := c.tool("run_readonly", map[string]any{"connection": "shop-staging", "sql": "DELETE FROM agent_orders"}); !failed {
		t.Fatal("run_readonly ran a delete")
	}

	// A write waits for approval; the dry run changes nothing.
	text, failed = c.tool("propose_write", map[string]any{"connection": "shop-staging", "sql": "UPDATE agent_orders SET status = 'cancelled' WHERE status = 'failed'", "reason": "Payment failed long ago"})
	if failed {
		t.Fatal(text)
	}
	reqs := svc.Requests()
	if len(reqs) != 1 || reqs[0].Status != RequestWaiting || reqs[0].DiffRows != 503 || count("failed") != "503" {
		t.Fatalf("request %+v: %s", reqs, text)
	}
	req, _ := svc.Request(reqs[0].ID)
	if req.Diff == nil || len(req.Diff.Changes) != 503 || req.Gate.Approval != "" {
		t.Fatalf("diff of %d rows", len(req.Diff.Changes))
	}
	if text, _ := c.tool("request_status", map[string]any{"request_id": req.ID}); !strings.Contains(text, "Waiting") {
		t.Fatal(text)
	}
	done := make(chan string, 1)
	go func() {
		text, _ := c.tool("request_status", map[string]any{"request_id": req.ID, "wait_seconds": 30})
		done <- text
	}()
	time.Sleep(200 * time.Millisecond)
	v, err := svc.Approve(ctx, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	if v.Status != RequestApproved || count("cancelled") != "503" || v.UndoFile == "" || !strings.Contains(v.Outcome, "undo it with the script") {
		t.Fatalf("approved %+v", v)
	}
	// The audit log shows the write once, with who asked and who approved,
	// and the undo script since it is too large to undo from Rida.
	log, err := newAuditService(h, svc.approvals, svc).List(AuditFilter{Show: AuditAgents})
	if err != nil {
		t.Fatal(err)
	}
	var audited []AuditEntry
	for _, e := range log.Entries {
		if e.Request == req.ID {
			audited = append(audited, e)
		}
	}
	if len(audited) != 1 || audited[0].ID != v.Entry || audited[0].Outcome != "Approved · committed" || audited[0].ProposedBy == "" ||
		audited[0].ApprovedBy != "You, after the dry run" || audited[0].Rows != 503 || audited[0].Commit != "" || audited[0].UndoFile != v.UndoFile {
		t.Fatalf("audited %+v", audited)
	}
	if text := <-done; !strings.Contains(text, "Approved") || !strings.Contains(text, "UPDATE 503") {
		t.Fatalf("status: %s", text)
	}
	undo, _ := filepath.Glob(filepath.Join(dir, "undo", "*", "*.sql"))
	if len(undo) != 1 {
		t.Fatalf("undo scripts %v", undo)
	}
	if b, _ := os.ReadFile(undo[0]); strings.Count(string(b), "'failed'") != 503 {
		t.Fatalf("undo script:\n%s", b)
	}

	// A rejected write never runs.
	c.tool("propose_write", map[string]any{"connection": "shop-staging", "sql": "DELETE FROM agent_orders WHERE id = 510", "reason": "dupe"})
	rej := svc.Requests()[0]
	// The user asks why; a request_status that waits returns with the
	// question, and the agent's answer shows beside the request.
	asked := make(chan string, 1)
	go func() {
		text, _ := c.tool("request_status", map[string]any{"request_id": rej.ID, "wait_seconds": 30})
		asked <- text
	}()
	time.Sleep(200 * time.Millisecond)
	if _, err := svc.Ask(rej.ID, "Why is it a dupe?"); err != nil {
		t.Fatal(err)
	}
	select {
	case text := <-asked:
		if !strings.Contains(text, "Why is it a dupe?") || !strings.Contains(text, "reply_to_user") {
			t.Fatalf("asked: %s", text)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("request_status kept waiting after the question")
	}
	if text, failed := c.tool("reply_to_user", map[string]any{"request_id": rej.ID, "answer": "Order 510 repeats order 509."}); failed {
		t.Fatal(text)
	}
	if v, _ := svc.Request(rej.ID); v.Answer != "Order 510 repeats order 509." || v.Status != RequestWaiting {
		t.Fatalf("answer %+v", v)
	}
	if _, err := svc.Reject(rej.ID, "not a dupe"); err != nil {
		t.Fatal(err)
	}
	if text, _ := c.tool("request_status", map[string]any{"request_id": rej.ID}); !strings.Contains(text, "not a dupe") {
		t.Fatal(text)
	}
	// A write without WHERE is blocked by the staging policy.
	if text, failed := c.tool("propose_write", map[string]any{"connection": "shop-staging", "sql": "DELETE FROM agent_orders", "reason": "x"}); !failed || !strings.Contains(text, "never reached") {
		t.Fatalf("no where: %s", text)
	}

	// The inbox counts today's requests, and keeps them past a restart.
	in, err := svc.Inbox()
	if err != nil || in.Approved != 1 || in.Rejected != 1 || in.Waiting != 0 || len(in.Requests) != 2 {
		t.Fatalf("inbox %+v %v", in, err)
	}
	later := &AgentService{approvals: svc.approvals, log: logger}
	in, err = later.Inbox()
	if err != nil || in.Approved != 1 || in.Rejected != 1 || !in.Requests[0].Kept || in.Requests[0].Answer != "Order 510 repeats order 509." {
		t.Fatalf("kept inbox %+v %v", in, err)
	}

	ov, _ := svc.Overview()
	today := ov.Agents[0].Today
	if !ov.Serving || ov.Agents[0].Connected != true || today.Proposed != 2 || today.Approved != 1 || today.Rejected != 1 || today.Blocked != 1 || today.Reads != 1 {
		t.Fatalf("overview %+v", ov.Agents[0])
	}

	// Stopping all agents closes the bridge and refuses new ones.
	if err := svc.StopAll(); err != nil {
		t.Fatal(err)
	}
	c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.r.ReadString('\n'); err == nil {
		t.Fatal("the bridge stayed open")
	}
	if _, err := dialAgent(t, svc.socket, "claude-code", a.Token); err == nil || !strings.Contains(err.Error(), "paused") {
		t.Fatalf("paused: %v", err)
	}
}

func TestMCPSocket(t *testing.T) {
	if got := MCPSocket("/Users/ann/Library/Application Support/rida"); got != "/Users/ann/Library/Application Support/rida/mcp.sock" {
		t.Fatal(got)
	}
	long := "/" + strings.Repeat("x", 120)
	got := MCPSocket(long)
	if len(got) > maxSocketPath || got != MCPSocket(long) || !strings.HasPrefix(got, os.TempDir()) {
		t.Fatal(got)
	}
}

func TestAgentMasks(t *testing.T) {
	cols := []driver.Column{{Name: "id"}, {Name: "email"}, {Name: "name"}, {Name: "status"}}
	got := agentMasks(cols, []maskRule{{column: "status", mode: store.MaskStars}}, "customers")
	want := map[string]store.MaskMode{"status": store.MaskStars, "email": store.MaskFake, "name": store.MaskFake}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for _, r := range got {
		if want[r.column] != r.mode {
			t.Fatalf("%+v", got)
		}
	}
	// Without a table, a bare name is not known to be a person's.
	if got := agentMasks(cols, nil, ""); len(got) != 1 || got[0].column != "email" {
		t.Fatalf("%+v", got)
	}
}
