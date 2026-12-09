package main

import (
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/ai"
	"github.com/suberahq/rida/internal/store"
)

// TestAskKeepsChats keeps a chat, without its rows, and carries it on.
func TestAskKeepsChats(t *testing.T) {
	dir := t.TempDir()
	h, _ := store.NewHistory(dir, 100)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	r := newHistoryRecorder(h, func(store.HistoryEntry) {}, logger)
	r.track("s1", store.Connection{ID: "c1", Name: "shop", Environment: store.EnvLocal})
	aiFile, _ := store.NewAIFile(dir)
	_ = aiFile.Save(store.AISettings{Providers: []store.AIProvider{{ID: "l", Name: "Ollama", Kind: store.AIOllama, Model: "m"}}})
	model := &scripted{steps: []ai.Response{
		{Stop: ai.StopEnd, Message: ai.Message{Role: ai.RoleAssistant, Text: "There are 42."}},
		{Stop: ai.StopEnd, Message: ai.Message{Role: ai.RoleAssistant, Text: "Still 42."}},
	}}
	aiSvc := newAIService(aiFile, &store.MemorySecrets{})
	aiSvc.newClient = func(ai.Config) (ai.Client, error) { return model, nil }
	states := make(chan ChatState, 64)
	ask := newAskService(nil, aiSvc, r, func(c ChatState) { states <- c }, logger)
	ask.kept = store.NewChats(dir, store.MaxChats)
	wait := func() ChatState {
		t.Helper()
		for {
			select {
			case st := <-states:
				if !st.Busy && len(st.Items) > 1 && st.Items[len(st.Items)-1].Kind == ItemAssistant {
					return st
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the chat did not finish")
			}
		}
	}

	if list, _ := ask.Chats("s1"); len(list) != 0 {
		t.Fatalf("kept before asking: %+v", list)
	}
	chat, err := ask.Start("s1")
	if err != nil {
		t.Fatal(err)
	}
	if err := ask.Send(chat.ID, "How many   orders\nare there?", ""); err != nil {
		t.Fatal(err)
	}
	wait()
	// A step that read rows: they are shown, and not kept.
	v := "42"
	ask.mu.Lock()
	c := ask.chats[chat.ID]
	ask.mu.Unlock()
	ask.add(c, ChatItem{Kind: ItemStep, Tool: "run_readonly", SQL: "SELECT count(*) FROM orders", State: AskStepDone,
		Detail: "1 row · 3 ms", Columns: []string{"count"}, Rows: [][]*string{{&v}}})
	ask.keep(c)

	list, err := ask.Chats("s1")
	if err != nil || len(list) != 1 || list[0].Title != "How many orders are there?" || list[0].Provider != "Ollama" {
		t.Fatalf("kept %+v %v", list, err)
	}
	ask.End(chat.ID)
	st, err := ask.Open("s1", chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st.ID != chat.ID || len(st.Items) != 3 || st.Items[2].Rows != nil || st.Items[2].Columns[0] != "count" {
		t.Fatalf("reopened %+v", st)
	}
	if err := ask.Send(st.ID, "And now?", ""); err != nil {
		t.Fatal(err)
	}
	wait()
	msgs := model.got[len(model.got)-1].Messages
	if len(msgs) != 3 || msgs[0].Role != ai.RoleUser || msgs[1].Role != ai.RoleAssistant || msgs[2].Role != ai.RoleUser ||
		!strings.Contains(msgs[1].Text, "There are 42.") || !strings.Contains(msgs[1].Text, "SELECT count(*) FROM orders") ||
		!strings.HasSuffix(msgs[2].Text, "And now?") {
		t.Fatalf("carried on with %+v", msgs)
	}
	if list, _ := ask.Chats("s1"); len(list) != 1 {
		t.Errorf("one chat, kept again: %+v", list)
	}
	// Ended while it works, a chat goes on, and is kept when done.
	model.steps = append(model.steps, ai.Response{Stop: ai.StopEnd, Message: ai.Message{Role: ai.RoleAssistant, Text: "Done while away."}})
	model.mu.Lock()
	if err := ask.Send(st.ID, "Count again", ""); err != nil {
		t.Fatal(err)
	}
	if cur := ask.Current("s1"); cur == nil || cur.ID != st.ID || !cur.Busy {
		t.Fatalf("current while working: %+v", cur)
	}
	ask.End(st.ID)
	if cur := ask.Current("s1"); cur != nil {
		t.Errorf("current after the end: %+v", cur)
	}
	model.mu.Unlock()
	wait()
	kept, _ := ask.Open("s1", st.ID)
	if last := kept.Items[len(kept.Items)-1]; last.Text != "Done while away." {
		t.Errorf("kept after the end: %+v", last)
	}
	if cur := ask.Current("s1"); cur == nil || cur.ID != st.ID || cur.Busy {
		t.Errorf("current after opening: %+v", cur)
	}
	if err := ask.DeleteChat("s1", chat.ID); err != nil {
		t.Fatal(err)
	}
	if list, _ := ask.Chats("s1"); len(list) != 0 {
		t.Errorf("after delete: %+v", list)
	}
	if _, err := ask.Open("s1", "../../etc"); err == nil {
		t.Error("opened a path")
	}
}
