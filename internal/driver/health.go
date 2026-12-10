package driver

import "context"

// HealthStatus is a health check's result.
type HealthStatus string

const (
	HealthPass    HealthStatus = "pass"
	HealthWarning HealthStatus = "warning"
	HealthFail    HealthStatus = "fail"
	// HealthSkipped is a check that does not apply, such as replication
	// lag on a server without replicas, or one that could not run.
	HealthSkipped HealthStatus = "skipped"
)

// HealthAction is what a check offers to do about what it found.
type HealthAction string

const (
	HealthActionNone HealthAction = ""
	// HealthActionActivity opens the activity monitor, where sessions
	// can be stopped.
	HealthActionActivity HealthAction = "activity"
	// HealthActionSQL opens the check's SQL in the query editor, to read
	// and run there.
	HealthActionSQL HealthAction = "sql"
	// HealthActionTables opens the tables the check names.
	HealthActionTables HealthAction = "tables"
)

// HealthItem is one thing a check found: a session, a table, an index
// or a sequence.
type HealthItem struct {
	// Schema and Name name the table, index or sequence; Table is the
	// table an index belongs to. PID is set instead for a session.
	Schema string `json:"schema"`
	Name   string `json:"name"`
	Table  string `json:"table"`
	PID    int32  `json:"pid"`
	// Detail says what is wrong with it, in words.
	Detail string `json:"detail"`
	// Bytes is its size, -1 when it does not apply.
	Bytes int64 `json:"bytes"`
}

// HealthCheck is one check's result. Each is a fixed query against the
// engine's statistics; the engine decides what passes.
type HealthCheck struct {
	ID     string       `json:"id"`
	Name   string       `json:"name"`
	Status HealthStatus `json:"status"`
	// Detail is the result in a sentence.
	Detail string `json:"detail"`
	// Items are what the check found, worst first.
	Items  []HealthItem `json:"items"`
	Action HealthAction `json:"action"`
	// ActionLabel is the action's button text.
	ActionLabel string `json:"actionLabel"`
	// SQL is what HealthActionSQL opens in the editor. It is never run
	// by the check.
	SQL string `json:"sql"`
	// About says what the check looks at and why it matters.
	About string `json:"about"`
}

// LargeTable is a table and its size with its indexes and TOAST.
type LargeTable struct {
	Schema string `json:"schema"`
	Name   string `json:"name"`
	Bytes  int64  `json:"bytes"`
	// Count is how many of Health.LargestUnit it holds, when the engine
	// measures tables that way and not in bytes.
	Count int64 `json:"count"`
}

// HealthFigure is one of the figures above the checks, as the engine
// words it.
type HealthFigure struct {
	Label string `json:"label"`
	Value string `json:"value"`
	Note  string `json:"note"`
}

// Health is a database's health checks and the figures above them.
// Numbers are -1 when unknown.
type Health struct {
	Engine        string `json:"engine"`
	DatabaseBytes int64  `json:"databaseBytes"`
	// Connections counts client sessions on the server; MaxConnections is
	// how many it allows ordinary users.
	Connections    int `json:"connections"`
	MaxConnections int `json:"maxConnections"`
	// CacheHit is the share of reads served from memory, 0 to 1.
	CacheHit float64 `json:"cacheHit"`
	// OldestXactMs is how long the oldest open transaction has run, and
	// LongXacts how many have run longer than the long-transaction mark.
	OldestXactMs int64 `json:"oldestXactMs"`
	LongXacts    int   `json:"longXacts"`
	// StatsSinceMs is how long the usage statistics have been gathered,
	// at least; usage checks need some history to say anything.
	StatsSinceMs int64         `json:"statsSinceMs"`
	Checks       []HealthCheck `json:"checks"`
	// Largest are the largest tables, largest first.
	Largest []LargeTable `json:"largest"`
	// SizeLabel, HitLabel and LargestLabel name DatabaseBytes, CacheHit
	// and Largest when the engine means something else by them, such as
	// Redis's memory in use; empty for the usual words.
	SizeLabel    string `json:"sizeLabel"`
	HitLabel     string `json:"hitLabel"`
	LargestLabel string `json:"largestLabel"`
	// LargestUnit, when set, says Largest counts these, such as
	// "objects", in each LargeTable's Count.
	LargestUnit string `json:"largestUnit"`
	// Figures, when set, are shown in place of the size, connections,
	// cache hit rate and oldest transaction, for an engine without them.
	Figures []HealthFigure `json:"figures"`
}

// HealthConn is a Conn that can run health checks. Capabilities.Health
// reports it.
type HealthConn interface {
	Conn
	// Health runs every check. A check that fails to run is skipped with
	// the reason; only a lost connection fails the call.
	Health(ctx context.Context) (Health, error)
}
