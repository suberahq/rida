package driver

import (
	"context"
	"errors"
	"time"
)

// ChangeKind is what a schema change does.
type ChangeKind string

const (
	ChangeCreateIndex ChangeKind = "create-index"
	ChangeDropIndex   ChangeKind = "drop-index"
	ChangeReindex     ChangeKind = "reindex"
	ChangeAlterTable  ChangeKind = "alter-table"
	// ChangeOther is a schema change Rida does not look into, such as
	// CREATE VIEW. Only its lock and rollback are unknown.
	ChangeOther ChangeKind = "other"
)

// Level is how a check came out: "ok", "warn" or "bad".
type Level string

const (
	LevelOK   Level = "ok"
	LevelWarn Level = "warn"
	LevelBad  Level = "bad"
)

// ChangeEdit is something Rida changed in a statement to make it safer.
type ChangeEdit struct {
	// What is the change in a few words: "Added CONCURRENTLY".
	What string `json:"what"`
	// Why says what it avoids.
	Why string `json:"why"`
}

// ChangeCheck is one line of a change's safety checks.
type ChangeCheck struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	Level Level  `json:"level"`
}

// ChangeNote is a warning or advice about a change, as a card.
type ChangeNote struct {
	Title  string `json:"title"`
	Detail string `json:"detail"`
	Level  Level  `json:"level"`
}

// EffectQuery is a query to plan before and after a change.
type EffectQuery struct {
	// Label names it: a saved query's name, or its first line.
	Label string `json:"label"`
	SQL   string `json:"sql"`
}

// QueryEffect is a query's planned cost before and after a change, -1
// when the planner could not say.
type QueryEffect struct {
	Label  string  `json:"label"`
	SQL    string  `json:"sql"`
	Before float64 `json:"before"`
	After  float64 `json:"after"`
}

// EffectMethod is how the effect on queries was measured.
type EffectMethod string

const (
	// EffectNone: not measured. EffectNote says why and what would.
	EffectNone EffectMethod = ""
	// EffectHypothetical: with the hypopg extension, which plans with an
	// index that does not exist, or hides one that does. Nothing is built.
	EffectHypothetical EffectMethod = "hypothetical"
	// EffectTrial: the change was made inside a transaction that was
	// rolled back, holding its lock meanwhile.
	EffectTrial EffectMethod = "trial"
)

// ChangeOptions says how to review a change.
type ChangeOptions struct {
	// Production makes Rida choose the forms that do not block others,
	// whatever the table's size.
	Production bool `json:"production"`
	// AsWritten keeps the statement as given, with no safer form.
	AsWritten bool `json:"asWritten"`
	// Queries are planned before and after, to show the change's effect.
	Queries []EffectQuery `json:"queries"`
	// Trial measures the effect by making the change in a transaction that
	// is rolled back, where no hypothetical index can be used.
	Trial bool `json:"trial"`
}

// ChangeReview is what Rida found out about a schema change without making it.
type ChangeReview struct {
	// Statement is what would run: the one given or Rida's safer form,
	// which Edits describe.
	Statement string       `json:"statement"`
	Original  string       `json:"original"`
	Edits     []ChangeEdit `json:"edits"`
	Kind      ChangeKind   `json:"kind"`
	// Summary says what it does: "Add an index to orders".
	Summary string `json:"summary"`
	// Schema and Table name the table it changes, when known.
	Schema string `json:"schema"`
	Table  string `json:"table"`
	// Index names the index it creates, drops or rebuilds.
	Index string `json:"index"`
	// InTransaction is false for a statement that cannot run in one,
	// such as CREATE INDEX CONCURRENTLY.
	InTransaction bool `json:"inTransaction"`
	// Rollback undoes it; empty when nothing can, which RollbackNote says.
	Rollback     string        `json:"rollback"`
	RollbackNote string        `json:"rollbackNote"`
	Checks       []ChangeCheck `json:"checks"`
	Notes        []ChangeNote  `json:"notes"`
	// Blocked says why it cannot run as it is, such as an index name
	// already taken; empty when it can.
	Blocked string `json:"blocked"`
	// Indexes is how many indexes the table has now, -1 when unknown;
	// IndexesAfter is how many it will have.
	Indexes      int           `json:"indexes"`
	IndexesAfter int           `json:"indexesAfter"`
	Effects      []QueryEffect `json:"effects"`
	EffectMethod EffectMethod  `json:"effectMethod"`
	// EffectNote says how the effect was measured, or why it was not.
	EffectNote string `json:"effectNote"`
	// CanTrial is true when the effect can be measured with a rolled-back
	// trial, and TrialLock says what that blocks meanwhile.
	CanTrial  bool   `json:"canTrial"`
	TrialLock string `json:"trialLock"`
}

// ChangeRun is how a reviewed change ran.
type ChangeRun struct {
	Ms int64 `json:"ms"`
	// Invalid names an index a failed or stopped concurrent build left
	// behind, which should be dropped; empty when none.
	Invalid string `json:"invalid"`
}

// ChangeProgress is how far a running index build is; Phase is empty when
// none runs on the table.
type ChangeProgress struct {
	Phase string `json:"phase"`
	// Done and Total count blocks or rows in the phase, 0 when unknown.
	Done  int64 `json:"done"`
	Total int64 `json:"total"`
}

// ChangeConn is a Conn that can review and make schema changes.
type ChangeConn interface {
	Conn
	// ReviewChange reads what a change would do, without making it.
	ReviewChange(ctx context.Context, sql string, opts ChangeOptions) (ChangeReview, error)
	// RunChange makes a change ReviewChange returned, as its Statement
	// says: in a transaction or not. A table lock is waited for at most
	// lockWait.
	RunChange(ctx context.Context, statement string, lockWait time.Duration) (ChangeRun, error)
	// ChangeProgress reads how far an index build on a table is.
	ChangeProgress(ctx context.Context, schema, table string) (ChangeProgress, error)
	// LeftInvalid names the invalid index a failed concurrent build of
	// statement left behind, or "" when there is none.
	LeftInvalid(ctx context.Context, statement string) (string, error)
}

var (
	// ErrNotSchemaChange is returned for a statement that changes no
	// schema, such as a SELECT or an UPDATE.
	ErrNotSchemaChange = errors.New("this is not a schema change; run it in a query tab")
	// ErrManyStatements is returned for more than one statement.
	ErrManyStatements = errors.New("review one statement at a time")
)
