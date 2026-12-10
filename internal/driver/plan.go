package driver

import (
	"context"
	"time"
)

// ExplainConn is a Conn that shows how the database runs a statement.
type ExplainConn interface {
	Conn
	// Explain plans sql, a single statement, with args bound. With analyze
	// it also runs it, in a read-only transaction that ends after timeout,
	// to measure each step; a statement that writes is planned only, and
	// Plan.NotRun says so. It returns ErrInTransaction inside a
	// transaction.
	Explain(ctx context.Context, sql string, args []any, analyze bool, timeout time.Duration) (Plan, error)
}

// Plan is how the database runs a statement, step by step.
type Plan struct {
	Root PlanNode `json:"root"`
	// Analyzed is true when the statement ran, so times and row counts are
	// measured; otherwise they are the planner's estimates.
	Analyzed bool `json:"analyzed"`
	// NotRun says why a statement was planned without running, when
	// running was asked for.
	NotRun      string  `json:"notRun"`
	PlanningMs  float64 `json:"planningMs"`
	ExecutionMs float64 `json:"executionMs"`
	TotalCost   float64 `json:"totalCost"`
	// RowsRead is how many rows the scans read, kept or not; measured only.
	RowsRead float64 `json:"rowsRead"`
	// Slowest is the step with the largest share.
	Slowest string `json:"slowest"`
	// NoShares is true when the engine neither costs nor times its steps,
	// as SQLite: each Share is 0, and the steps are only listed.
	NoShares bool `json:"noShares"`
	// Unit names what the statement reads and returns, such as
	// "documents"; empty for rows.
	Unit string `json:"unit"`
	// Checks says what the plan check looks for, when the engine's
	// checks differ from the usual ones.
	Checks   string        `json:"checks"`
	Findings []PlanFinding `json:"findings"`
	// Raw is the plan as the engine wrote it.
	Raw string `json:"raw"`
}

// PlanNode is one step of a plan.
type PlanNode struct {
	// Op is the engine's name for the step, such as "Seq Scan".
	Op string `json:"op"`
	// Label names the step for people: "Seq Scan on orders".
	Label string `json:"label"`
	// Detail says what it does: rows kept, a join or sort key.
	Detail   string  `json:"detail"`
	Relation string  `json:"relation"`
	Schema   string  `json:"schema"`
	Index    string  `json:"index"`
	Cond     string  `json:"cond"`
	EstRows  float64 `json:"estRows"`
	Rows     float64 `json:"rows"`
	Loops    float64 `json:"loops"`
	// Removed is how many rows a filter read and dropped, over all loops.
	Removed   float64 `json:"removed"`
	TotalCost float64 `json:"totalCost"`
	// TotalMs includes the steps below; SelfMs is this step's own time.
	TotalMs float64 `json:"totalMs"`
	SelfMs  float64 `json:"selfMs"`
	// Share is this step's part, 0 to 1, of the time when measured, of the
	// cost otherwise.
	Share    float64    `json:"share"`
	Notes    []string   `json:"notes"`
	Children []PlanNode `json:"children"`
}

// PlanFinding is something in a plan worth a look, with a fix to review.
type PlanFinding struct {
	// Severity is "warn" or "info".
	Severity string `json:"severity"`
	Title    string `json:"title"`
	Detail   string `json:"detail"`
	// SQL is a statement that may help, for the user to review and run;
	// empty when there is none.
	SQL string `json:"sql"`
}
