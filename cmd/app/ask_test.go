package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/ai"
	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

func TestReadOnlyPolicy(t *testing.T) {
	for _, ok := range []string{
		"SELECT 1", "  with x as (select 1) select * from x", "(SELECT 1) UNION (SELECT 2)",
		"EXPLAIN SELECT * FROM orders", "-- why\nSELECT now()", "/* a */ VALUES (1)", "SHOW work_mem",
	} {
		if err := readOnlyPolicy(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"DELETE FROM orders", "update orders set a = 1", "COMMIT", "SET ROLE admin", "DO $$ BEGIN END $$",
		"SELECT pg_terminate_backend(42)", "select PG_SLEEP (10)", "SELECT set_config('role', 'x', false)",
		"SELECT * FROM dblink('host=x', 'select 1') AS t(a int)", "SELECT lo_export(1, '/tmp/x')",
		"SELECT pg_advisory_lock(1)", "-- SELECT\nDELETE FROM orders",
	} {
		if err := readOnlyPolicy(bad); err == nil {
			t.Errorf("%q allowed", bad)
		}
	}
}

func TestPlannable(t *testing.T) {
	for _, ok := range []string{"UPDATE orders SET a = 1", "with x as (select 1) delete from t", "/* fix */ DELETE FROM t"} {
		if err := plannable(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"ANALYZE DELETE FROM orders", "analyze orders", "EXPLAIN ANALYZE SELECT 1", "ALTER TABLE t ADD c int",
		"SELECT pg_terminate_backend(pid) FROM pg_stat_activity",
	} {
		if err := plannable(bad); err == nil {
			t.Errorf("%q would be planned", bad)
		}
	}
}

func TestResultForModel(t *testing.T) {
	v := func(s string) *string { return &s }
	cols := []driver.Column{{Name: "id", Type: "int8"}, {Name: "email", Type: "text"}, {Name: "note", Type: "text"}}
	rows := [][]*string{{v("1"), v("a@x.io"), nil}, {v("2"), v("b@x.io"), v(strings.Repeat("z", 300))}}

	m := newMasker()
	got := resultForModel(cols, rows, true, true, []maskRule{{column: "public.customers.email", mode: store.MaskFake}}, m)
	if !strings.Contains(got, "2 rows (more not read)") || !regexp.MustCompile(`1 \| user_[0-9a-f]{4}@masked\.example \| NULL`).MatchString(got) ||
		strings.Contains(got, "a@x.io") || strings.Contains(got, strings.Repeat("z", 201)) {
		t.Errorf("shared:\n%s", got)
	}
	got = resultForModel(cols, rows, false, false, nil, m)
	if strings.Contains(got, "a@x.io") || !strings.Contains(got, "not shared") || !strings.Contains(got, "email text") {
		t.Errorf("not shared:\n%s", got)
	}
}

func TestPickProvider(t *testing.T) {
	cloud := store.AIProvider{ID: "c", Name: "Anthropic", Kind: store.AIAnthropic}
	local := store.AIProvider{ID: "l", Name: "Ollama", Kind: store.AIOllama}
	s := store.AISettings{Providers: []store.AIProvider{cloud, local}, AskProvider: "c"}
	if p, _ := pickProvider(s, false); p.ID != "c" {
		t.Errorf("staging picked %s", p.ID)
	}
	if p, _ := pickProvider(s, true); p.ID != "l" {
		t.Errorf("production picked %s", p.ID)
	}
	s.ProductionAnyProvider = true
	if p, _ := pickProvider(s, true); p.ID != "c" {
		t.Errorf("production, any allowed, picked %s", p.ID)
	}
	if _, err := pickProvider(store.AISettings{Providers: []store.AIProvider{cloud}}, true); err != ErrProductionLocalOnly {
		t.Errorf("production with only cloud: %v", err)
	}
	if _, err := pickProvider(store.AISettings{}, false); err != ErrNoProvider {
		t.Errorf("none: %v", err)
	}
}

// scripted is a model that answers from a script, and keeps what it was sent.
type scripted struct {
	mu    sync.Mutex
	steps []ai.Response
	got   []ai.Request
}

func (s *scripted) Chat(_ context.Context, req ai.Request) (ai.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got = append(s.got, req)
	r := s.steps[0]
	s.steps = s.steps[1:]
	return r, nil
}

func (s *scripted) Models(context.Context) ([]string, error) { return []string{"m"}, nil }

func call(id, name, input string) ai.Response {
	return ai.Response{Stop: ai.StopToolUse, Message: ai.Message{Role: ai.RoleAssistant, ToolCalls: []ai.ToolCall{{ID: id, Name: name, Input: json.RawMessage(input)}}}}
}

// TestAskEndToEnd runs a scripted model's task against PostgreSQL: it reads
// the schema and rows, is stopped from writing, and its proposal does not run.
func TestAskEndToEnd(t *testing.T) {
	if os.Getenv("RIDA_TEST_PG") != "1" {
		t.Skip("set RIDA_TEST_PG=1 to test against PostgreSQL")
	}
	ctx := context.Background()
	dir := t.TempDir()
	h, _ := store.NewHistory(dir, 100)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	r := newHistoryRecorder(h, func(store.HistoryEntry) {}, logger)
	ended := make(chan core.Progress, 16)
	mgr := core.NewManager(core.Options{SpoolDir: t.TempDir(), OnProgress: func(p core.Progress) {
		if p.State != core.StateRunning {
			ended <- p
		}
	}})
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })
	sess, err := mgr.Connect(ctx, "postgres", driver.ConnConfig{Host: "localhost", Port: 5432, Database: "rida", User: "rida", Password: "rida", Options: map[string]string{"sslmode": "disable"}})
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string) {
		t.Helper()
		if _, err := mgr.Run(sess.ID, sql); err != nil {
			t.Fatal(err)
		}
		if p := <-ended; p.State != core.StateDone {
			t.Fatalf("%s: %s", sql, p.Error)
		}
	}
	exec("CREATE TABLE ask_people (id int PRIMARY KEY, email text NOT NULL, n int)")
	t.Cleanup(func() { exec("DROP TABLE ask_people") })
	exec("INSERT INTO ask_people VALUES (1, 'ann@x.io', 5), (2, 'bo@x.io', 7)")
	r.track(sess.ID, store.Connection{ID: "c1", Name: "compose", Environment: store.EnvStaging})

	aiFile, _ := store.NewAIFile(dir)
	secrets := &store.MemorySecrets{}
	_ = aiFile.Save(store.AISettings{
		Providers: []store.AIProvider{{ID: "l", Name: "Ollama", Kind: store.AIOllama, Model: "m"}},
		Context:   store.AIContext{Keys: true}, Masked: []string{"ask_people.email"},
	})
	model := &scripted{steps: []ai.Response{
		call("1", "list_tables", `{}`),
		call("2", "describe", `{"tables":["ask_people"]}`),
		call("3", "run_readonly", `{"sql":"SELECT id, email, n FROM ask_people ORDER BY id","purpose":"everyone"}`),
		call("4", "run_readonly", `{"sql":"DELETE FROM ask_people","purpose":"clean up"}`),
		call("5", "propose_change", `{"sql":"UPDATE ask_people SET n = 0","summary":"Reset n."}`),
		{Stop: ai.StopEnd, Message: ai.Message{Role: ai.RoleAssistant, Text: "Two people; n can be reset."}},
	}}
	aiSvc := newAIService(aiFile, secrets)
	aiSvc.newClient = func(ai.Config) (ai.Client, error) { return model, nil }
	states := make(chan ChatState, 64)
	ask := newAskService(mgr, aiSvc, r, func(c ChatState) { states <- c }, logger)

	chat, err := ask.Start(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := ask.Send(chat.ID, "Who is in ask_people?", "public.ask_people"); err != nil {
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
	kinds := []string{}
	for _, it := range final.Items {
		kinds = append(kinds, string(it.Kind)+":"+string(it.State))
	}
	if strings.Join(kinds, ",") != "user:,step:done,step:done,step:done,step:failed,proposal:,assistant:" {
		t.Fatalf("items %v", kinds)
	}
	read := final.Items[3]
	if read.Detail[:6] != "2 rows" || len(read.Rows) != 2 || *read.Rows[0][1] != "ann@x.io" {
		t.Errorf("the user sees %+v", read)
	}
	if p := final.Items[5]; !p.Checked || p.SQL != "UPDATE ask_people SET n = 0" {
		t.Errorf("proposal %+v", p)
	}
	if !strings.Contains(final.Context, "ask_people") {
		t.Errorf("context %q", final.Context)
	}

	results := map[string]ai.ToolResult{}
	for _, req := range model.got {
		for _, m := range req.Messages {
			for _, tr := range m.ToolResults {
				results[tr.CallID] = tr
			}
		}
	}
	if !strings.Contains(results["1"].Content, "public.ask_people (table") {
		t.Errorf("list_tables: %s", results["1"].Content)
	}
	if !strings.Contains(results["2"].Content, "email text not null") || !strings.Contains(results["2"].Content, "primary key") {
		t.Errorf("describe: %s", results["2"].Content)
	}
	if c := results["3"].Content; !regexp.MustCompile(`1 \| user_[0-9a-f]{4}@masked\.example \| 5`).MatchString(c) || strings.Contains(c, "ann@x.io") {
		t.Errorf("rows the model saw: %s", c)
	}
	if !results["4"].IsError {
		t.Error("the DELETE was not refused")
	}
	if !strings.HasPrefix(model.got[0].Messages[0].Text, "(Open in Rida: public.ask_people)") {
		t.Errorf("first message %q", model.got[0].Messages[0].Text)
	}

	// Nothing changed, and the read is in history as Ask Rida's.
	_, rows, _, err := mgr.QueryReadOnly(ctx, sess.ID, "SELECT count(*) FROM ask_people WHERE n > 0", nil, 1, time.Second)
	if err != nil || *rows[0][0] != "2" {
		t.Errorf("rows after: %v %v", rows, err)
	}
	all, _ := h.For("c1")
	if len(all) == 0 || all[len(all)-1].RunBy != "Ask Rida" {
		t.Errorf("history %+v", all)
	}
	if sent, ok := ask.LastSent(); !ok || sent.RowValues != "Rows it read, masked columns replaced" || !strings.Contains(sent.Text, "[run_readonly result]") {
		t.Errorf("last sent %+v", sent)
	}

	// A mask can be checked on a real value before it is saved.
	sample, err := ask.SampleMask(ctx, sess.ID, "ask_people.email", store.MaskFake)
	if err != nil || sample.Column != "public.ask_people.email" || sample.Real == nil || *sample.Real != "ann@x.io" && *sample.Real != "bo@x.io" ||
		!strings.HasSuffix(sample.Masked, "@masked.example") {
		t.Errorf("sample %+v %v", sample, err)
	}
	if s, _ := ask.SampleMask(ctx, sess.ID, "public.ask_people.email", store.MaskStars); s.Masked != "****" {
		t.Errorf("stars %+v", s)
	}
	if _, err := ask.SampleMask(ctx, sess.ID, "ask_people.nope", store.MaskFake); err == nil {
		t.Error("a missing column gave no error")
	}
	if _, err := ask.SampleMask(ctx, sess.ID, "email", store.MaskFake); err == nil {
		t.Error("a bare column gave no error")
	}
}

func TestMasker(t *testing.T) {
	m, other := newMasker(), newMasker()
	a := m.Mask("m.tamm@example.com", "customers.email", "text", store.MaskFake)
	if a != m.Mask("m.tamm@example.com", "customers.email", "text", store.MaskFake) || !strings.HasSuffix(a, "@masked.example") {
		t.Errorf("fake email %q is not stable", a)
	}
	if a == other.Mask("m.tamm@example.com", "customers.email", "text", store.MaskFake) {
		t.Error("two runs gave the same fake")
	}
	if p := m.Mask("+372 5123 4567", "phone", "text", store.MaskFake); len(p) != len("+372 5123 4567") || p[:1] != "+" || p[4] != ' ' {
		t.Errorf("phone %q lost its shape", p)
	}
	if n := m.Mask("Mari Tamm", "customers.name", "text", store.MaskFake); !strings.HasPrefix(n, "name_") || strings.Contains(n, "Mari") {
		t.Errorf("name %q", n)
	}
	if m.Mask("x", "c", "text", store.MaskStars) != "****" || m.Mask("x", "c", "int8", store.MaskType) != "<int8>" {
		t.Error("stars or type")
	}
}

func TestSuggestMasks(t *testing.T) {
	objs := []driver.Object{{Name: "customers", Kind: driver.KindTable}, {Name: "products", Kind: driver.KindTable}, {Name: "v", Kind: driver.KindView}}
	cols := map[string][]driver.TableColumn{
		"customers": {{Name: "id"}, {Name: "email"}, {Name: "name"}, {Name: "phone_number"}, {Name: "created_at"}},
		"products":  {{Name: "name"}, {Name: "sku"}},
	}
	got := suggestMasks(context.Background(), objs, func(o driver.Object) ([]driver.TableColumn, error) { return cols[o.Name], nil }, []string{"customers.email"})
	names := []string{}
	for _, g := range got {
		names = append(names, g.Column)
	}
	if strings.Join(names, ",") != "customers.name,customers.phone_number" {
		t.Errorf("suggested %v", names)
	}
}

// TestAskSavedQueries has a scripted model read the saved queries and write
// one; it is a file only once the user saves it, and moving it later keeps
// the boards that show it.
func TestAskSavedQueries(t *testing.T) {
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
	_ = os.WriteFile(filepath.Join(queries, "compose", "series.sql"), []byte("-- name: Series\n-- param: n int = 3\nSELECT g FROM generate_series(1, :n) g"), 0o644)
	allSaved := store.NewSavedQueries(queries, "~/rida/queries", dir)
	allBoards := store.NewBoards(filepath.Join(dir, "boards"), "~/rida/boards")
	saved, boards := allSaved.For("compose"), allBoards.For("compose")

	aiFile, _ := store.NewAIFile(dir)
	_ = aiFile.Save(store.AISettings{
		Providers: []store.AIProvider{{ID: "l", Name: "Ollama", Kind: store.AIOllama, Model: "m"}},
		Context:   store.AIContext{RecentQueries: false},
	})
	model := &scripted{steps: []ai.Response{
		call("1", "list_saved_queries", `{}`),
		call("2", "propose_saved_query", `{"name":"Bad","sql":"SELECT nope FROM nowhere"}`),
		call("3", "propose_saved_query", `{"name":"Recent series","description":"Numbers up to n.","folder":"reports","sql":"SELECT g FROM generate_series(1, :n) g WHERE g > :min","params":[{"name":"n","type":"int","default":"10"},{"name":":min","type":"int"}]}`),
		call("4", "propose_saved_query", `{"name":"Series","sql":"SELECT 1","replace":"gone.sql"}`),
		{Stop: ai.StopEnd, Message: ai.Message{Role: ai.RoleAssistant, Text: "Saved query ready."}},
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
	if err := ask.Send(chat.ID, "Keep a query for recent numbers", ""); err != nil {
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
	// It sees names and parameters, but not SQL the user does not share.
	if c := results["1"].Content; !strings.Contains(c, "series.sql: Series") || !strings.Contains(c, ":n int = 3") || strings.Contains(c, "generate_series") {
		t.Errorf("list: %s", c)
	}
	if c := results["2"].Content; !strings.Contains(c, "Planning it failed") {
		t.Errorf("bad draft: %s", c)
	}
	if !results["4"].IsError {
		t.Error("replacing a missing query was not refused")
	}
	var draftAt int = -1
	for i, it := range final.Items {
		if it.Kind == ItemSavedQuery && it.Draft.Name == "Recent series" {
			draftAt = i
		}
	}
	if draftAt < 0 {
		t.Fatalf("no draft in %+v", final.Items)
	}
	d := final.Items[draftAt]
	if !d.Checked || d.Draft.Writes || len(d.Draft.Params) != 2 || d.Draft.Params[1].Name != "min" {
		t.Errorf("draft %+v %+v", d, d.Draft)
	}
	// Not a file until the user saves it.
	if list, _ := saved.List(); len(list.Queries) != 1 {
		t.Errorf("saved before the user chose: %d", len(list.Queries))
	}
	q, err := ask.SaveDraft(chat.ID, draftAt)
	if err != nil || q.Path != "reports/recent-series.sql" || q.Params[0].Default != "10" {
		t.Fatalf("saved %+v %v", q, err)
	}
	// Saving again writes over it rather than making a copy.
	if q2, err := ask.SaveDraft(chat.ID, draftAt); err != nil || q2.Path != q.Path {
		t.Errorf("again %+v %v", q2, err)
	}

	// Moving it to another folder keeps the boards that show it.
	if _, err := boards.Save(store.Board{Name: "B", Tiles: []store.BoardTile{{Query: q.Path}, {Query: "series.sql"}}}); err != nil {
		t.Fatal(err)
	}
	svc := &SavedService{s: allSaved, boards: allBoards, history: r}
	q.Folder = "kept"
	moved, err := svc.Save(q, q.Path, sess.ID)
	if err != nil || moved.Path != "kept/recent-series.sql" {
		t.Fatalf("moved %+v %v", moved, err)
	}
	b, _ := boards.Load("b.yaml")
	if b.Tiles[0].Query != "kept/recent-series.sql" || b.Tiles[1].Query != "series.sql" {
		t.Errorf("board tiles %+v", b.Tiles)
	}
}
