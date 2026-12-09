package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/ai"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

// notesMgr is a database with orders and customers, and a planner that
// refuses what names a missing column.
type notesMgr struct{ planned []string }

func (m *notesMgr) Objects(context.Context, string) ([]driver.Object, error) {
	return []driver.Object{
		{Schema: "public", Name: "orders", Kind: driver.KindTable},
		{Schema: "public", Name: "customers", Kind: driver.KindTable},
		{Schema: "public", Name: "order_totals", Kind: driver.KindView},
	}, nil
}

func (m *notesMgr) Structure(_ context.Context, _ string, o driver.Object) (driver.TableStructure, error) {
	switch o.Name {
	case "orders":
		return driver.TableStructure{Columns: []driver.StructColumn{
			{Name: "id", Type: "int8", NotNull: true, Keys: []string{"pk"}},
			{Name: "status", Type: "text", Choices: []string{"pending", "paid"}},
			{Name: "total", Type: "numeric"},
			{Name: "created_at", Type: "timestamptz"},
		}}, nil
	case "customers":
		return driver.TableStructure{Columns: []driver.StructColumn{{Name: "id", Type: "int8"}, {Name: "email", Type: "text"}}}, nil
	}
	return driver.TableStructure{}, errors.New("no such table")
}

func (m *notesMgr) QueryReadOnly(_ context.Context, _, sql string, _ []any, _ int, _ time.Duration) ([]driver.Column, [][]*string, bool, error) {
	m.planned = append(m.planned, sql)
	if strings.Contains(sql, "nope") {
		return nil, nil, false, errors.New(`column "nope" does not exist`)
	}
	return nil, nil, false, nil
}

func newNotesTest(t *testing.T, model *scripted) (*NotesService, *notesMgr, string) {
	t.Helper()
	dir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h, _ := store.NewHistory(dir, 100)
	r := newHistoryRecorder(h, func(store.HistoryEntry) {}, logger)
	r.track("s1", store.Connection{ID: "c1", Name: "shop", Environment: store.EnvStaging})
	aiFile, _ := store.NewAIFile(dir)
	_ = aiFile.Save(store.AISettings{Providers: []store.AIProvider{{ID: "l", Name: "Ollama", Kind: store.AIOllama, Model: "m"}}})
	aiSvc := newAIService(aiFile, &store.MemorySecrets{})
	aiSvc.newClient = func(ai.Config) (ai.Client, error) { return model, nil }
	mgr := &notesMgr{}
	saved := store.NewSavedQueries(dir+"/queries", "~/rida/queries", dir)
	s := &NotesService{
		mgr: mgr, history: r, notes: store.NewNotes(dir+"/notes", "~/rida/notes"), uses: store.NewTermUses(dir),
		saved: saved, ai: aiSvc, log: logger,
	}
	return s, mgr, dir
}

var revenue = store.Term{
	Name: "Paid revenue", Kind: store.TermMetric, Meaning: "Money received for paid orders.",
	SQL: "sum(orders.total) FILTER (WHERE orders.status = 'paid')", Aliases: []string{"revenue", "sales"}, TimeColumn: "orders.created_at",
}

func TestMatchTerms(t *testing.T) {
	terms := []store.Term{revenue, {Name: "Unpaid order", Aliases: []string{"open order"}}}
	for text, want := range map[string]string{
		"revenue by month":                 "Paid revenue",
		"Sales, last week?":                "Paid revenue",
		"presales by month":                "",
		"open orders older than a day":     "",
		"each open order older than a day": "Unpaid order",
		"paid revenue and an unpaid order": "Paid revenue,Unpaid order",
	} {
		if got := strings.Join(matchTerms(terms, text), ","); got != want {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
	}
	m := &notesMgr{}
	objs, _ := m.Objects(context.Background(), "")
	got := termTables(objs, revenue, store.Term{SQL: "public.customers.email IS NOT NULL AND orders.id > 0"})
	if len(got) != 2 || got[0].Name != "orders" || got[1].Name != "customers" {
		t.Errorf("tables %+v", got)
	}
}

func TestNotesService(t *testing.T) {
	s, _, _ := newNotesTest(t, &scripted{})
	if _, err := s.Get("unknown"); err == nil {
		t.Error("notes for an unsaved connection")
	}
	v, err := s.SaveTerm("s1", "", store.Term{Name: "Paid revenue", SQL: revenue.SQL, Draft: true})
	if err != nil || len(v.Terms) != 1 || v.Terms[0].Draft || v.File != "~/rida/notes/shop/notes.yaml" {
		t.Fatalf("save %+v %v", v, err)
	}
	if _, err := s.SaveTerm("s1", "", store.Term{Name: "paid revenue"}); err == nil {
		t.Error("a second term with the same name")
	}
	s.uses.Add("c1", time.Now(), []string{"Paid revenue"})
	v, err = s.SaveTerm("s1", "Paid revenue", revenue)
	if err != nil || len(v.Terms) != 1 || len(v.Terms[0].Aliases) != 2 {
		t.Fatalf("replace %+v %v", v, err)
	}
	next := revenue
	next.Name = "Revenue paid"
	if v, _ = s.SaveTerm("s1", "Paid revenue", next); len(v.Terms) != 1 || v.Terms[0].Name != "Revenue paid" || v.Asked["revenue paid"] != 1 {
		t.Fatalf("rename %+v", v)
	}

	// Saved queries that name the term, or use its SQL, count.
	q := s.saved.For("shop")
	q.Save(store.SavedQuery{Name: "Sales by week", SQL: "SELECT 1"}, "")
	q.Save(store.SavedQuery{Name: "Weekly", SQL: "SELECT SUM(orders.total)  FILTER (WHERE orders.status = 'paid') FROM orders"}, "")
	q.Save(store.SavedQuery{Name: "Customers", SQL: "SELECT 1"}, "")
	if v, _ = s.Get("s1"); v.Saved["revenue paid"] != 2 {
		t.Errorf("saved %v", v.Saved)
	}

	v, err = s.SaveTable("s1", "public.orders", store.TableNotes{Columns: map[string]store.ColumnNote{"total": {Note: "Tax included."}}})
	if err != nil || v.Tables["public.orders"].Columns["total"].Note != "Tax included." {
		t.Fatalf("table %+v %v", v, err)
	}
	if v, _ = s.DeleteTerm("s1", "revenue PAID"); len(v.Terms) != 0 {
		t.Errorf("delete %+v", v.Terms)
	}
}

func TestNotesDraft(t *testing.T) {
	model := &scripted{steps: []ai.Response{call("1", "save_notes", `{
		"columns": [
			{"table": "public.orders", "column": "total", "note": "Probably tax included."},
			{"table": "orders", "column": "status", "note": "pending until paid."},
			{"table": "nowhere", "column": "x", "note": "?"}
		],
		"terms": [
			{"name": "Revenue", "kind": "metric", "sql": "sum(orders.total)"},
			{"name": "Order count", "kind": "metric", "sql": "count(*)", "aliases": ["orders", "sales"]},
			{"name": "No SQL", "kind": "filter", "sql": ""}
		]}`)}}
	s, _, _ := newNotesTest(t, model)
	s.SaveTerm("s1", "", revenue)
	s.SaveTable("s1", "public.orders", store.TableNotes{Columns: map[string]store.ColumnNote{"total": {Note: "Tax included."}}})

	res, err := s.Draft(context.Background(), "s1", []string{"orders"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Columns != 1 || res.Terms != 1 {
		t.Fatalf("added %d columns, %d terms", res.Columns, res.Terms)
	}
	cols := res.Notes.Tables["public.orders"].Columns
	if cols["total"].Note != "Tax included." || cols["total"].Draft || !cols["status"].Draft {
		t.Errorf("columns %+v", cols)
	}
	oc, ok := res.Notes.Term("Order count")
	if !ok || !oc.Draft || len(oc.Aliases) != 1 || oc.Aliases[0] != "orders" {
		t.Errorf("drafted term %+v", oc)
	}
	sent := model.got[0].Messages[0].Text
	if !strings.Contains(sent, "status text one of: pending, paid") || !strings.Contains(sent, "Notes already written") || strings.Contains(sent, "customers") {
		t.Errorf("sent:\n%s", sent)
	}
}

func TestNotesTry(t *testing.T) {
	model := &scripted{steps: []ai.Response{
		call("1", "answer", `{"sql": "SELECT date_trunc('month', created_at), sum(total) FILTER (WHERE status = 'paid') FROM orders GROUP BY 1 ORDER BY 1",
			"explanation": "Matched revenue to Paid revenue.", "decision": "Orders use 2 currencies. Convert or split?",
			"options": [{"label": "Split by currency", "note": "Split by currency."}, {"label": "", "note": "x"}]}`),
		call("2", "answer", `{"sql": "SELECT nope FROM orders", "explanation": "x", "decision": "", "options": [{"label": "a", "note": "b"}]}`),
		call("3", "answer", `{"sql": "DELETE FROM orders", "explanation": "x"}`),
	}}
	s, mgr, _ := newNotesTest(t, model)
	s.SaveTerm("s1", "", store.Term{Name: "Paid revenue", SQL: "sum(1)"})
	s.SaveTerm("s1", "", store.Term{Name: "Customer", SQL: "customers.id IS NOT NULL", Aliases: []string{"buyer"}})

	// The term as edited is tried, not the saved one.
	res, err := s.Try(context.Background(), "s1", "Paid revenue", revenue, "revenue by month per buyer")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Checked || res.Decision == "" || len(res.Options) != 1 || !strings.HasPrefix(mgr.planned[0], "EXPLAIN SELECT") {
		t.Errorf("try %+v %v", res, mgr.planned)
	}
	sent := model.got[0].Messages[0].Text
	if !strings.Contains(sent, revenue.SQL) || strings.Contains(sent, "sum(1)") || !strings.Contains(sent, "customers (table)") || !strings.Contains(sent, "orders (table)") {
		t.Errorf("sent:\n%s", sent)
	}

	if res, _ = s.Try(context.Background(), "s1", "", revenue, "revenue"); res.Checked || !strings.Contains(res.CheckDetail, "nope") || len(res.Options) != 0 {
		t.Errorf("unplannable %+v", res)
	}
	before := len(mgr.planned)
	if res, _ = s.Try(context.Background(), "s1", "", revenue, "revenue"); res.Checked || res.CheckDetail == "" || len(mgr.planned) != before {
		t.Errorf("a write was planned %+v", res)
	}
	if _, err := s.Try(context.Background(), "s1", "", revenue, "  "); err == nil {
		t.Error("an empty question")
	}
}

// TestAskReadsNotes checks Ask Rida is given reviewed notes, not drafts,
// and shows and counts the terms a question uses.
func TestAskReadsNotes(t *testing.T) {
	model := &scripted{steps: []ai.Response{{Stop: ai.StopEnd, Message: ai.Message{Role: ai.RoleAssistant, Text: "ok"}}}}
	s, _, dir := newNotesTest(t, model)
	s.SaveTerm("s1", "", revenue)
	s.notes.Update("shop", func(n *store.Notes) error {
		n.Terms = append(n.Terms, store.Term{Name: "Refund rate", SQL: "avg(1)", Draft: true})
		n.Tables = map[string]store.TableNotes{"public.orders": {Columns: map[string]store.ColumnNote{
			"total": {Note: "Tax included."}, "status": {Note: "Guess.", Draft: true},
		}}}
		return nil
	})
	states := make(chan ChatState, 16)
	ask := newAskService(nil, s.ai, s.history, func(c ChatState) { states <- c }, s.log)
	ask.notes, ask.uses = s.notes, store.NewTermUses(dir)

	chat, err := ask.Start("s1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(chat.Context, "your notes") {
		t.Errorf("context %q", chat.Context)
	}
	if err := ask.Send(chat.ID, "Sales by month?", ""); err != nil {
		t.Fatal(err)
	}
	var final ChatState
	for final.ID == "" {
		select {
		case st := <-states:
			if !st.Busy && len(st.Items) > 2 {
				final = st
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the chat did not finish")
		}
	}
	if it := final.Items[1]; it.Tool != "terms" || it.Summary != "Paid revenue" {
		t.Errorf("step %+v", it)
	}
	sys := model.got[0].System
	if !strings.Contains(sys, revenue.SQL) || !strings.Contains(sys, "total: Tax included.") || strings.Contains(sys, "Refund rate") || strings.Contains(sys, "Guess.") {
		t.Errorf("system:\n%s", sys)
	}
	if c := ask.uses.Counts("c1", time.Now()); c["paid revenue"] != 1 {
		t.Errorf("uses %v", c)
	}
	if sent, _ := ask.LastSent(); !strings.Contains(fmtParts(sent.Parts), "Your semantic notes") {
		t.Errorf("parts %+v", sent.Parts)
	}
}

func fmtParts(p []SentPart) string {
	var b strings.Builder
	for _, x := range p {
		b.WriteString(x.Label + ";")
	}
	return b.String()
}
