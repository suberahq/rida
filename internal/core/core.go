// Package core owns sessions and query execution. It talks to databases only
// through the driver package and knows nothing about the UI: progress is
// reported through a callback that the entry point wires to UI events.
package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/policy"
)

// State is the lifecycle of a query.
type State string

const (
	StateRunning   State = "running"
	StateDone      State = "done"
	StateFailed    State = "failed"
	StateCancelled State = "cancelled"
)

// Progress reports a query's state. It is emitted when columns become known,
// when rows arrive (throttled) and when the query ends.
type Progress struct {
	QueryID string          `json:"queryId"`
	State   State           `json:"state"`
	Columns []driver.Column `json:"columns"`
	// Rows is the number of rows that can be read with Rows.
	Rows int64 `json:"rows"`
	// Truncated is true when the result hit the spool limit and the rest of
	// the rows were not read.
	Truncated bool   `json:"truncated"`
	Tag       string `json:"tag"`
	Error     string `json:"error"`
	// Code is the engine's code for the error, such as PostgreSQL's
	// SQLSTATE "42501" for a missing privilege; empty when it has none.
	Code string `json:"code"`
	// Position is where in the statement the error is, as a 1-based
	// character offset; 0 when the engine did not say.
	Position int `json:"position"`
	// Lost is set when the failure left the session without a connection,
	// so the next statement, or Reconnect, opens a new one.
	Lost      bool    `json:"lost"`
	ElapsedMs float64 `json:"elapsedMs"`
}

// QueryEnd is a statement started with Run or RunParams, once it has ended.
// It carries the SQL as typed, with :name parameters and never their values.
type QueryEnd struct {
	SessionID string
	SQL       string
	Started   time.Time
	Progress  Progress
	// Object and Applied are set for a commit of row changes that saved:
	// the table, and the changes as the database kept them.
	Object  driver.Object
	Applied []driver.RowChange
	// BlockedBy is the policy that stopped the statement, when one did.
	BlockedBy string
}

// SessionInfo describes an open session.
type SessionInfo struct {
	ID            string              `json:"id"`
	Driver        string              `json:"driver"`
	ServerVersion string              `json:"serverVersion"`
	ProcessID     uint32              `json:"processId"`
	Capabilities  driver.Capabilities `json:"capabilities"`
	// User is the role the session logs in as; empty for the engine's
	// default.
	User string `json:"user"`
}

// Options configures a Manager.
type Options struct {
	// OnProgress receives query progress. It must not block.
	OnProgress func(Progress)
	// OnQueryEnd receives each statement started with Run once it has
	// ended, for query history. Rows read by Browse and catalog reads are
	// not passed. It runs on the query's goroutine and should be quick.
	OnQueryEnd func(QueryEnd)
	// SpoolDir holds temporary result files; empty means the OS temp dir.
	SpoolDir string
	// MaxSpoolBytes caps the disk used by one result. Zero means 2 GiB.
	MaxSpoolBytes int64
	// ProgressInterval throttles progress while rows stream in. Zero means 100ms.
	ProgressInterval time.Duration
	Logger           *slog.Logger
	// Policy is the policy of a session's connection, read before each
	// statement; ok is false when none applies. Nil means none ever does.
	Policy func(sessionID string) (p policy.Policy, ok bool)
}

var (
	ErrNoSession = errors.New("no such session")
	ErrNoQuery   = errors.New("no such query")
	ErrBusy      = errors.New("a query is already running in this session")
)

// Manager holds sessions and their queries.
type Manager struct {
	opts Options
	log  *slog.Logger

	mu       sync.Mutex
	sessions map[string]*session
	queries  map[string]*query

	pol policies
}

func NewManager(opts Options) *Manager {
	if opts.MaxSpoolBytes == 0 {
		opts.MaxSpoolBytes = 2 << 30
	}
	if opts.ProgressInterval == 0 {
		opts.ProgressInterval = 100 * time.Millisecond
	}
	if opts.OnProgress == nil {
		opts.OnProgress = func(Progress) {}
	}
	if opts.OnQueryEnd == nil {
		opts.OnQueryEnd = func(QueryEnd) {}
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Manager{opts: opts, log: log, sessions: map[string]*session{}, queries: map[string]*query{}}
}

type session struct {
	id  string
	drv driver.Driver
	cfg driver.ConnConfig // kept in memory only, to reopen a lost connection

	mu      sync.Mutex // held while a statement runs
	conn    driver.Conn
	running *query

	// monitor is a second connection for the activity monitor, opened on
	// first use, so it works while conn runs a statement. monClosed is set
	// once the session is closed, so that none is opened after.
	monMu     sync.Mutex
	monitor   driver.ActivityConn
	monClosed bool

	// readOnly is the connection made read-only for the policy, or nil.
	readOnly driver.Conn
}

// Connect opens a session. The connection is opened now so that bad
// credentials fail here rather than on the first query. The session owns
// cfg.Tunnel, and closes it when it fails to open or is disconnected.
func (m *Manager) Connect(ctx context.Context, driverName string, cfg driver.ConnConfig) (SessionInfo, error) {
	drv, err := driver.Lookup(driverName)
	if err != nil {
		return SessionInfo{}, err
	}
	conn, err := drv.Open(ctx, cfg)
	if err != nil {
		if cfg.Tunnel != nil {
			_ = cfg.Tunnel.Close()
		}
		return SessionInfo{}, err
	}
	s := &session{id: newID(), drv: drv, cfg: cfg, conn: conn}
	m.mu.Lock()
	m.sessions[s.id] = s
	m.mu.Unlock()
	m.log.Info("session opened", "session", s.id, "driver", driverName)
	return SessionInfo{
		ID:            s.id,
		Driver:        driverName,
		ServerVersion: conn.ServerVersion(),
		ProcessID:     conn.ProcessID(),
		Capabilities:  drv.Capabilities(),
		User:          cfg.User,
	}, nil
}

// ConnConfig is what the session connected with, password included, and
// its driver's name, for running the engine's own tools such as pg_dump
// against the same database. Keep the password out of arguments and logs.
func (m *Manager) ConnConfig(sessionID string) (string, driver.ConnConfig, error) {
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if !ok {
		return "", driver.ConnConfig{}, ErrNoSession
	}
	return s.drv.Name(), s.cfg, nil
}

// Disconnect cancels the session's running query and closes it.
func (m *Manager) Disconnect(ctx context.Context, sessionID string) error {
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	delete(m.sessions, sessionID)
	m.mu.Unlock()
	if !ok {
		return ErrNoSession
	}
	m.forgetPolicy(sessionID)
	m.mu.Lock()
	if q := s.running; q != nil {
		q.cancel()
	}
	m.mu.Unlock()
	s.monMu.Lock()
	s.monClosed = true
	if s.monitor != nil {
		_ = s.monitor.Close(ctx)
		s.monitor = nil
	}
	s.monMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	var err error
	if s.conn != nil {
		err = s.conn.Close(ctx)
		s.conn = nil
	}
	if s.cfg.Tunnel != nil {
		_ = s.cfg.Tunnel.Close()
	}
	return err
}

type query struct {
	id      string
	session *session
	cancel  context.CancelFunc
	started time.Time
	typed   string
	// guard is set for a write the policy checks as it runs.
	guard *queryGuard

	mu        sync.Mutex
	state     State
	cols      []driver.Column
	spool     *spool
	truncated bool
	tag       string
	err       string
	// blockedBy is the policy that stopped it, when one did.
	blockedBy string
	code      string
	lost      bool
	position  int
	elapsed   time.Duration
	closed    bool
}

// Run starts sql in a session and returns its query ID at once. Columns,
// row counts and the outcome arrive through OnProgress.
func (m *Manager) Run(sessionID, sql string) (string, error) {
	return m.run(sessionID, sql, nil, sql, "")
}

// RunParams starts sql like Run, with each :name in it sent as a bound
// value: values[name], or NULL when that is nil. types[name], when set, is
// the type the value is read as. A :name without a value is an error.
func (m *Manager) RunParams(sessionID, sql string, values map[string]*string, types map[string]string) (string, error) {
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if !ok {
		return "", ErrNoSession
	}
	bound, args, err := BindParams(sql, values, types, s.drv.Dialect())
	if err != nil {
		return "", err
	}
	return m.run(sessionID, bound, args, sql, "")
}

// run starts sql; typed is the SQL the user wrote, which goes to
// OnQueryEnd, or empty for statements Rida built. What the user wrote is
// held to the session's policy first; approval is the token of a dry run
// that a write needing approval passed.
func (m *Manager) run(sessionID, sql string, args []any, typed, approval string) (string, error) {
	guard, err := m.admit(sessionID, typed, args, approval)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok {
		return "", ErrNoSession
	}
	if s.running != nil {
		return "", ErrBusy
	}
	// The query outlives the call that started it; only Cancel stops it.
	ctx, cancel := context.WithCancel(context.Background())
	q := &query{id: newID(), session: s, cancel: cancel, started: time.Now(), state: StateRunning, typed: typed, guard: guard}
	s.running = q
	m.queries[q.id] = q
	go m.execute(ctx, q, sql, args)
	return q.id, nil
}

// MaxBrowseRows caps the rows Browse reads, to keep a stray click on a huge
// table from spooling all of it.
const MaxBrowseRows = 100_000

// Browse starts reading rows of a table or view, like Run: those matching
// sel's filters, ordered by sel.OrderBy (usually the primary key).
func (m *Manager) Browse(sessionID string, sel driver.Select) (string, error) {
	if sel.Name == "" {
		return "", errors.New("browse: no table name")
	}
	if sel.Limit < 1 || sel.Limit > MaxBrowseRows {
		return "", fmt.Errorf("browse: limit must be between 1 and %d", MaxBrowseRows)
	}
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if !ok {
		return "", ErrNoSession
	}
	if sel.Near != nil && !s.drv.Capabilities().SearchByMeaning {
		return "", fmt.Errorf("browse: %s cannot search by meaning", s.drv.Info().Label)
	}
	sql, args, err := s.drv.Dialect().SelectRows(sel)
	if err != nil {
		return "", err
	}
	return m.run(sessionID, sql, args, "", "")
}

// SelectSQL is the statement Browse would run for sel, with its arguments.
func (m *Manager) SelectSQL(sessionID string, sel driver.Select) (string, []any, error) {
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if !ok {
		return "", nil, ErrNoSession
	}
	return s.drv.Dialect().SelectRows(sel)
}

// Cancel stops a running query. It returns at once; the query's final
// progress reports StateCancelled.
func (m *Manager) Cancel(queryID string) error {
	q, err := m.query(queryID)
	if err != nil {
		return err
	}
	q.cancel()
	return nil
}

// Rows reads a window of a query's result.
func (m *Manager) Rows(queryID string, offset, limit int64) ([][]*string, error) {
	q, err := m.query(queryID)
	if err != nil {
		return nil, err
	}
	q.mu.Lock()
	sp := q.spool
	q.mu.Unlock()
	if sp == nil {
		return [][]*string{}, nil
	}
	return sp.read(offset, limit)
}

// Objects lists the session's tables, views, functions and procedures.
func (m *Manager) Objects(ctx context.Context, sessionID string) ([]driver.Object, error) {
	var objs []driver.Object
	err := m.withIdleConn(ctx, sessionID, func(c driver.Conn) (err error) {
		objs, err = c.Objects(ctx)
		return err
	})
	return objs, err
}

// Definition returns the source of a function or procedure from Objects.
func (m *Manager) Definition(ctx context.Context, sessionID string, o driver.Object) (string, error) {
	if !o.Kind.IsRoutine() {
		return "", driver.ErrNoDefinition
	}
	var def string
	err := m.withIdleConn(ctx, sessionID, func(c driver.Conn) (err error) {
		def, err = c.Definition(ctx, o)
		return err
	})
	return def, err
}

// Columns describes the columns of a table or view from Objects.
func (m *Manager) Columns(ctx context.Context, sessionID string, o driver.Object) ([]driver.TableColumn, error) {
	if o.Kind.IsRoutine() {
		return nil, driver.ErrNoColumns
	}
	var cols []driver.TableColumn
	err := m.withIdleConn(ctx, sessionID, func(c driver.Conn) (err error) {
		cols, err = c.Columns(ctx, o)
		return err
	})
	return cols, err
}

// Schema describes the tables of a schema, for the schema viewer.
func (m *Manager) Schema(ctx context.Context, sessionID, schema string) (driver.SchemaInfo, error) {
	if schema == "" {
		return driver.SchemaInfo{}, errors.New("schema: no schema name")
	}
	var info driver.SchemaInfo
	err := m.withIdleConn(ctx, sessionID, func(c driver.Conn) (err error) {
		info, err = c.Schema(ctx, schema)
		return err
	})
	return info, err
}

// Routine describes a function or procedure for the function viewer.
func (m *Manager) Routine(ctx context.Context, sessionID string, o driver.Object) (driver.RoutineInfo, error) {
	if !o.Kind.IsRoutine() {
		return driver.RoutineInfo{}, errors.New("routine: not a function or procedure")
	}
	var info driver.RoutineInfo
	err := m.withIdleConn(ctx, sessionID, func(c driver.Conn) (err error) {
		info, err = c.Routine(ctx, o)
		return err
	})
	return info, err
}

// MaxTryRows caps the rows TryRoutine keeps.
const MaxTryRows = 50

// TryRoutine runs a function read-only with the given arguments, for the
// function viewer's "Try it". The values are bound, never written into
// the SQL, and are not logged.
func (m *Manager) TryRoutine(ctx context.Context, sessionID string, o driver.Object, args []*string) (driver.TryResult, error) {
	if !o.Kind.IsRoutine() {
		return driver.TryResult{}, errors.New("try: not a function")
	}
	var res driver.TryResult
	err := m.withIdleConn(ctx, sessionID, func(c driver.Conn) (err error) {
		res, err = c.TryRoutine(ctx, o, args, MaxTryRows)
		return err
	})
	return res, err
}

// Structure describes a table for the structure editor.
func (m *Manager) Structure(ctx context.Context, sessionID string, o driver.Object) (driver.TableStructure, error) {
	if o.Kind != driver.KindTable {
		return driver.TableStructure{}, errors.New("structure: not a table")
	}
	var st driver.TableStructure
	err := m.withIdleConn(ctx, sessionID, func(c driver.Conn) (err error) {
		st, err = c.Structure(ctx, o)
		return err
	})
	return st, err
}

// PlanStructure says what applying column changes to a table would run,
// and what it would cost; it changes nothing.
func (m *Manager) PlanStructure(ctx context.Context, sessionID string, o driver.Object, changes []driver.ColumnChange) (driver.StructurePlan, error) {
	if o.Kind != driver.KindTable {
		return driver.StructurePlan{}, errors.New("structure: not a table")
	}
	var p driver.StructurePlan
	err := m.withIdleConn(ctx, sessionID, func(c driver.Conn) (err error) {
		p, err = c.PlanStructure(ctx, o, changes)
		return err
	})
	return p, err
}

// StructureLockWait is how long applying a structure change waits for
// other sessions to let go of the table before giving up.
const StructureLockWait = 3 * time.Second

// ApplyStructure makes column changes to a table in one transaction. What
// ran is passed to OnQueryEnd like a statement from Run, so it is in the
// history whether it worked or not.
func (m *Manager) ApplyStructure(ctx context.Context, sessionID string, o driver.Object, changes []driver.ColumnChange) (driver.StructurePlan, error) {
	if o.Kind != driver.KindTable {
		return driver.StructurePlan{}, errors.New("structure: not a table")
	}
	if err := m.WriteAllowed(sessionID, 0, true); err != nil {
		return driver.StructurePlan{}, err
	}
	var p driver.StructurePlan
	started := time.Now()
	err := m.withIdleConn(ctx, sessionID, func(c driver.Conn) (err error) {
		p, err = c.ApplyStructure(ctx, o, changes, StructureLockWait)
		return err
	})
	if len(p.Statements) > 0 && !errors.Is(err, driver.ErrInTransaction) && !errors.Is(err, driver.ErrNoChanges) {
		pr := Progress{QueryID: newID(), State: StateDone, Tag: "ALTER TABLE", ElapsedMs: float64(time.Since(started).Microseconds()) / 1000}
		if err != nil {
			pr.State, pr.Tag, pr.Error = StateFailed, "", err.Error()
		}
		m.opts.OnQueryEnd(QueryEnd{SessionID: sessionID, SQL: strings.Join(p.Statements, "\n"), Started: started, Progress: pr})
	}
	return p, err
}

// RowLockWait is how long committing row changes waits for a row another
// session holds before giving up.
const RowLockWait = 3 * time.Second

// MaxRowChanges caps how many row changes one commit takes.
const MaxRowChanges = 500

// CheckRows says what committing row changes to the table o would run and
// set off, and finds the problems it can, changing nothing.
func (m *Manager) CheckRows(ctx context.Context, sessionID string, o driver.Object, changes []driver.RowChange) (driver.RowsPlan, error) {
	if err := rowChangesOK(o, changes); err != nil {
		return driver.RowsPlan{}, err
	}
	var p driver.RowsPlan
	err := m.withIdleConn(ctx, sessionID, func(c driver.Conn) (err error) {
		p, err = c.CheckRows(ctx, o, changes)
		return err
	})
	return p, err
}

// ApplyRows commits row changes in one transaction and records them in
// history, as one write.
func (m *Manager) ApplyRows(ctx context.Context, sessionID string, o driver.Object, changes []driver.RowChange) (driver.RowsResult, error) {
	if err := rowChangesOK(o, changes); err != nil {
		return driver.RowsResult{}, err
	}
	if err := m.WriteAllowed(sessionID, int64(len(changes)), false); err != nil {
		return driver.RowsResult{}, err
	}
	var res driver.RowsResult
	started := time.Now()
	err := m.withIdleConn(ctx, sessionID, func(c driver.Conn) (err error) {
		res, err = c.ApplyRows(ctx, o, changes, RowLockWait)
		return err
	})
	// Only a commit that was tried is history: not one refused for its
	// problems or before it began.
	if len(res.Plan.Statements) > 0 && !errors.Is(err, driver.ErrRowProblems) && !errors.Is(err, driver.ErrInTransaction) {
		pr := Progress{QueryID: newID(), State: StateDone, Tag: rowTag(changes),
			ElapsedMs: float64(time.Since(started).Microseconds()) / 1000}
		if err != nil {
			pr.State, pr.Tag, pr.Error = StateFailed, "", err.Error()
		}
		end := QueryEnd{SessionID: sessionID, SQL: strings.Join(res.Plan.Statements, "\n"), Started: started, Progress: pr}
		var re *driver.RowError
		if err == nil || errors.As(err, &re) && re.Saved > 0 {
			// Changes a database without transactions kept are history
			// too, to undo.
			end.Object, end.Applied = o, res.Applied
		}
		m.opts.OnQueryEnd(end)
	}
	return res, err
}

// MaxImportRows bounds one import.
const MaxImportRows = 200_000

// ErrNoImport is returned for an engine that cannot import rows.
var ErrNoImport = errors.New("this database cannot import rows in Rida yet")

func importOK(o driver.Object, in driver.ImportRows) error {
	switch {
	case o.Kind != driver.KindTable:
		return errors.New("import: not a table")
	case len(in.Rows) == 0:
		return errors.New("import: no rows")
	case len(in.Rows) > MaxImportRows:
		return fmt.Errorf("import: at most %d rows at once", MaxImportRows)
	}
	switch in.OnMatch {
	case driver.ImportSkip, driver.ImportUpdate, driver.ImportStop:
	default:
		return fmt.Errorf("import: unknown choice %q for rows already in the table", in.OnMatch)
	}
	return nil
}

// CheckImport checks rows to import into a table without changing
// anything.
func (m *Manager) CheckImport(ctx context.Context, sessionID string, o driver.Object, in driver.ImportRows) (driver.ImportCheck, error) {
	if err := importOK(o, in); err != nil {
		return driver.ImportCheck{}, err
	}
	var p driver.ImportCheck
	err := m.withIdleConn(ctx, sessionID, func(c driver.Conn) (err error) {
		ic, ok := c.(driver.ImportConn)
		if !ok {
			return ErrNoImport
		}
		p, err = ic.CheckImport(ctx, o, in)
		return err
	})
	return p, err
}

// ApplyImport imports rows into a table and records it in history, as one
// write.
func (m *Manager) ApplyImport(ctx context.Context, sessionID string, o driver.Object, in driver.ImportRows, oneTransaction bool) (driver.ImportResult, error) {
	if err := importOK(o, in); err != nil {
		return driver.ImportResult{}, err
	}
	if err := m.WriteAllowed(sessionID, 0, false); err != nil {
		return driver.ImportResult{}, err
	}
	var res driver.ImportResult
	started := time.Now()
	err := m.withIdleConn(ctx, sessionID, func(c driver.Conn) (err error) {
		ic, ok := c.(driver.ImportConn)
		if !ok {
			return ErrNoImport
		}
		res, err = ic.ApplyImport(ctx, o, in, driver.ImportOptions{OneTransaction: oneTransaction, LockWait: RowLockWait})
		return err
	})
	// An import that wrote, or tried to, is history.
	if res.Statement != "" {
		pr := Progress{QueryID: newID(), State: StateDone, Tag: importTag(res),
			ElapsedMs: float64(time.Since(started).Microseconds()) / 1000}
		if err != nil {
			pr.State, pr.Error = StateFailed, err.Error()
			if len(res.Added)+len(res.Updated) == 0 {
				pr.Tag = ""
			}
		}
		m.opts.OnQueryEnd(QueryEnd{SessionID: sessionID, SQL: res.Statement, Started: started, Progress: pr})
	}
	return res, err
}

// importTag names an import for history: "INSERT 2383", or "INSERT,
// UPDATE 2386" when it also updated rows.
func importTag(res driver.ImportResult) string {
	n := len(res.Added) + len(res.Updated)
	switch {
	case len(res.Updated) == 0:
		return fmt.Sprintf("INSERT %d", n)
	case len(res.Added) == 0:
		return fmt.Sprintf("UPDATE %d", n)
	default:
		return fmt.Sprintf("INSERT, UPDATE %d", n)
	}
}

func rowChangesOK(o driver.Object, changes []driver.RowChange) error {
	switch {
	case o.Kind != driver.KindTable:
		return errors.New("rows: not a table")
	case len(changes) == 0:
		return errors.New("rows: no changes")
	case len(changes) > MaxRowChanges:
		return fmt.Errorf("rows: at most %d changes at once", MaxRowChanges)
	}
	return nil
}

// rowTag names a commit of row changes for history, like a command tag:
// "UPDATE 2" when all are updates, "INSERT, DELETE 3" when mixed.
func rowTag(changes []driver.RowChange) string {
	var kinds []string
	for _, k := range []driver.RowChangeKind{driver.RowInsert, driver.RowUpdate, driver.RowDelete} {
		for _, ch := range changes {
			if ch.Kind == k {
				kinds = append(kinds, strings.ToUpper(string(k)))
				break
			}
		}
	}
	return fmt.Sprintf("%s %d", strings.Join(kinds, ", "), len(changes))
}

// MaxLogRead caps how much of the server log one ServerLog call reads.
const MaxLogRead = 1 << 20

// ServerLog reads the server's log from cur, for the log viewer. Like the
// other catalog reads, it waits for no query: it returns ErrBusy while one
// runs.
func (m *Manager) ServerLog(ctx context.Context, sessionID string, cur driver.LogCursor) (driver.LogChunk, error) {
	if cur.Offset < 0 {
		return driver.LogChunk{}, errors.New("server log: negative offset")
	}
	var chunk driver.LogChunk
	err := m.withIdleConn(ctx, sessionID, func(c driver.Conn) (err error) {
		chunk, err = c.ServerLog(ctx, cur, MaxLogRead)
		return err
	})
	return chunk, err
}

// References lists the foreign keys pointing at the table o.
func (m *Manager) References(ctx context.Context, sessionID string, o driver.Object) ([]driver.Reference, error) {
	if o.Kind.IsRoutine() {
		return nil, driver.ErrNoColumns
	}
	var refs []driver.Reference
	err := m.withIdleConn(ctx, sessionID, func(c driver.Conn) (err error) {
		refs, err = c.References(ctx, o)
		return err
	})
	return refs, err
}

// MaxCount and MaxCounts bound CountRows: how far one count goes, and how
// many one call makes. The driver also stops each count after a second.
const (
	MaxCount  = 1_000_000
	MaxCounts = 50
)

// CountRows counts the rows matching each Select, up to max+1; see
// driver.Conn.CountRows.
func (m *Manager) CountRows(ctx context.Context, sessionID string, sels []driver.Select, max int64) ([]int64, error) {
	if max < 1 || max > MaxCount {
		return nil, fmt.Errorf("count: max must be between 1 and %d", MaxCount)
	}
	if len(sels) > MaxCounts {
		return nil, fmt.Errorf("count: at most %d at once", MaxCounts)
	}
	for _, s := range sels {
		if s.Name == "" {
			return nil, errors.New("count: no table name")
		}
	}
	var counts []int64
	err := m.withIdleConn(ctx, sessionID, func(c driver.Conn) (err error) {
		counts, err = c.CountRows(ctx, sels, max)
		return err
	})
	return counts, err
}

// withIdleConn runs a short catalog call on the session's connection. It
// returns ErrBusy while a statement runs rather than waiting for it, since
// that can take minutes.
func (m *Manager) withIdleConn(ctx context.Context, sessionID string, f func(driver.Conn) error) error {
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	busy := ok && s.running != nil
	m.mu.Unlock()
	if !ok {
		return ErrNoSession
	}
	if busy {
		return ErrBusy
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Disconnect removes the session before taking its lock to close it; if
	// that happened while we waited, reconnecting would leak a connection.
	m.mu.Lock()
	open := m.sessions[sessionID] == s
	m.mu.Unlock()
	if !open {
		return ErrNoSession
	}
	if err := m.ensureConn(ctx, s); err != nil {
		return fmt.Errorf("%w: %w", ErrConnLost, err)
	}
	err := f(s.conn)
	if err != nil && s.conn.IsClosed() {
		return fmt.Errorf("%w: %w", ErrConnLost, err)
	}
	return err
}

// ErrConnLost is returned when the session's connection is gone and could
// not be opened again. Reconnect tries again.
var ErrConnLost = errors.New("lost the connection to the server")

// Progress returns a query's current state.
func (m *Manager) Progress(queryID string) (Progress, error) {
	q, err := m.query(queryID)
	if err != nil {
		return Progress{}, err
	}
	return q.progress(), nil
}

// CloseQuery cancels a query if it is running and releases its result.
func (m *Manager) CloseQuery(queryID string) error {
	m.mu.Lock()
	q, ok := m.queries[queryID]
	delete(m.queries, queryID)
	m.mu.Unlock()
	if !ok {
		return ErrNoQuery
	}
	q.cancel()
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	// A running query closes its own spool when it ends.
	if q.state != StateRunning && q.spool != nil {
		return q.spool.close()
	}
	return nil
}

// Shutdown cancels every query and closes every session.
func (m *Manager) Shutdown(ctx context.Context) {
	m.mu.Lock()
	ids := make([]string, 0, len(m.sessions))
	for id := range m.sessions {
		ids = append(ids, id)
	}
	qids := make([]string, 0, len(m.queries))
	for id := range m.queries {
		qids = append(qids, id)
	}
	m.mu.Unlock()
	for _, id := range qids {
		_ = m.CloseQuery(id)
	}
	for _, id := range ids {
		_ = m.Disconnect(ctx, id)
	}
}

func (m *Manager) query(id string) (*query, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	q, ok := m.queries[id]
	if !ok {
		return nil, ErrNoQuery
	}
	return q, nil
}

func (q *query) progress() Progress {
	q.mu.Lock()
	defer q.mu.Unlock()
	p := Progress{
		QueryID:   q.id,
		State:     q.state,
		Columns:   q.cols,
		Truncated: q.truncated,
		Tag:       q.tag,
		Error:     q.err,
		Code:      q.code,
		Position:  q.position,
		Lost:      q.lost,
		ElapsedMs: float64(time.Since(q.started).Microseconds()) / 1000,
	}
	if q.state != StateRunning {
		p.ElapsedMs = float64(q.elapsed.Microseconds()) / 1000
	}
	if q.spool != nil {
		p.Rows = q.spool.readable()
	}
	return p
}

// firstFlushRows is how many rows are made readable before the first
// progress event, so the grid can paint its first screen at once.
const firstFlushRows = 100

// flushInterval is how often streamed rows are made readable.
const flushInterval = 50 * time.Millisecond

// execute runs a query to its end, then frees the session and reports the
// outcome, in that order, so a caller reacting to the final progress can run
// the next statement at once.
func (m *Manager) execute(ctx context.Context, q *query, sql string, args []any) {
	s := q.session
	s.mu.Lock()
	m.stream(ctx, q, sql, args)
	s.mu.Unlock()
	m.mu.Lock()
	s.running = nil
	m.mu.Unlock()
	p := q.progress()
	m.opts.OnProgress(p)
	if q.typed != "" {
		q.mu.Lock()
		blockedBy := q.blockedBy
		q.mu.Unlock()
		m.opts.OnQueryEnd(QueryEnd{SessionID: s.id, SQL: q.typed, Started: q.started, Progress: p, BlockedBy: blockedBy})
	}
	m.log.Info("query ended", "query", q.id, "state", p.State, "elapsedMs", p.ElapsedMs)
}

// stream runs the statement and spools its rows. It holds the session lock.
func (m *Manager) stream(ctx context.Context, q *query, sql string, args []any) {
	s := q.session
	finish := func(state State, tag string, err error) {
		q.mu.Lock()
		if state == StateFailed && ctx.Err() != nil {
			state = StateCancelled
		}
		q.state, q.tag, q.elapsed = state, tag, time.Since(q.started)
		if err != nil && state == StateFailed {
			q.err = err.Error()
			var pe *PolicyError
			if errors.As(err, &pe) {
				q.blockedBy = pe.Policy
			}
			q.code = errorCode(err)
			if ep, ok := s.drv.(driver.ErrorPositioner); ok {
				q.position = ep.ErrorPosition(err)
			}
			q.lost = s.conn == nil || s.conn.IsClosed()
		}
		closeSpool := q.closed && q.spool != nil
		q.mu.Unlock()
		if closeSpool {
			_ = q.spool.close()
		}
	}

	if err := m.ensureConn(ctx, s); err != nil {
		finish(StateFailed, "", err)
		return
	}
	if err := m.applyReadOnly(ctx, s); err != nil {
		finish(StateFailed, "", fmt.Errorf("making the session read-only for its policy: %w", err))
		return
	}
	var guarded driver.Guarded
	if q.guard != nil {
		g, err := m.beginGuard(ctx, s, q.guard, sql, args)
		if err != nil {
			finish(StateFailed, "", err)
			return
		}
		guarded = g
		inner := finish
		finish = func(state State, tag string, err error) {
			if state != StateDone && guarded != nil {
				_ = guarded.Rollback(ctx)
			}
			inner(state, tag, err)
		}
	}
	stream, err := s.conn.Query(ctx, sql, args...)
	if err != nil {
		finish(StateFailed, "", err)
		return
	}
	defer stream.Close()

	cols := stream.Columns()
	var sp *spool
	if len(cols) > 0 {
		sp, err = newSpool(m.opts.SpoolDir, len(cols), m.opts.MaxSpoolBytes)
		if err != nil {
			finish(StateFailed, "", err)
			return
		}
	}
	q.mu.Lock()
	q.cols, q.spool = cols, sp
	q.mu.Unlock()

	var (
		lastFlush, lastEmit = time.Now(), time.Time{}
		rows                int64
		firstSent           bool
	)
	for stream.Next() {
		if sp == nil {
			continue // a statement without columns should not yield rows
		}
		if err := sp.append(stream.Row()); err != nil {
			if errors.Is(err, errSpoolFull) {
				q.mu.Lock()
				q.truncated = true
				q.mu.Unlock()
				break
			}
			finish(StateFailed, "", err)
			return
		}
		rows++
		if rows == firstFlushRows || (rows%64 == 0 && time.Since(lastFlush) >= flushInterval) {
			if err := sp.flush(); err != nil {
				finish(StateFailed, "", err)
				return
			}
			lastFlush = time.Now()
			if !firstSent || time.Since(lastEmit) >= m.opts.ProgressInterval {
				firstSent, lastEmit = true, time.Now()
				m.opts.OnProgress(q.progress())
			}
		}
	}
	if sp != nil {
		if err := sp.flush(); err != nil {
			finish(StateFailed, "", err)
			return
		}
	}
	truncated := q.progress().Truncated
	if !truncated {
		if err := stream.Err(); err != nil {
			finish(StateFailed, "", err)
			return
		}
	}
	if err := stream.Close(); err != nil && !truncated {
		finish(StateFailed, "", err)
		return
	}
	tag := stream.Result().Tag
	if truncated {
		tag = fmt.Sprintf("%s (truncated after %d rows)", tag, rows)
	}
	if guarded != nil {
		g := guarded
		guarded = nil // ended here, kept or undone
		why, err := guardedOutcome(ctx, g, q.guard, max(stream.Result().RowsAffected, 0))
		if err != nil {
			finish(StateFailed, "", err)
			return
		}
		if why != "" {
			finish(StateFailed, "", &PolicyError{Policy: q.guard.pol.Name, Check: policy.CheckRows, Reason: why})
			return
		}
	}
	finish(StateDone, tag, nil)
}

// errorCode is an error's engine code, for errors that carry one.
func errorCode(err error) string {
	var c interface{ SQLState() string }
	if errors.As(err, &c) {
		return c.SQLState()
	}
	return ""
}

// Reconnect opens a new connection for the session if it lost its own,
// and does nothing if it has one. It waits for no statement: a session
// running one has a connection.
func (m *Manager) Reconnect(ctx context.Context, sessionID string) error {
	return m.withIdleConn(ctx, sessionID, func(driver.Conn) error { return nil })
}

// ensureConn reopens the session's connection if it was lost, for example
// after a cancel that the server did not acknowledge in time.
func (m *Manager) ensureConn(ctx context.Context, s *session) error {
	if s.conn != nil && !s.conn.IsClosed() {
		return nil
	}
	if s.conn != nil {
		_ = s.conn.Close(ctx)
		s.conn = nil
	}
	conn, err := s.drv.Open(ctx, s.cfg)
	if err != nil {
		return err
	}
	s.conn = conn
	m.log.Info("session reconnected", "session", s.id)
	return nil
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// ErrNoActivity is returned when the engine cannot list the server's
// sessions.
var ErrNoActivity = errors.New("this database cannot list its sessions")

// Activity lists the server's sessions, for the activity monitor. It runs
// on the session's monitor connection, so it answers while the session
// runs a statement.
func (m *Manager) Activity(ctx context.Context, sessionID string) (driver.Activity, error) {
	var a driver.Activity
	err := m.withMonitor(ctx, sessionID, func(c driver.ActivityConn) (err error) {
		a, err = c.Activity(ctx)
		return err
	})
	return a, err
}

// CancelStatement stops the statement the server session pid runs.
func (m *Manager) CancelStatement(ctx context.Context, sessionID string, pid int32) error {
	return m.withMonitor(ctx, sessionID, func(c driver.ActivityConn) error {
		return c.CancelStatement(ctx, pid)
	})
}

// EndSession closes the server session pid, rolling back its transaction.
func (m *Manager) EndSession(ctx context.Context, sessionID string, pid int32) error {
	return m.withMonitor(ctx, sessionID, func(c driver.ActivityConn) error {
		return c.EndSession(ctx, pid)
	})
}

// withMonitor runs f on the session's monitor connection, opening it, or
// opening it again if it was lost.
func (m *Manager) withMonitor(ctx context.Context, sessionID string, f func(driver.ActivityConn) error) error {
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if !ok {
		return ErrNoSession
	}
	if !s.drv.Capabilities().Activity {
		return ErrNoActivity
	}
	s.monMu.Lock()
	defer s.monMu.Unlock()
	if s.monClosed {
		return ErrNoSession
	}
	if s.monitor != nil && s.monitor.IsClosed() {
		_ = s.monitor.Close(ctx)
		s.monitor = nil
	}
	if s.monitor == nil {
		conn, err := s.drv.Open(ctx, s.cfg)
		if err != nil {
			return err
		}
		ac, ok := conn.(driver.ActivityConn)
		if !ok {
			_ = conn.Close(ctx)
			return ErrNoActivity
		}
		s.monitor = ac
	}
	return f(s.monitor)
}

// ErrNoHealth is returned when the engine has no health checks.
var ErrNoHealth = errors.New("this database has no health checks")

// Health runs the engine's health checks on the session's monitor
// connection, so they answer while the session runs a statement.
func (m *Manager) Health(ctx context.Context, sessionID string) (driver.Health, error) {
	var h driver.Health
	err := m.withMonitor(ctx, sessionID, func(c driver.ActivityConn) (err error) {
		hc, ok := c.(driver.HealthConn)
		if !ok {
			return ErrNoHealth
		}
		h, err = hc.Health(ctx)
		return err
	})
	if errors.Is(err, ErrNoActivity) {
		err = ErrNoHealth
	}
	return h, err
}

// ErrNoCatalog is returned when the engine cannot describe its other
// objects and roles.
var ErrNoCatalog = errors.New("this database cannot list its other objects and roles")

// Catalog describes a schema's objects beyond its tables' rows, and the
// database's roles, extensions and schemas, for the objects page.
func (m *Manager) Catalog(ctx context.Context, sessionID, schema string) (driver.Catalog, error) {
	var cat driver.Catalog
	err := m.withIdleConn(ctx, sessionID, func(c driver.Conn) (err error) {
		cc, ok := c.(driver.CatalogConn)
		if !ok {
			return ErrNoCatalog
		}
		cat, err = cc.Catalog(ctx, schema)
		return err
	})
	return cat, err
}

// RoleAccess says what a role may do on the tables of a schema.
func (m *Manager) RoleAccess(ctx context.Context, sessionID, schema, role string) (driver.RoleAccess, error) {
	if role == "" {
		return driver.RoleAccess{}, errors.New("no role named")
	}
	var a driver.RoleAccess
	err := m.withIdleConn(ctx, sessionID, func(c driver.Conn) (err error) {
		cc, ok := c.(driver.CatalogConn)
		if !ok {
			return ErrNoCatalog
		}
		a, err = cc.RoleAccess(ctx, schema, role)
		return err
	})
	return a, err
}

// MaxLookupRows caps how many rows one Lookup reads.
const MaxLookupRows = 100

// ErrNoLookup is returned when the engine cannot read rows this way.
var ErrNoLookup = errors.New("this database cannot search rows here")

// Lookup reads a few rows matching sel at once, for small searches such as
// a foreign key's. Unlike Browse it keeps nothing and is not in history.
func (m *Manager) Lookup(ctx context.Context, sessionID string, sel driver.Select) ([]driver.Column, [][]*string, error) {
	if sel.Name == "" {
		return nil, nil, errors.New("lookup: no table name")
	}
	if sel.Limit < 1 || sel.Limit > MaxLookupRows {
		return nil, nil, fmt.Errorf("lookup: limit must be between 1 and %d", MaxLookupRows)
	}
	var cols []driver.Column
	var rows [][]*string
	err := m.withIdleConn(ctx, sessionID, func(c driver.Conn) (err error) {
		lc, ok := c.(driver.LookupConn)
		if !ok {
			return ErrNoLookup
		}
		cols, rows, err = lc.Lookup(ctx, sel)
		return err
	})
	return cols, rows, err
}

// ErrNoReadOnly is returned by QueryReadOnly for a driver that cannot run
// a statement read-only.
var ErrNoReadOnly = errors.New("this database cannot run statements read-only from Rida")

// QueryReadOnly runs one statement, with args bound to its placeholders,
// in a read-only transaction limited to timeout, keeping at most maxRows
// rows. It waits for no running query: it returns ErrBusy instead.
func (m *Manager) QueryReadOnly(ctx context.Context, sessionID, sql string, args []any, maxRows int, timeout time.Duration) (cols []driver.Column, rows [][]*string, truncated bool, err error) {
	err = m.withIdleConn(ctx, sessionID, func(c driver.Conn) error {
		rc, ok := c.(driver.ReadOnlyConn)
		if !ok {
			return ErrNoReadOnly
		}
		var qerr error
		cols, rows, truncated, qerr = rc.QueryReadOnly(ctx, sql, args, maxRows, timeout)
		return qerr
	})
	return cols, rows, truncated, err
}

// QueryReadOnlyParams is QueryReadOnly with each :name in sql bound from
// values, as RunParams binds it.
func (m *Manager) QueryReadOnlyParams(ctx context.Context, sessionID, sql string, values map[string]*string, types map[string]string, maxRows int, timeout time.Duration) ([]driver.Column, [][]*string, bool, error) {
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if !ok {
		return nil, nil, false, ErrNoSession
	}
	bound, args, err := BindParams(sql, values, types, s.drv.Dialect())
	if err != nil {
		return nil, nil, false, err
	}
	return m.QueryReadOnly(ctx, sessionID, bound, args, maxRows, timeout)
}

// ErrNoExplain is returned by Explain for a driver that cannot show plans.
var ErrNoExplain = errors.New("this database cannot show plans from Rida")

// ErrNoCost is returned where a plan's cost is needed from an engine that
// does not cost its plans, such as SQLite, so a cost limit fails closed.
var ErrNoCost = errors.New("this database does not estimate what a statement costs")

// Explain shows how the database runs sql. With values, each :name in sql
// is bound as RunParams binds it. With analyze, a statement that only
// reads also runs, read-only and limited to timeout, to measure each step.
// It waits for no running query: it returns ErrBusy instead.
func (m *Manager) Explain(ctx context.Context, sessionID, sql string, values map[string]*string, types map[string]string, analyze bool, timeout time.Duration) (driver.Plan, error) {
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if !ok {
		return driver.Plan{}, ErrNoSession
	}
	var args []any
	if values != nil {
		bound, a, err := BindParams(sql, values, types, s.drv.Dialect())
		if err != nil {
			return driver.Plan{}, err
		}
		sql, args = bound, a
	}
	var plan driver.Plan
	err := m.withIdleConn(ctx, sessionID, func(c driver.Conn) error {
		ec, ok := c.(driver.ExplainConn)
		if !ok {
			return ErrNoExplain
		}
		var err error
		plan, err = ec.Explain(ctx, sql, args, analyze, timeout)
		return err
	})
	return plan, err
}
