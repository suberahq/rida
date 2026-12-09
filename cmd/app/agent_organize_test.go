package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/store"
)

// organizeFixture is an agent allowed to organize on one connection, and
// what it saves.
func organizeFixture(t *testing.T, tools store.AgentTools) (*agentTools, *store.SavedQueries, *store.Boards, *[]string) {
	t.Helper()
	dir := t.TempDir()
	conns, _ := store.NewConnections(dir)
	shop := store.Connection{ID: "c1", Name: "shop", Driver: "postgres", Environment: store.EnvStaging}
	other := store.Connection{ID: "c2", Name: "other", Driver: "postgres", Environment: store.EnvLocal}
	conns.Save(shop)
	conns.Save(other)
	agents := store.NewAgents(dir)
	if _, err := agents.Add(store.Agent{ID: "claude-code", Name: "Claude Code", Tools: tools, Connections: []string{"c1"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	saved := store.NewSavedQueries(filepath.Join(dir, "queries"), "queries", dir)
	boards := store.NewBoards(filepath.Join(dir, "boards"), "boards")
	var events []string
	svc := &AgentService{
		agents: agents, conns: conns, saved: saved, boards: boards,
		log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		emit: func(name string, data any) { events = append(events, name+" "+data.(string)) },
	}
	return &agentTools{svc: svc, agent: "claude-code"}, saved, boards, &events
}

func callTool(t *testing.T, tools *agentTools, name string, args map[string]any) (string, bool) {
	t.Helper()
	raw, _ := json.Marshal(args)
	res := tools.Call(context.Background(), name, raw)
	return res.Text, res.IsError
}

func TestAgentSavesQueriesAndBoards(t *testing.T) {
	tools, saved, boards, events := organizeFixture(t, store.AgentTools{Organize: true})
	names := []string{}
	for _, tool := range tools.Tools() {
		names = append(names, tool.Name)
	}
	for _, want := range []string{"list_saved_queries", "save_query", "create_board", "add_to_board"} {
		if !slices.Contains(names, want) {
			t.Fatalf("tools %v lack %s", names, want)
		}
	}

	text, isErr := callTool(t, tools, "save_query", map[string]any{
		"connection": "shop", "name": "Unpaid orders", "sql": "SELECT id FROM orders WHERE status = :status",
		"description": "Orders waiting for payment", "folder": "support",
	})
	if isErr || !strings.Contains(text, "support/unpaid-orders.sql") {
		t.Fatalf("save_query: %s", text)
	}
	q, err := saved.For("shop").Get("support/unpaid-orders.sql")
	if err != nil {
		t.Fatal(err)
	}
	if q.SQL != "SELECT id FROM orders WHERE status = :status" || !slices.Equal(q.Tags, []string{"claude-code"}) || q.Description != "Orders waiting for payment" {
		t.Fatalf("saved %+v", q)
	}

	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"connection": "shop", "name": "unpaid ORDERS", "sql": "SELECT 1"}, "exists"},
		{map[string]any{"connection": "shop", "name": "Wipe", "sql": "DELETE FROM orders"}, "only read"},
		{map[string]any{"connection": "shop", "name": "Two", "sql": "SELECT 1; SELECT 2"}, "one statement"},
		{map[string]any{"connection": "other", "name": "Elsewhere", "sql": "SELECT 1"}, "may not use"},
	} {
		if text, isErr := callTool(t, tools, "save_query", c.args); !isErr || !strings.Contains(text, c.want) {
			t.Errorf("save_query %v = %q, want an error saying %q", c.args, text, c.want)
		}
	}

	text, isErr = callTool(t, tools, "create_board", map[string]any{
		"connection": "shop", "name": "Payments", "refresh_minutes": 5,
		"tiles": []map[string]any{
			{"query": "Unpaid orders", "show": "number", "title": "Unpaid"},
			{"sql": "SELECT status, count(*) FROM orders GROUP BY 1", "title": "Orders by status", "show": "bars", "size": "large"},
		},
	})
	if isErr {
		t.Fatalf("create_board: %s", text)
	}
	b, err := boards.For("shop").Load("payments.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if b.RefreshMinutes != 5 || len(b.Tiles) != 2 || b.Tiles[0].Query != "support/unpaid-orders.sql" || b.Tiles[1].Query != "orders-by-status.sql" || b.Tiles[1].Size != store.SizeLarge {
		t.Fatalf("board %+v", b)
	}
	if _, err := saved.For("shop").Get("orders-by-status.sql"); err != nil {
		t.Fatalf("the tile's SQL was not saved: %v", err)
	}

	// A bad tile saves nothing, not even the SQL of the tiles before it.
	if text, isErr := callTool(t, tools, "add_to_board", map[string]any{
		"connection": "shop", "board": "Payments",
		"tiles": []map[string]any{{"sql": "SELECT 1", "title": "One"}, {"query": "No such query"}},
	}); !isErr || !strings.Contains(text, "Tile 2") {
		t.Fatalf("add_to_board with a missing query = %q", text)
	}
	if list, _ := saved.For("shop").List(); len(list.Queries) != 2 {
		t.Fatalf("a failed add saved queries: %d, want 2", len(list.Queries))
	}
	if b, _ := boards.For("shop").Load("payments.yaml"); len(b.Tiles) != 2 {
		t.Fatalf("a failed add changed the board: %d tiles", len(b.Tiles))
	}
	if text, isErr := callTool(t, tools, "add_to_board", map[string]any{
		"connection": "shop", "board": "payments.yaml", "tiles": []map[string]any{{"query": "orders-by-status", "show": "table"}},
	}); isErr {
		t.Fatalf("add_to_board: %s", text)
	}
	if b, _ := boards.For("shop").Load("payments.yaml"); len(b.Tiles) != 3 || b.Tiles[2].Show != store.ShowTable {
		t.Fatalf("after add_to_board: %+v", b.Tiles)
	}
	if text, isErr := callTool(t, tools, "create_board", map[string]any{
		"connection": "shop", "name": "payments", "tiles": []map[string]any{{"query": "Unpaid orders"}},
	}); !isErr || !strings.Contains(text, "already has a board") {
		t.Fatalf("a second board of the same name = %q", text)
	}

	text, _ = callTool(t, tools, "list_saved_queries", map[string]any{"connection": "shop"})
	for _, want := range []string{"Unpaid orders (support/unpaid-orders.sql): Orders waiting for payment [claude-code]", "Payments (payments.yaml)"} {
		if !strings.Contains(text, want) {
			t.Errorf("list_saved_queries lacks %q:\n%s", want, text)
		}
	}
	if len(*events) == 0 || (*events)[0] != EventSavedChanged+" shop" {
		t.Fatalf("events %v", *events)
	}
}

func TestOrganizeNeedsPermission(t *testing.T) {
	tools, saved, _, _ := organizeFixture(t, store.AgentTools{Read: true})
	for _, tool := range tools.Tools() {
		if tool.Name == "save_query" {
			t.Fatal("save_query is listed without permission")
		}
	}
	text, isErr := callTool(t, tools, "save_query", map[string]any{"connection": "shop", "name": "X", "sql": "SELECT 1"})
	if !isErr || !strings.Contains(text, "may not call save_query") {
		t.Fatalf("save_query without permission = %q", text)
	}
	if list, _ := saved.For("shop").List(); len(list.Queries) != 0 {
		t.Fatal("saved without permission")
	}
}
