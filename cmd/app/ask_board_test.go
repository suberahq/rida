package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/ai"
	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

func TestAskProposesBoard(t *testing.T) {
	if os.Getenv("RIDA_TEST_PG") != "1" {
		t.Skip("set RIDA_TEST_PG=1 to test against PostgreSQL")
	}
	ctx := context.Background()
	dir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	r := newHistoryRecorder(nil, func(store.HistoryEntry) {}, logger)
	mgr := core.NewManager(core.Options{SpoolDir: t.TempDir()})
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })
	sess, err := mgr.Connect(ctx, "postgres", driver.ConnConfig{Host: "localhost", Port: 5432, Database: "rida", User: "rida", Password: "rida", Options: map[string]string{"sslmode": "disable"}})
	if err != nil {
		t.Fatal(err)
	}
	r.track(sess.ID, store.Connection{Name: "compose"})
	queries := filepath.Join(dir, "queries")
	_ = os.MkdirAll(filepath.Join(queries, "compose"), 0o755)
	_ = os.WriteFile(filepath.Join(queries, "compose", "series.sql"), []byte("-- name: Series\nSELECT g FROM generate_series(1, 3) g"), 0o644)
	allSaved := store.NewSavedQueries(queries, "~/rida/queries", dir)
	allBoards := store.NewBoards(filepath.Join(dir, "boards"), "~/rida/boards")

	aiFile, _ := store.NewAIFile(dir)
	_ = aiFile.Save(store.AISettings{Providers: []store.AIProvider{{ID: "l", Name: "Ollama", Kind: store.AIOllama, Model: "m"}}})
	model := &scripted{steps: []ai.Response{
		call("1", "propose_board", `{"name":"Writes","tiles":[{"title":"Wipe","sql":"DELETE FROM nowhere"}]}`),
		call("2", "propose_board", `{"name":"Broken","tiles":[{"title":"Nope","sql":"SELECT nope FROM nowhere"}]}`),
		call("3", "propose_board", `{"name":"Health","description":"What to watch.","refresh_minutes":5,"tiles":[`+
			`{"title":"Sessions","sql":"SELECT count(*) FROM pg_stat_activity","show":"number"},`+
			`{"title":"Series","query":"series.sql","show":"bars","size":"large"}]}`),
		{Stop: ai.StopEnd, Message: ai.Message{Role: ai.RoleAssistant, Text: "Board ready."}},
	}}
	aiSvc := newAIService(aiFile, &store.MemorySecrets{})
	aiSvc.newClient = func(ai.Config) (ai.Client, error) { return model, nil }
	states := make(chan ChatState, 64)
	ask := newAskService(mgr, aiSvc, r, func(c ChatState) { states <- c }, logger)
	ask.saved, ask.boards = allSaved, allBoards

	chat, err := ask.Start(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := ask.Send(chat.ID, "What should I keep an eye on?", ""); err != nil {
		t.Fatal(err)
	}
	var final ChatState
	for final.ID == "" {
		select {
		case st := <-states:
			if !st.Busy && len(st.Items) > 1 {
				final = st
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the chat did not finish")
		}
	}
	results := map[string]ai.ToolResult{}
	for _, req := range model.got {
		for _, m := range req.Messages {
			for _, tr := range m.ToolResults {
				results[tr.CallID] = tr
			}
		}
	}
	if !results["1"].IsError || !strings.Contains(results["1"].Content, "only reads") {
		t.Errorf("a board that writes: %+v", results["1"])
	}
	if c := results["2"].Content; !strings.Contains(c, "cannot be created") {
		t.Errorf("a board that does not plan: %s", c)
	}
	broken, at := -1, -1
	for i, it := range final.Items {
		if it.Kind == ItemBoard && it.Board.Name == "Broken" {
			broken = i
		}
		if it.Kind == ItemBoard && it.Board.Name == "Health" {
			at = i
		}
	}
	if broken < 0 || at < 0 {
		t.Fatalf("boards missing in %+v", final.Items)
	}
	if _, err := ask.CreateBoard(chat.ID, broken); err == nil {
		t.Error("created a board whose tile did not plan")
	}
	d := final.Items[at].Board
	if d.Tiles[0].Query != "" || !d.Tiles[0].Checked || d.Tiles[1].Query != "series.sql" || d.Folder != "Health" {
		t.Fatalf("draft %+v", d)
	}
	// Nothing is a file until the user creates it.
	if list, _ := allBoards.For("compose").List(); len(list) != 0 {
		t.Fatalf("boards before the user chose: %v", list)
	}
	b, err := ask.CreateBoard(chat.ID, at)
	if err != nil {
		t.Fatal(err)
	}
	if b.Path != "health.yaml" || b.RefreshMinutes != 5 || len(b.Tiles) != 2 || b.Tiles[1].Query != "series.sql" || b.Tiles[1].Size != store.SizeLarge {
		t.Fatalf("board %+v", b)
	}
	q, err := allSaved.For("compose").Get(b.Tiles[0].Query)
	if err != nil || q.SQL != "SELECT count(*) FROM pg_stat_activity" || q.Name != "Sessions" || !strings.HasPrefix(q.Path, "Health/") {
		t.Fatalf("tile query %+v %v", q, err)
	}
	// Creating again gives the same board, not a copy.
	if again, err := ask.CreateBoard(chat.ID, at); err != nil || again.Path != b.Path {
		t.Errorf("again %+v %v", again, err)
	}
	if list, _ := allSaved.For("compose").List(); len(list.Queries) != 2 {
		t.Errorf("queries after creating twice: %d", len(list.Queries))
	}
}
