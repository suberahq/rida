package driver

import (
	"context"
	"errors"
	"time"
)

// ImportOnMatch is what an import does with a row whose key matches a row
// already in the table.
type ImportOnMatch string

const (
	ImportSkip   ImportOnMatch = "skip"
	ImportUpdate ImportOnMatch = "update"
	ImportStop   ImportOnMatch = "stop"
)

// ImportRows are rows to add to a table, with values as text. A nil value
// is NULL; columns left out take their defaults.
type ImportRows struct {
	Columns []string      `json:"columns"`
	Rows    [][]*string   `json:"rows"`
	OnMatch ImportOnMatch `json:"onMatch"`
}

// ImportCheck is what importing rows would do, found without changing
// anything. Rows are counted from 0, in the order given.
type ImportCheck struct {
	// Problems are rows that would fail: a value of the wrong type, a NULL
	// where none is allowed, a broken check or a foreign key that points
	// nowhere. Change is the row.
	Problems []RowProblem
	// Missing are columns that need a value, have no default, and are not
	// imported: every row would fail.
	Missing []string
	// Match are the columns of the primary key or unique constraint that
	// tell whether a row is already in the table; none when no such key is
	// imported whole.
	Match []string
	// Duplicates maps a row to the earlier row with the same Match values.
	Duplicates map[int]int
	// Existing maps a row to the key of the row already in the table with
	// its Match values, as "id 9921".
	Existing map[int]string
	// Triggers are the triggers that fire, in words.
	Triggers []string
	// Preview is the first rows without problems as the table would store
	// them, one value per column.
	Preview [][]*string
	// NoUndo says why the engine cannot undo an import, and what a
	// failure leaves; empty when it keeps an undo script.
	NoUndo string
}

// ImportOptions say how to write the rows.
type ImportOptions struct {
	// OneTransaction commits all the rows or none; otherwise each batch
	// commits alone, and a failure keeps the batches before it.
	OneTransaction bool
	// LockWait bounds waiting for a lock another session holds.
	LockWait time.Duration
}

// ImportResult is what an import did.
type ImportResult struct {
	Check ImportCheck
	// Added and Updated are the rows written.
	Added, Updated []int
	// Conflicts are rows skipped at write time because a matching row was
	// there, though the check did not find one: another session added it.
	Conflicts []int
	// Statement is the statement that wrote each batch, without values.
	Statement string
	// Undo deletes the added rows and puts updated ones back.
	Undo []string
	// Failed is the error that stopped the import, and FailedRows the rows
	// it left unwritten; rows written before it stay when the import was
	// not one transaction.
	Failed     error
	FailedRows []int
}

// ImportConn is a connection that can import rows into a table.
type ImportConn interface {
	CheckImport(ctx context.Context, o Object, rows ImportRows) (ImportCheck, error)
	ApplyImport(ctx context.Context, o Object, rows ImportRows, opts ImportOptions) (ImportResult, error)
}

var (
	// ErrImportMissing is returned when a column that needs a value is not
	// imported.
	ErrImportMissing = errors.New("a column that needs a value is not imported")
	// ErrImportMatches is returned for an import asked to stop at rows
	// already in the table, when there are some.
	ErrImportMatches = errors.New("some rows are already in the table; nothing was imported")
	// ErrImportNothing is returned when no row is left to write.
	ErrImportNothing = errors.New("no rows are left to import")
)
