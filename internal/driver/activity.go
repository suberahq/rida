package driver

import (
	"context"
	"errors"
)

// ServerSession is one session on the server, for the activity monitor.
// Durations are in milliseconds, -1 when unknown.
type ServerSession struct {
	PID int32 `json:"pid"`
	// Ref is the engine's own name for the session or query, when it is
	// not PID: ClickHouse numbers no sessions, so Rida numbers its
	// running queries, and Ref is the query's ID.
	Ref         string `json:"ref"`
	User        string `json:"user"`
	Application string `json:"application"`
	Client      string `json:"client"`
	Database    string `json:"database"`
	// Kind is the engine's name for the process, such as "client backend"
	// or "autovacuum worker".
	Kind string `json:"kind"`
	// Client is true for a session a client opened, as opposed to one of
	// the server's own workers.
	ClientSession bool `json:"clientSession"`
	// State is "active", "idle", "idle in transaction" or "idle in
	// transaction (aborted)", or the engine's word for another state.
	State string `json:"state"`
	// WaitingLock is true while the session waits for a lock another holds.
	WaitingLock bool   `json:"waitingLock"`
	WaitEvent   string `json:"waitEvent"`
	// Query is the statement running, or the last one when idle. Hidden is
	// true when the user may not see it.
	Query   string `json:"query"`
	Hidden  bool   `json:"hidden"`
	QueryMs int64  `json:"queryMs"`
	StateMs int64  `json:"stateMs"`
	XactMs  int64  `json:"xactMs"`
	// BlockedBy are the sessions holding the lock this one waits for.
	BlockedBy []int32 `json:"blockedBy"`
	// Locks are the locks the session holds or waits for on tables and
	// rows, leaving out the catalogs.
	Locks []SessionLock `json:"locks"`
}

// SessionLock is a lock a session holds, or waits for when not Granted.
type SessionLock struct {
	// Kind is "table", "row" or "transaction".
	Kind string `json:"kind"`
	// Relation names the table, schema-qualified; empty for a transaction,
	// or for a table in another database.
	Relation string `json:"relation"`
	// Mode is the lock mode in words, such as "row exclusive".
	Mode    string `json:"mode"`
	Granted bool   `json:"granted"`
}

// Activity is every session on the server, as one connection sees them,
// leaving out that connection's own.
type Activity struct {
	Sessions []ServerSession `json:"sessions"`
	// Truncated is true when there were more sessions than were read.
	Truncated bool `json:"truncated"`
	// NoCancel and NoEnd say why the engine cannot cancel a session's
	// statement, or end a session, when it cannot.
	NoCancel string `json:"noCancel"`
	NoEnd    string `json:"noEnd"`
}

// ErrSessionGone is returned when acting on a session that has ended.
var ErrSessionGone = errors.New("that session has already ended")

// ActivityConn is a Conn that can list the server's sessions, and stop
// their statements or end them. Capabilities.Activity reports it.
type ActivityConn interface {
	Conn
	// Activity lists the server's sessions.
	Activity(ctx context.Context) (Activity, error)
	// CancelStatement stops the statement a session runs; the session
	// stays. It returns ErrSessionGone when there is no such session.
	CancelStatement(ctx context.Context, pid int32) error
	// EndSession closes a session, which rolls back its open transaction.
	// It returns ErrSessionGone when there is no such session.
	EndSession(ctx context.Context, pid int32) error
}
