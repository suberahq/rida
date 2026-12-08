package driver

import "context"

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
