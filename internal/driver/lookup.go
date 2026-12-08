package driver

import (
	"context"
	"time"
)

// LookupConn is a Conn that reads a few rows at once and keeps nothing,
// for small searches such as finding the row a foreign key points at.
type LookupConn interface {
	Conn
	// Lookup reads at most sel.Limit rows matching sel, in a read-only
	// transaction with a short time limit, values as text and nil for
	// NULL. It returns ErrInTransaction inside a transaction, since a
	// search that fails would abort it.
	Lookup(ctx context.Context, sel Select) ([]Column, [][]*string, error)
}

// ReadOnlyConn is a Conn that runs one statement in a read-only
// transaction, for a model's questions about the data.
type ReadOnlyConn interface {
	Conn
	// QueryReadOnly runs sql, a single statement with args bound to its
	// placeholders, in a read-only transaction that ends after timeout, and
	// keeps at most maxRows rows; truncated says there were more. Values are
	// text, nil for NULL. It returns ErrInTransaction inside a transaction.
	QueryReadOnly(ctx context.Context, sql string, args []any, maxRows int, timeout time.Duration) (cols []Column, rows [][]*string, truncated bool, err error)
}
