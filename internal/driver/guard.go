package driver

import (
	"context"
	"time"
)

// GuardConn is a Conn that can hold statements to a policy: it runs a
// write inside a transaction that can still be undone, and makes the
// session read-only.
type GuardConn interface {
	Conn
	// InTransaction says whether the session is inside a transaction.
	InTransaction() bool
	// SetReadOnly makes the session's later transactions read-only, or
	// not. It must be called outside a transaction.
	SetReadOnly(ctx context.Context, on bool) error
	// Guard begins what a write runs inside: a transaction, or a savepoint
	// in the session's own transaction. timeout, when above 0, cancels the
	// statement on the server; it applies only to a transaction Guard
	// began.
	Guard(ctx context.Context, timeout time.Duration) (Guarded, error)
}

// ReadOnlySetter is a Conn that can make its session refuse writes. A
// GuardConn is one; so is a Conn of an engine without transactions that
// has a setting for it.
type ReadOnlySetter interface {
	Conn
	// SetReadOnly makes the session refuse writes from its next
	// statement, or allows them again.
	SetReadOnly(ctx context.Context, on bool) error
}

// Guarded is a write in progress, kept or undone at its end. Rollback
// after it ended does nothing.
type Guarded interface {
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}
