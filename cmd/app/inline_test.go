package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/suberahq/rida/internal/ai"
	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

func TestFencedSQL(t *testing.T) {
	if got := fencedSQL("Here:\n```sql\nSELECT 1;\n```\nDone."); got != "SELECT 1;" {
		t.Fatalf("%q", got)
	}
	if got := fencedSQL("no code"); got != "" {
		t.Fatalf("%q", got)
	}
}

// TestInlineOnPostgres has a scripted model write, fix and explain
// statements in the editor from the schema alone.
func TestInlineOnPostgres(t *testing.T) {
	if os.Getenv("RIDA_TEST_PG") != "1" {
		t.Skip("set RIDA_TEST_PG=1 to test against PostgreSQL")
	}
	ctx := context.Background()
	dir := t.TempDir()
	h, _ := store.NewHistory(dir, 100)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	r := newHistoryRecorder(h, func(store.HistoryEntry) {}, logger)
	mgr := core.NewManager(core.Options{SpoolDir: t.TempDir()})
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })
	sess, err := mgr.Connect(ctx, "postgres", driver.ConnConfig{Host: "localhost", Port: 5432, Database: "rida", User: "rida", Password: "rida", Options: map[string]string{"sslmode": "disable"}})
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string) {
		t.Helper()
		g, err := mgr.Gate(ctx, sess.ID, sql, nil, nil)
		if err != nil || g.Blocked != "" {
			t.Fatal(err, g.Blocked)
		}
		if _, err := mgr.RunReviewed(ctx, sess.ID, sql, g.Approval, nil); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec("CREATE TABLE IF NOT EXISTS inline_people (id int PRIMARY KEY, email text, n int)")
	t.Cleanup(func() { exec("DROP TABLE inline_people") })
	r.track(sess.ID, store.Connection{ID: "c1", Name: "compose", Environment: store.EnvStaging})

	aiFile, _ := store.NewAIFile(dir)
	_ = aiFile.Save(store.AISettings{Providers: []store.AIProvider{{ID: "l", Name: "Ollama", Kind: store.AIOllama, Model: "m"}}, Context: store.AIContext{RowsToCloud: true}})
	model := &scripted{}
	aiSvc := newAIService(aiFile, &store.MemorySecrets{})
	aiSvc.newClient = func(ai.Config) (ai.Client, error) { return model, nil }
	ask := newAskService(mgr, aiSvc, r, func(ChatState) {}, logger)
	text := func(s string) ai.Response {
		return ai.Response{Stop: ai.StopEnd, Message: ai.Message{Role: ai.RoleAssistant, Text: s}}
	}

	// Write: the model reads the schema, then suggests a statement.
	model.steps = []ai.Response{
		call("1", "list_tables", `{}`),
		call("2", "describe", `{"tables":["inline_people"]}`),
		call("3", "suggest_sql", `{"sql":"SELECT id, email\nFROM inline_people\nLIMIT 10","note":"The first ten people."}`),
	}
	got, err := ask.Inline(ctx, sess.ID, InlineRequest{Mode: InlineWrite, Prompt: "ten people"})
	if err != nil {
		t.Fatal(err)
	}
	if got.SQL != "SELECT id, email\nFROM inline_people\nLIMIT 10" || got.Note != "The first ten people." || !got.ReadOnly || got.Notes || got.Provider != "Ollama" {
		t.Fatalf("write %+v", got)
	}
	// It offered only the schema tools, and never row values.
	for _, tool := range model.got[0].Tools {
		if tool.Name == "run_readonly" {
			t.Fatal("the editor's helper may run queries")
		}
	}
	if !strings.Contains(model.got[0].Messages[0].Text, "ten people") {
		t.Fatalf("prompt %q", model.got[0].Messages[0].Text)
	}

	// Fix: the error goes to the model; a statement in its text is taken.
	model.steps, model.got = []ai.Response{text("Use email:\n```sql\nUPDATE inline_people SET n = 1 WHERE id = 2\n```")}, nil
	got, err = ask.Inline(ctx, sess.ID, InlineRequest{Mode: InlineFix, SQL: "UPDATE inline_people SET n = 1 WHERE idd = 2", Error: `column "idd" does not exist`})
	if err != nil || got.SQL != "UPDATE inline_people SET n = 1 WHERE id = 2" || got.ReadOnly {
		t.Fatalf("fix %+v %v", got, err)
	}
	if !strings.Contains(model.got[0].Messages[0].Text, `column "idd" does not exist`) {
		t.Fatalf("fix prompt %q", model.got[0].Messages[0].Text)
	}

	// Explain answers in words.
	model.steps = []ai.Response{text("It counts people.")}
	if got, err := ask.Inline(ctx, sess.ID, InlineRequest{Mode: InlineExplain, SQL: "SELECT count(*) FROM inline_people"}); err != nil || got.Note != "It counts people." || got.SQL != "" {
		t.Fatalf("explain %+v %v", got, err)
	}
	// A reply with no statement is not taken for one.
	model.steps = []ai.Response{text("I am not sure.")}
	if _, err := ask.Inline(ctx, sess.ID, InlineRequest{Mode: InlineWrite, Prompt: "something"}); !errors.Is(err, ErrNoSuggestion) {
		t.Fatalf("no statement: %v", err)
	}
	if _, err := ask.Inline(ctx, sess.ID, InlineRequest{Mode: InlineFix}); err == nil {
		t.Fatal("fix of nothing")
	}

	// A misspelt column is corrected from the schema, with no model.
	q := &QueryService{mgr: mgr, history: r}
	fix, err := q.DidYouMean(ctx, sess.ID, "SELECT id, emial FROM inline_people", `column "emial" does not exist`, "42703")
	if err != nil || fix == nil || fix.Right != "email" || fix.Table != "inline_people" || fix.SQL != "SELECT id, email FROM inline_people" {
		t.Fatalf("column %+v %v", fix, err)
	}
	fix, err = q.DidYouMean(ctx, sess.ID, "SELECT * FROM inline_peple", `relation "inline_peple" does not exist`, "42P01")
	if err != nil || fix == nil || fix.Right != "inline_people" || fix.Kind != "table" {
		t.Fatalf("table %+v %v", fix, err)
	}
	if fix, err := q.DidYouMean(ctx, sess.ID, "SELECT 1/0", "division by zero", "22012"); err != nil || fix != nil {
		t.Fatalf("other error %+v %v", fix, err)
	}
}
