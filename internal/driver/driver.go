// Package driver defines the contract between the core and database engines.
//
// The core never imports a database library. Each engine lives in its own
// package under internal/driver, implements Driver, and registers itself with
// Register from an init function. The core and the UI ask a driver what it
// supports through Capabilities; they never branch on the engine name.
package driver

import (
	"context"
	"errors"
	"net"
	"time"
)

// ConnConfig holds what is needed to open a connection. Password is filled in
// from the OS keychain just before Open and must never be logged or persisted.
type ConnConfig struct {
	Host     string
	Port     int
	Database string
	User     string
	Password string
	// TLS says whether to encrypt the connection, and whether to check
	// the server's certificate.
	TLS TLSMode
	// CAFile, when set, is a PEM file of the authorities that may sign
	// the server's certificate: checked with TLSVerify, and with
	// TLSRequire as libpq's verify-ca. CertFile and KeyFile are a client
	// certificate, for servers that ask for one. ~ is the home folder.
	CAFile, CertFile, KeyFile string
	// Options carries engine-specific settings, such as sslmode for Postgres.
	// They win over TLS.
	Options map[string]string
	// Tunnel, when set, carries the connection, such as through an SSH
	// server. Host is then reached, and looked up, from the tunnel's far
	// end. The session that connects with it closes it.
	Tunnel Tunnel
}

// Tunnel carries connections to the database from somewhere else, such as
// a bastion host.
type Tunnel interface {
	// Name is the tunnel's far end, such as bastion.example.com:22.
	Name() string
	// Start opens the tunnel, unless it is open. Dial and Forward start it
	// when needed.
	Start(ctx context.Context) error
	// Dial connects to addr from the far end.
	Dial(ctx context.Context, network, addr string) (net.Conn, error)
	// Forward returns a local address that carries connections to addr,
	// for the engine's own tools, which run as their own processes.
	Forward(ctx context.Context, addr string) (string, error)
	Close() error
}

// Capabilities declares what an engine supports. Add a field here rather than
// checking the engine name anywhere outside its own package.
type Capabilities struct {
	// Transactions is true when Begin is supported.
	Transactions bool
	// Explain is true when Explain returns a plan.
	Explain bool
	// Schemas is true when the engine has namespaces between database and table.
	Schemas bool
	// ServerCancel is true when cancelling a query's context stops it on the
	// server, not only in this process.
	ServerCancel bool
	// TransactionalDDL is true when DDL can be rolled back inside a transaction.
	TransactionalDDL bool
	// ServerLog is true when ServerLog can read the server's log, given
	// the server is set up for it and the user is allowed.
	ServerLog bool
	// EditStructure is true when PlanStructure and ApplyStructure work.
	EditStructure bool
	// EditRows is true when CheckRows and ApplyRows work.
	EditRows bool
	// Import is true when connections are ImportConns.
	Import bool
	// Activity is true when connections are ActivityConns.
	Activity bool
	// Catalog is true when connections are CatalogConns.
	Catalog bool
	// Health is true when connections are HealthConns.
	Health bool
	// File is true when the database is a file on this computer, whose
	// path is ConnConfig.Database: there is no host, user or password.
	File bool
	// Backup is true when Rida can back the database up and restore it
	// with the engine's own tools.
	Backup bool
	// SearchByMeaning is true when SelectRows orders rows by Select.Near.
	SearchByMeaning bool
	// Copy is true when connections are CopyConns: a backup is a copy of
	// the database, taken and restored without outside tools.
	Copy bool
	// Dump is true when connections are DumpConns: a backup is a script
	// of the engine's statements that Rida writes and runs itself.
	Dump bool
}

// Driver is one database engine.
type Driver interface {
	// Name is the registry key, for example "postgres".
	Name() string
	// Info describes the engine to people.
	Info() Info
	Open(ctx context.Context, cfg ConnConfig) (Conn, error)
	Capabilities() Capabilities
	Dialect() Dialect
}

// ErrorPositioner is a Driver that can tell where in a statement an error
// is: the 1-based character offset, or 0 when the error has none.
type ErrorPositioner interface {
	ErrorPosition(err error) int
}

// Dialect covers the SQL differences the core needs to generate statements.
// It grows as features need it.
type Dialect interface {
	QuoteIdent(name string) string
	// Placeholder is the n-th bound value's marker in SQL, counting from 1:
	// "$1" in PostgreSQL.
	Placeholder(n int) string
	// Cast is a placeholder read as a type, such as "$1::int".
	Cast(placeholder, typ string) string
	// SelectRows builds the statement for sel and its arguments. Filter
	// values are always arguments, never part of the SQL text.
	SelectRows(sel Select) (sql string, args []any, err error)
}

// Select reads rows of one table or view.
type Select struct {
	// Schema is empty for engines without schemas.
	Schema string `json:"schema"`
	Name   string `json:"name"`
	// Columns are the columns to read, in order; none means all of them.
	Columns []string `json:"columns"`
	// Filters must all hold (AND), except that a filter with Or set starts
	// a new group: the rows are those matching every filter of any group.
	Filters []Filter `json:"filters"`
	// Sort orders the rows first; OrderBy then breaks ties, ascending,
	// skipping columns Sort has. Neither means no particular order.
	Sort    []SortKey `json:"sort"`
	OrderBy []string  `json:"orderBy"`
	Limit   int       `json:"limit"`
	// Near, when set, orders the rows by meaning, nearest first, for
	// engines with Capabilities.SearchByMeaning; Sort and OrderBy are then
	// left out. It filters nothing: Filters still pick the rows.
	Near *Near `json:"near,omitempty"`
}

// Near is what rows are ordered by meaning to: a text, or a row, by its
// primary key.
type Near struct {
	Text string `json:"text"`
	Key  string `json:"key"`
}

// SortKey is one column to sort by.
type SortKey struct {
	Column string `json:"column"`
	Desc   bool   `json:"desc"`
}

// Filter is one condition on a column, built from parts rather than typed
// SQL so values can be sent as parameters.
type Filter struct {
	Column string   `json:"column"`
	Op     FilterOp `json:"op"`
	// Value is in the engine's text form ("42", "2026-12-08", "true"),
	// unused by IsNull and NotNull. For InLast it is an interval: "7 days".
	Value string `json:"value"`
	// Or starts a new group of filters, joined to the ones before by OR.
	Or bool `json:"or"`
}

// FilterOp is a comparison a Filter makes.
type FilterOp string

const (
	OpEq FilterOp = "="
	OpNe FilterOp = "<>"
	OpLt FilterOp = "<"
	OpLe FilterOp = "<="
	OpGt FilterOp = ">"
	OpGe FilterOp = ">="
	// OpContains matches values whose text contains Value, ignoring case.
	OpContains FilterOp = "contains"
	OpIsNull   FilterOp = "is null"
	OpNotNull  FilterOp = "is not null"
	// OpInLast matches times within Value of now: "7 days", "2 hours".
	OpInLast FilterOp = "in the last"
)

// TakesValue reports whether the operator compares against Filter.Value.
func (op FilterOp) TakesValue() bool { return op != OpIsNull && op != OpNotNull }

// ErrBadFilter is returned for a filter with an unknown operator or no
// column.
var ErrBadFilter = errors.New("driver: bad filter")

// Conn is one session with a database. A Conn runs one statement at a time;
// callers serialise access.
//
// Cancellation is through the context passed to each call: a driver whose
// Capabilities report ServerCancel must stop the statement on the server when
// that context is cancelled.
type Conn interface {
	// Query runs sql and streams its rows. The stream is bound to ctx for its
	// whole life: cancelling ctx stops the statement and ends the stream.
	// A statement that returns no rows yields a stream with no columns, whose
	// Result reports what it did.
	Query(ctx context.Context, sql string, args ...any) (RowStream, error)
	// ServerVersion is a short human-readable version string.
	ServerVersion() string
	// ProcessID identifies this session on the server, or 0 when the engine
	// has no such notion. Used by diagnostics and tests.
	ProcessID() uint32
	// Objects lists the tables, views, functions and procedures the user can
	// see, sorted by schema and name, leaving out the engine's own catalogs
	// and objects that belong to extensions.
	Objects(ctx context.Context) ([]Object, error)
	// Definition returns the source of a function or procedure from Objects.
	Definition(ctx context.Context, o Object) (string, error)
	// Columns describes the columns of a table or view from Objects, in
	// their defined order.
	Columns(ctx context.Context, o Object) ([]TableColumn, error)
	// Schema describes every table of a schema: columns, indexes, sizes,
	// statistics, DDL, and the foreign keys between them.
	Schema(ctx context.Context, schema string) (SchemaInfo, error)
	// References lists the foreign keys in any table that point at the
	// table o, sorted by schema, table and key name.
	References(ctx context.Context, o Object) ([]Reference, error)
	// CountRows counts the rows matching each Select's filters, ignoring
	// its order and limit. A count stops at max+1, so anything above max
	// reads as max+1. Each count has a short time limit; one that runs out,
	// or that fails, is -1. Outside the engine's own errors, it returns
	// ErrInTransaction while the session is inside a transaction, since a
	// failed count would abort it.
	CountRows(ctx context.Context, sels []Select, max int64) ([]int64, error)
	// ServerLog reads up to maxBytes of the server's log from cur, whole
	// lines only. It returns ErrNoServerLog when the server keeps no log
	// file, ErrLogAccess when the user may not read it, and errors.ErrUnsupported
	// when the engine has no such log.
	ServerLog(ctx context.Context, cur LogCursor, maxBytes int64) (LogChunk, error)
	// Routine describes a function or procedure from Objects: its
	// arguments, what it depends on and what uses it, who may run it and
	// how often it has run.
	Routine(ctx context.Context, o Object) (RoutineInfo, error)
	// TryRoutine runs a function from Objects with the given arguments,
	// one per input argument (nil for NULL; trailing nils leave defaults
	// in place), inside a read-only transaction that is rolled back and
	// a short time limit. It keeps at most maxRows rows. It returns
	// ErrInTransaction inside a transaction and ErrNotCallable for a
	// routine RoutineInfo.Callable says cannot run.
	TryRoutine(ctx context.Context, o Object, args []*string, maxRows int) (TryResult, error)
	// Structure describes a table from Objects for the structure editor.
	Structure(ctx context.Context, o Object) (TableStructure, error)
	// PlanStructure turns column changes to the table o into the
	// statements that make them, with what they cost; it changes nothing.
	// It returns ErrNoChanges when the changes change nothing.
	PlanStructure(ctx context.Context, o Object, changes []ColumnChange) (StructurePlan, error)
	// ApplyStructure runs the plan for changes in one transaction, all or
	// nothing. It waits at most lockWait for the table, then returns
	// ErrTableBusy; inside a transaction it returns ErrInTransaction.
	ApplyStructure(ctx context.Context, o Object, changes []ColumnChange, lockWait time.Duration) (StructurePlan, error)
	// CheckRows says what committing row changes to the table o would run
	// and set off, and finds the problems it can before anything is sent.
	// It changes nothing. It returns ErrNoPrimaryKey for a table without
	// one, and ErrInTransaction inside a transaction.
	CheckRows(ctx context.Context, o Object, changes []RowChange) (RowsPlan, error)
	// ApplyRows commits row changes in one transaction, all or nothing,
	// waiting at most lockWait for each row. It refuses with ErrRowProblems
	// while CheckRows finds problems, and fails with a *RowError wrapping
	// ErrRowChanged when a row is not as it was read.
	ApplyRows(ctx context.Context, o Object, changes []RowChange, lockWait time.Duration) (RowsResult, error)
	// IsClosed reports whether the connection is lost and must be reopened.
	IsClosed() bool
	Close(ctx context.Context) error
}

// ObjectKind is what a database object is.
type ObjectKind string

const (
	KindTable            ObjectKind = "table"
	KindView             ObjectKind = "view"
	KindMaterializedView ObjectKind = "materializedView"
	KindFunction         ObjectKind = "function"
	KindProcedure        ObjectKind = "procedure"
)

// IsRoutine reports whether k is a function or procedure, which have a
// Definition rather than rows.
func (k ObjectKind) IsRoutine() bool { return k == KindFunction || k == KindProcedure }

// ErrNoDefinition is returned by Definition for objects without one.
var ErrNoDefinition = errors.New("driver: this object has no definition")

// ErrNotCallable is returned by TryRoutine for a routine it cannot run,
// such as a procedure or a trigger function.
var ErrNotCallable = errors.New("driver: this routine cannot be run on its own")

// ErrInTransaction is returned by calls that would disturb a transaction
// the user opened.
var ErrInTransaction = errors.New("driver: the session is inside a transaction")

// Reference is a foreign key pointing at a table: rows of Schema.Table
// whose Columns equal the table's RefColumns, pairwise.
type Reference struct {
	Schema string `json:"schema"`
	Table  string `json:"table"`
	// Name is the foreign key constraint's name.
	Name       string   `json:"name"`
	Columns    []string `json:"columns"`
	RefColumns []string `json:"refColumns"`
}

// ErrNoColumns is returned by Columns for objects without columns.
var ErrNoColumns = errors.New("driver: this object has no columns")

// TableColumn describes a column of a table or view.
type TableColumn struct {
	Name string `json:"name"`
	// Type is the engine's own type name, short where it has one ("int8").
	Type       string `json:"type"`
	NotNull    bool   `json:"notNull"`
	PrimaryKey bool   `json:"primaryKey"`
	// References is the column a foreign key on this column points to, or
	// nil. With several foreign keys on the column, it is the first by name.
	References *ColumnRef `json:"references"`
}

// ColumnRef names a column of another table.
type ColumnRef struct {
	Schema string `json:"schema"`
	Table  string `json:"table"`
	Column string `json:"column"`
}

// Object is a table, view, function or procedure, for the schema browser.
type Object struct {
	// Schema is empty for engines without schemas (see Capabilities.Schemas).
	Schema string     `json:"schema"`
	Name   string     `json:"name"`
	Kind   ObjectKind `json:"kind"`
	// RowEstimate is the engine's estimate of the row count, from statistics
	// rather than a count, or -1 when it has none. Tables only.
	RowEstimate int64 `json:"rowEstimate"`
	// Signature lists a routine's argument types, such as "bigint, numeric",
	// to tell overloads apart. Empty for tables and views.
	Signature string `json:"signature"`
	// Language is a routine's language, such as "sql" or "plpgsql".
	Language string `json:"language"`
	// Ref identifies the object to its driver, for Definition. Opaque.
	Ref string `json:"ref"`
}

// Column describes one result column.
type Column struct {
	Name string `json:"name"`
	// Type is the engine's own type name, for display only.
	Type string `json:"type"`
}

// RowStream is a forward-only cursor over a result set.
//
// Rows are returned as display text so that the core can spool and serve
// them without knowing engine types. A nil cell is SQL NULL; an empty, non-nil
// cell is the empty string.
type RowStream interface {
	Columns() []Column
	// Next advances to the next row and reports whether there is one. It
	// returns false at the end of the result or on error; check Err.
	Next() bool
	// Row returns the current row. The slices are only valid until the next
	// call to Next or Close.
	Row() [][]byte
	Err() error
	// Result describes what the statement did, once Next has returned false.
	Result() Result
	// Close releases the stream. It is safe to call more than once and after
	// Next has returned false.
	Close() error
}

// Result is the outcome of a finished statement.
type Result struct {
	// Tag is the engine's completion tag, for example "UPDATE 3".
	Tag string `json:"tag"`
	// RowsAffected is the number of rows the statement changed, or -1 when not
	// reported.
	RowsAffected int64 `json:"rowsAffected"`
}

// ErrUnknownDriver is returned by Lookup for an unregistered name.
var ErrUnknownDriver = errors.New("driver: unknown driver")
