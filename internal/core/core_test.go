package core

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/policy"
)

// fakeDriver interprets the SQL text as a script:
//
//	rows N   streams N rows of two columns
//	block    blocks until the context is cancelled
//	fail     fails at once
//	exec     returns no columns and the tag "UPDATE 3"
type fakeDriver struct{}

func init() { driver.Register(fakeDriver{}) }

func (fakeDriver) Name() string { return "fake" }
func (fakeDriver) Open(context.Context, driver.ConnConfig) (driver.Conn, error) {
	return &fakeConn{}, nil
}
func (fakeDriver) Capabilities() driver.Capabilities { return driver.Capabilities{ServerCancel: true} }
func (fakeDriver) Info() driver.Info                 { return driver.Info{Label: "Fake"} }
func (fakeDriver) Dialect() driver.Dialect           { return fakeDialect{} }

// fakeDialect turns SelectRows into a script for fakeConn.
type fakeDialect struct{}

func (fakeDialect) QuoteIdent(name string) string { return name }
func (fakeDialect) Placeholder(n int) string      { return fmt.Sprintf("$%d", n) }
func (fakeDialect) Cast(p, typ string) string     { return p + "::" + typ }
func (fakeDialect) SelectRows(sel driver.Select) (string, []any, error) {
	var args []any
	for _, f := range sel.Filters {
		if f.Op == "bad" {
			return "", nil, driver.ErrBadFilter
		}
		args = append(args, f.Value)
	}
	return fmt.Sprintf("rows %d %s.%s %v", sel.Limit, sel.Schema, sel.Name, sel.OrderBy), args, nil
}

type fakeConn struct{ closed bool }

func (c *fakeConn) ServerVersion() string       { return "fake 1" }
func (c *fakeConn) ProcessID() uint32           { return 1 }
func (c *fakeConn) IsClosed() bool              { return c.closed }
func (c *fakeConn) Close(context.Context) error { c.closed = true; return nil }
func (c *fakeConn) Objects(context.Context) ([]driver.Object, error) {
	return []driver.Object{{Schema: "public", Name: "orders", Kind: driver.KindTable, RowEstimate: 12}}, nil
}
func (c *fakeConn) Columns(context.Context, driver.Object) ([]driver.TableColumn, error) {
	return []driver.TableColumn{{Name: "id", Type: "int8", NotNull: true, PrimaryKey: true}}, nil
}
func (c *fakeConn) References(context.Context, driver.Object) ([]driver.Reference, error) {
	return []driver.Reference{{Schema: "public", Table: "items", Name: "items_order_fk", Columns: []string{"order_id"}, RefColumns: []string{"id"}}}, nil
}
func (c *fakeConn) Schema(_ context.Context, schema string) (driver.SchemaInfo, error) {
	return driver.SchemaInfo{Name: schema}, nil
}
func (c *fakeConn) Routine(_ context.Context, o driver.Object) (driver.RoutineInfo, error) {
	return driver.RoutineInfo{Returns: "numeric", Callable: o.Kind == driver.KindFunction}, nil
}
func (c *fakeConn) TryRoutine(_ context.Context, o driver.Object, args []*string, maxRows int) (driver.TryResult, error) {
	return driver.TryResult{Columns: []driver.Column{{Name: o.Name}}, Rows: [][]*string{args}, Truncated: maxRows < 1}, nil
}
func (c *fakeConn) Structure(_ context.Context, o driver.Object) (driver.TableStructure, error) {
	return driver.TableStructure{Columns: []driver.StructColumn{{Name: "id", Type: "bigint"}}}, nil
}
func (c *fakeConn) PlanStructure(_ context.Context, o driver.Object, ch []driver.ColumnChange) (driver.StructurePlan, error) {
	if len(ch) == 0 {
		return driver.StructurePlan{}, driver.ErrNoChanges
	}
	return driver.StructurePlan{Statements: []string{"ALTER TABLE " + o.Name + " ADD COLUMN " + ch[0].NewName + " text;"}}, nil
}
func (c *fakeConn) ApplyStructure(ctx context.Context, o driver.Object, ch []driver.ColumnChange, _ time.Duration) (driver.StructurePlan, error) {
	p, err := c.PlanStructure(ctx, o, ch)
	if err == nil && ch[0].NewName == "busy" {
		err = driver.ErrTableBusy
	}
	return p, err
}
func (c *fakeConn) CheckRows(_ context.Context, o driver.Object, ch []driver.RowChange) (driver.RowsPlan, error) {
	p := driver.RowsPlan{}
	for _, c := range ch {
		p.Statements = append(p.Statements, strings.ToUpper(string(c.Kind))+" "+o.Name+";")
		if c.Key["id"] == "bad" {
			p.Problems = append(p.Problems, driver.RowProblem{Message: "bad"})
		}
	}
	return p, nil
}
func (c *fakeConn) ApplyRows(ctx context.Context, o driver.Object, ch []driver.RowChange, _ time.Duration) (driver.RowsResult, error) {
	p, _ := c.CheckRows(ctx, o, ch)
	res := driver.RowsResult{Plan: p}
	switch {
	case len(p.Problems) > 0:
		return res, driver.ErrRowProblems
	case ch[0].Key["id"] == "stale":
		return res, &driver.RowError{Change: 0, Err: driver.ErrRowChanged}
	}
	return res, nil
}
func (c *fakeConn) ServerLog(_ context.Context, cur driver.LogCursor, maxBytes int64) (driver.LogChunk, error) {
	return driver.LogChunk{
		Lines: []driver.LogLine{{Level: "LOG", Message: fmt.Sprintf("read %d from %d", maxBytes, cur.Offset)}},
		Next:  driver.LogCursor{File: "log", Offset: cur.Offset + 1},
	}, nil
}
func (c *fakeConn) CountRows(_ context.Context, sels []driver.Select, max int64) ([]int64, error) {
	out := make([]int64, len(sels))
	for i := range sels {
		out[i] = max + 1
	}
	return out, nil
}
func (c *fakeConn) Definition(_ context.Context, o driver.Object) (string, error) {
	return "CREATE FUNCTION " + o.Name, nil
}
func (c *fakeConn) Query(ctx context.Context, sql string, args ...any) (driver.RowStream, error) {
	f := strings.Fields(sql)
	switch f[0] {
	case "rows":
		// One extra row per argument, so tests can see arguments arrive.
		n, _ := strconv.Atoi(f[1])
		n += len(args)
		return &fakeStream{ctx: ctx, n: n, cols: []driver.Column{{Name: "id", Type: "int"}, {Name: "v", Type: "text"}}}, nil
	case "block":
		<-ctx.Done()
		return nil, ctx.Err()
	case "fail":
		return nil, errors.New("syntax error")
	case "exec", "UPDATE":
		return &fakeStream{ctx: ctx, tag: "UPDATE 3"}, nil
	}
	return nil, fmt.Errorf("bad script %q", sql)
}

type fakeStream struct {
	ctx  context.Context
	cols []driver.Column
	n, i int
	row  [][]byte
	err  error
	tag  string
}

func (s *fakeStream) Columns() []driver.Column { return s.cols }
func (s *fakeStream) Next() bool {
	if s.err = s.ctx.Err(); s.err != nil || s.i >= s.n {
		return false
	}
	s.i++
	s.row = [][]byte{[]byte(strconv.Itoa(s.i)), nil}
	return true
}
func (s *fakeStream) Row() [][]byte { return s.row }
func (s *fakeStream) Err() error    { return s.err }
func (s *fakeStream) Result() driver.Result {
	if s.tag != "" {
		return driver.Result{Tag: s.tag, RowsAffected: 3}
	}
	return driver.Result{Tag: fmt.Sprintf("SELECT %d", s.i), RowsAffected: int64(s.i)}
}
func (s *fakeStream) Close() error { return nil }

// progressLog collects progress events and lets tests wait for an end state.
type progressLog struct {
	mu     sync.Mutex
	events []Progress
	ended  chan Progress
}

func newProgressLog() *progressLog { return &progressLog{ended: make(chan Progress, 16)} }

func (l *progressLog) add(p Progress) {
	l.mu.Lock()
	l.events = append(l.events, p)
	l.mu.Unlock()
	if p.State != StateRunning {
		l.ended <- p
	}
}

func (l *progressLog) wait(t *testing.T) Progress {
	t.Helper()
	select {
	case p := <-l.ended:
		return p
	case <-time.After(10 * time.Second):
		t.Fatal("query did not end")
		return Progress{}
	}
}

func newTestManager(t *testing.T) (*Manager, *progressLog, string) {
	t.Helper()
	log := newProgressLog()
	m := NewManager(Options{OnProgress: log.add, SpoolDir: t.TempDir()})
	info, err := m.Connect(context.Background(), "fake", driver.ConnConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Shutdown(context.Background()) })
	return m, log, info.ID
}

func TestRunStreamsRowsIntoWindows(t *testing.T) {
	m, log, sid := newTestManager(t)
	qid, err := m.Run(sid, "rows 5000")
	if err != nil {
		t.Fatal(err)
	}
	p := log.wait(t)
	if p.State != StateDone || p.Rows != 5000 || p.Tag != "SELECT 5000" {
		t.Fatalf("final progress = %+v", p)
	}
	if len(p.Columns) != 2 || p.Columns[0].Name != "id" {
		t.Fatalf("columns = %+v", p.Columns)
	}
	rows, err := m.Rows(qid, 4990, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 10 || *rows[0][0] != "4991" || rows[0][1] != nil {
		t.Fatalf("window = %d rows, first %v", len(rows), rows[0])
	}
	if err := m.CloseQuery(qid); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Rows(qid, 0, 1); !errors.Is(err, ErrNoQuery) {
		t.Fatalf("Rows after close: err = %v", err)
	}
}

func TestCancel(t *testing.T) {
	m, log, sid := newTestManager(t)
	qid, err := m.Run(sid, "block")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Run(sid, "rows 1"); !errors.Is(err, ErrBusy) {
		t.Fatalf("second Run: err = %v, want ErrBusy", err)
	}
	if err := m.Cancel(qid); err != nil {
		t.Fatal(err)
	}
	if p := log.wait(t); p.State != StateCancelled {
		t.Fatalf("state = %s, want cancelled", p.State)
	}
	// The session is free as soon as the final progress arrives.
	if _, err := m.Run(sid, "rows 1"); err != nil {
		t.Fatalf("Run after cancel: %v", err)
	}
	if p := log.wait(t); p.State != StateDone {
		t.Fatalf("state = %s, want done", p.State)
	}
}

func TestFailureAndStatementWithoutRows(t *testing.T) {
	m, log, sid := newTestManager(t)
	if _, err := m.Run(sid, "fail"); err != nil {
		t.Fatal(err)
	}
	if p := log.wait(t); p.State != StateFailed || p.Error != "syntax error" {
		t.Fatalf("progress = %+v", p)
	}
	if _, err := m.Run(sid, "exec"); err != nil {
		t.Fatal(err)
	}
	if p := log.wait(t); p.State != StateDone || p.Tag != "UPDATE 3" || len(p.Columns) != 0 {
		t.Fatalf("progress = %+v", p)
	}
}

func TestTruncatedAtSpoolLimit(t *testing.T) {
	log := newProgressLog()
	m := NewManager(Options{OnProgress: log.add, SpoolDir: t.TempDir(), MaxSpoolBytes: 4096})
	t.Cleanup(func() { m.Shutdown(context.Background()) })
	info, err := m.Connect(context.Background(), "fake", driver.ConnConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Run(info.ID, "rows 100000"); err != nil {
		t.Fatal(err)
	}
	p := log.wait(t)
	if p.State != StateDone || !p.Truncated || p.Rows == 0 || p.Rows >= 100000 {
		t.Fatalf("progress = %+v", p)
	}
}

func TestUnknownSessionAndQuery(t *testing.T) {
	m, _, _ := newTestManager(t)
	if _, err := m.Run("nope", "rows 1"); !errors.Is(err, ErrNoSession) {
		t.Fatalf("Run: err = %v", err)
	}
	if err := m.Cancel("nope"); !errors.Is(err, ErrNoQuery) {
		t.Fatalf("Cancel: err = %v", err)
	}
}

func TestObjects(t *testing.T) {
	m, log, sid := newTestManager(t)
	objs, err := m.Objects(context.Background(), sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 1 || objs[0].Name != "orders" || objs[0].RowEstimate != 12 {
		t.Fatalf("objects = %+v", objs)
	}

	// A running statement makes Objects fail fast instead of waiting.
	qid, err := m.Run(sid, "block")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Objects(context.Background(), sid); !errors.Is(err, ErrBusy) {
		t.Errorf("Objects while a query runs: err = %v, want ErrBusy", err)
	}
	if err := m.Cancel(qid); err != nil {
		t.Fatal(err)
	}
	log.wait(t)

	if err := m.Disconnect(context.Background(), sid); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Objects(context.Background(), sid); !errors.Is(err, ErrNoSession) {
		t.Errorf("Objects after Disconnect: err = %v, want ErrNoSession", err)
	}
}

func TestBrowse(t *testing.T) {
	m, log, sid := newTestManager(t)
	sel := driver.Select{Schema: "public", Name: "orders", OrderBy: []string{"id"}, Limit: 250}
	qid, err := m.Browse(sid, sel)
	if err != nil {
		t.Fatal(err)
	}
	if p := log.wait(t); p.QueryID != qid || p.State != StateDone || p.Rows != 250 {
		t.Fatalf("progress = %+v, want 250 rows from the dialect's statement", p)
	}
	// Filter values reach the connection as arguments.
	filtered := sel
	filtered.Filters = []driver.Filter{{Column: "a", Op: driver.OpEq, Value: "1"}, {Column: "b", Op: driver.OpGt, Value: "2"}}
	qid, err = m.Browse(sid, filtered)
	if err != nil {
		t.Fatal(err)
	}
	if p := log.wait(t); p.QueryID != qid || p.Rows != 252 {
		t.Fatalf("filtered progress = %+v, want 250 rows plus one per argument", p)
	}
	bad := sel
	bad.Filters = []driver.Filter{{Column: "a", Op: "bad"}}
	if _, err := m.Browse(sid, bad); !errors.Is(err, driver.ErrBadFilter) {
		t.Errorf("Browse(bad filter) = %v, want ErrBadFilter", err)
	}
	near := sel
	near.Near = &driver.Near{Text: "anything"}
	if _, err := m.Browse(sid, near); err == nil || !strings.Contains(err.Error(), "cannot search by meaning") {
		t.Errorf("Browse(near) = %v, want an error", err)
	}
	for _, limit := range []int{0, -1, MaxBrowseRows + 1} {
		if _, err := m.Browse(sid, driver.Select{Schema: "public", Name: "orders", Limit: limit}); err == nil {
			t.Errorf("Browse(limit %d) succeeded, want an error", limit)
		}
	}
	if _, err := m.Browse(sid, driver.Select{Schema: "public", Limit: 10}); err == nil {
		t.Error("Browse without a name succeeded, want an error")
	}
	if _, err := m.Browse("nope", sel); !errors.Is(err, ErrNoSession) {
		t.Errorf("Browse(unknown session) = %v, want ErrNoSession", err)
	}
}

func TestDefinition(t *testing.T) {
	m, log, sid := newTestManager(t)
	fn := driver.Object{Schema: "public", Name: "order_total", Kind: driver.KindFunction, Ref: "1"}
	def, err := m.Definition(context.Background(), sid, fn)
	if err != nil || def != "CREATE FUNCTION order_total" {
		t.Fatalf("Definition = %q, %v", def, err)
	}
	table := driver.Object{Schema: "public", Name: "orders", Kind: driver.KindTable}
	if _, err := m.Definition(context.Background(), sid, table); !errors.Is(err, driver.ErrNoDefinition) {
		t.Errorf("Definition(table) = %v, want ErrNoDefinition", err)
	}
	qid, err := m.Run(sid, "block")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Definition(context.Background(), sid, fn); !errors.Is(err, ErrBusy) {
		t.Errorf("Definition while a query runs = %v, want ErrBusy", err)
	}
	_ = m.Cancel(qid)
	log.wait(t)
}

func TestColumns(t *testing.T) {
	m, _, sid := newTestManager(t)
	table := driver.Object{Schema: "public", Name: "orders", Kind: driver.KindTable, Ref: "1"}
	cols, err := m.Columns(context.Background(), sid, table)
	if err != nil || len(cols) != 1 || !cols[0].PrimaryKey {
		t.Fatalf("Columns = %+v, %v", cols, err)
	}
	fn := driver.Object{Schema: "public", Name: "f", Kind: driver.KindFunction, Ref: "2"}
	if _, err := m.Columns(context.Background(), sid, fn); !errors.Is(err, driver.ErrNoColumns) {
		t.Errorf("Columns(function) = %v, want ErrNoColumns", err)
	}
}

func TestReferencesAndCounts(t *testing.T) {
	m, log, sid := newTestManager(t)
	ctx := context.Background()
	table := driver.Object{Schema: "public", Name: "orders", Kind: driver.KindTable, Ref: "1"}
	refs, err := m.References(ctx, sid, table)
	if err != nil || len(refs) != 1 || refs[0].Table != "items" {
		t.Fatalf("References = %+v, %v", refs, err)
	}
	sel := driver.Select{Schema: "public", Name: "items"}
	counts, err := m.CountRows(ctx, sid, []driver.Select{sel, sel}, 1000)
	if err != nil || len(counts) != 2 || counts[0] != 1001 {
		t.Fatalf("CountRows = %v, %v", counts, err)
	}
	for _, max := range []int64{0, MaxCount + 1} {
		if _, err := m.CountRows(ctx, sid, []driver.Select{sel}, max); err == nil {
			t.Errorf("CountRows(max %d) succeeded, want an error", max)
		}
	}
	if _, err := m.CountRows(ctx, sid, make([]driver.Select, MaxCounts+1), 10); err == nil {
		t.Error("CountRows with too many selects succeeded")
	}
	if _, err := m.CountRows(ctx, sid, []driver.Select{{}}, 10); err == nil {
		t.Error("CountRows without a table name succeeded")
	}
	qid, err := m.Run(sid, "block")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.CountRows(ctx, sid, []driver.Select{sel}, 10); !errors.Is(err, ErrBusy) {
		t.Errorf("CountRows while a query runs = %v, want ErrBusy", err)
	}
	if _, err := m.References(ctx, sid, table); !errors.Is(err, ErrBusy) {
		t.Errorf("References while a query runs = %v, want ErrBusy", err)
	}
	_ = m.Cancel(qid)
	log.wait(t)
}

func TestOnQueryEnd(t *testing.T) {
	ends := make(chan QueryEnd, 4)
	log := newProgressLog()
	m := NewManager(Options{OnProgress: log.add, OnQueryEnd: func(e QueryEnd) { ends <- e }, SpoolDir: t.TempDir()})
	info, err := m.Connect(context.Background(), "fake", driver.ConnConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Shutdown(context.Background()) })
	next := func() QueryEnd {
		t.Helper()
		select {
		case e := <-ends:
			return e
		case <-time.After(10 * time.Second):
			t.Fatal("no query end")
			return QueryEnd{}
		}
	}

	before := time.Now()
	qid, _ := m.Run(info.ID, "rows 7")
	log.wait(t)
	e := next()
	if e.SessionID != info.ID || e.SQL != "rows 7" || e.Progress.QueryID != qid || e.Progress.State != StateDone || e.Progress.Rows != 7 || e.Started.Before(before) {
		t.Fatalf("query end = %+v", e)
	}
	if _, err := m.Run(info.ID, "fail"); err != nil {
		t.Fatal(err)
	}
	log.wait(t)
	if e := next(); e.Progress.State != StateFailed || e.Progress.Error == "" {
		t.Fatalf("failed query end = %+v", e)
	}
	// Bound values reach the driver; the SQL is recorded as typed, without them.
	v := "secret"
	if _, err := m.RunParams(info.ID, "rows 2 :a :b :a", map[string]*string{"a": &v, "b": nil}, map[string]string{"b": "int"}); err != nil {
		t.Fatal(err)
	}
	log.wait(t)
	if e := next(); e.SQL != "rows 2 :a :b :a" || e.Progress.Rows != 4 {
		t.Fatalf("params query end = %+v", e)
	}
	if _, err := m.RunParams(info.ID, "rows 1 :missing", nil, nil); err == nil {
		t.Error("ran without a value for :missing")
	}

	// Rows read by browsing a table are not typed SQL and are not passed.
	if _, err := m.Browse(info.ID, driver.Select{Schema: "public", Name: "orders", Limit: 5}); err != nil {
		t.Fatal(err)
	}
	log.wait(t)
	select {
	case e := <-ends:
		t.Fatalf("Browse reached OnQueryEnd: %+v", e)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestServerLog(t *testing.T) {
	m, log, sid := newTestManager(t)
	chunk, err := m.ServerLog(context.Background(), sid, driver.LogCursor{File: "log", Offset: 7})
	if err != nil {
		t.Fatal(err)
	}
	if len(chunk.Lines) != 1 || chunk.Lines[0].Message != fmt.Sprintf("read %d from 7", MaxLogRead) || chunk.Next.Offset != 8 {
		t.Fatalf("chunk = %+v", chunk)
	}
	if _, err := m.ServerLog(context.Background(), sid, driver.LogCursor{Offset: -1}); err == nil {
		t.Error("negative offset accepted")
	}
	// While a query runs, the log waits.
	qid, _ := m.Run(sid, "block")
	if _, err := m.ServerLog(context.Background(), sid, driver.LogCursor{}); !errors.Is(err, ErrBusy) {
		t.Errorf("ServerLog during a query = %v, want ErrBusy", err)
	}
	m.Cancel(qid)
	log.wait(t)
}

func TestRoutineAndTry(t *testing.T) {
	m, log, sid := newTestManager(t)
	fn := driver.Object{Schema: "public", Name: "order_total", Kind: driver.KindFunction, Ref: "1"}
	info, err := m.Routine(context.Background(), sid, fn)
	if err != nil || info.Returns != "numeric" || !info.Callable {
		t.Fatalf("Routine = %+v, %v", info, err)
	}
	v := "7"
	res, err := m.TryRoutine(context.Background(), sid, fn, []*string{&v, nil})
	if err != nil || len(res.Rows) != 1 || *res.Rows[0][0] != "7" || res.Rows[0][1] != nil || res.Truncated {
		t.Fatalf("TryRoutine = %+v, %v", res, err)
	}
	table := driver.Object{Schema: "public", Name: "orders", Kind: driver.KindTable}
	if _, err := m.Routine(context.Background(), sid, table); err == nil {
		t.Error("Routine on a table succeeded")
	}
	if _, err := m.TryRoutine(context.Background(), sid, table, nil); err == nil {
		t.Error("TryRoutine on a table succeeded")
	}
	qid, _ := m.Run(sid, "block")
	if _, err := m.TryRoutine(context.Background(), sid, fn, nil); !errors.Is(err, ErrBusy) {
		t.Errorf("TryRoutine during a query = %v, want ErrBusy", err)
	}
	m.Cancel(qid)
	log.wait(t)
}

func TestApplyRowsRecords(t *testing.T) {
	ends := make(chan QueryEnd, 4)
	m := NewManager(Options{OnQueryEnd: func(e QueryEnd) { ends <- e }, SpoolDir: t.TempDir()})
	t.Cleanup(func() { m.Shutdown(context.Background()) })
	info, err := m.Connect(context.Background(), "fake", driver.ConnConfig{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	table := driver.Object{Schema: "public", Name: "orders", Kind: driver.KindTable, Ref: "1"}
	row := func(kind driver.RowChangeKind, id string) driver.RowChange {
		return driver.RowChange{Kind: kind, Key: map[string]string{"id": id}}
	}
	if _, err := m.ApplyRows(ctx, info.ID, table, []driver.RowChange{row(driver.RowDelete, "1"), row(driver.RowInsert, ""), row(driver.RowDelete, "2")}); err != nil {
		t.Fatal(err)
	}
	if e := <-ends; e.SQL != "DELETE orders;\nINSERT orders;\nDELETE orders;" || e.Progress.State != StateDone || e.Progress.Tag != "INSERT, DELETE 3" {
		t.Fatalf("applied = %+v", e)
	}
	if _, err := m.ApplyRows(ctx, info.ID, table, []driver.RowChange{row(driver.RowUpdate, "stale")}); !errors.Is(err, driver.ErrRowChanged) {
		t.Fatalf("stale = %v", err)
	}
	if e := <-ends; e.Progress.State != StateFailed || e.Progress.Error == "" {
		t.Fatalf("stale = %+v", e)
	}
	// Refused for problems, empty, or not a table: nothing ran, nothing is recorded.
	if _, err := m.ApplyRows(ctx, info.ID, table, []driver.RowChange{row(driver.RowUpdate, "bad")}); !errors.Is(err, driver.ErrRowProblems) {
		t.Fatalf("problems = %v", err)
	}
	if _, err := m.ApplyRows(ctx, info.ID, table, nil); err == nil {
		t.Error("committed no changes")
	}
	view := table
	view.Kind = driver.KindView
	if _, err := m.CheckRows(ctx, info.ID, view, []driver.RowChange{row(driver.RowDelete, "1")}); err == nil {
		t.Error("checked rows of a view")
	}
	select {
	case e := <-ends:
		t.Fatalf("unexpected record %+v", e)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestApplyStructureRecords(t *testing.T) {
	ends := make(chan QueryEnd, 4)
	m := NewManager(Options{OnQueryEnd: func(e QueryEnd) { ends <- e }, SpoolDir: t.TempDir()})
	t.Cleanup(func() { m.Shutdown(context.Background()) })
	info, err := m.Connect(context.Background(), "fake", driver.ConnConfig{})
	if err != nil {
		t.Fatal(err)
	}
	table := driver.Object{Schema: "public", Name: "orders", Kind: driver.KindTable, Ref: "1"}
	if _, err := m.ApplyStructure(context.Background(), info.ID, table, []driver.ColumnChange{{NewName: "notes"}}); err != nil {
		t.Fatal(err)
	}
	if e := <-ends; e.SQL != "ALTER TABLE orders ADD COLUMN notes text;" || e.Progress.State != StateDone || e.Progress.Tag != "ALTER TABLE" {
		t.Fatalf("applied = %+v", e)
	}
	if _, err := m.ApplyStructure(context.Background(), info.ID, table, []driver.ColumnChange{{NewName: "busy"}}); !errors.Is(err, driver.ErrTableBusy) {
		t.Fatalf("busy = %v", err)
	}
	if e := <-ends; e.Progress.State != StateFailed || e.Progress.Error == "" {
		t.Fatalf("busy = %+v", e)
	}
	// Nothing to change ran nothing, so nothing is recorded.
	if _, err := m.ApplyStructure(context.Background(), info.ID, table, nil); !errors.Is(err, driver.ErrNoChanges) {
		t.Fatalf("no changes = %v", err)
	}
	view := table
	view.Kind = driver.KindView
	if _, err := m.ApplyStructure(context.Background(), info.ID, view, []driver.ColumnChange{{NewName: "x"}}); err == nil {
		t.Error("changed a view's structure")
	}
	select {
	case e := <-ends:
		t.Fatalf("unexpected record %+v", e)
	case <-time.After(50 * time.Millisecond):
	}
}

// TestWritesWithoutTransactions holds a write to a policy on an engine
// without transactions, as the fake driver is: nothing can be tried
// first, and a limit that needs a rollback refuses the write.
func TestWritesWithoutTransactions(t *testing.T) {
	pol := policy.Policy{Name: "prod", You: policy.YouPreview, AI: policy.AIApprove, Schema: policy.SchemaApproval}
	log := newProgressLog()
	m := NewManager(Options{OnProgress: log.add, SpoolDir: t.TempDir(), Policy: func(string) (policy.Policy, bool) { return pol, true }})
	t.Cleanup(func() { m.Shutdown(context.Background()) })
	ctx := context.Background()
	info, err := m.Connect(ctx, "fake", driver.ConnConfig{})
	if err != nil {
		t.Fatal(err)
	}
	sql := "UPDATE t SET a = 1 WHERE id = 1"
	if _, err := m.Run(info.ID, sql); !errors.Is(err, ErrNeedsApproval) {
		t.Fatalf("ran without approval: %v", err)
	}
	g, err := m.Gate(ctx, info.ID, sql, nil, nil)
	if err != nil || g.DryRun || !strings.Contains(g.NoDryRun, "Fake has no transactions") || g.Approval == "" {
		t.Fatalf("gate %+v %v", g, err)
	}
	if _, err := m.RunApproved(info.ID, sql, nil, nil, g.Approval); err != nil {
		t.Fatal(err)
	}
	if p := log.wait(t); p.State != StateDone || p.Tag != "UPDATE 3" {
		t.Fatalf("approved write: %+v", p)
	}

	// A row limit needs a rollback the engine cannot make.
	pol.MaxRows = 10
	g, err = m.Gate(ctx, info.ID, sql, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.RunApproved(info.ID, sql, nil, nil, g.Approval); err != nil {
		t.Fatal(err)
	}
	if p := log.wait(t); p.State != StateFailed || !strings.Contains(p.Error, "Fake cannot undo a write") {
		t.Fatalf("limited write: %+v", p)
	}
}
