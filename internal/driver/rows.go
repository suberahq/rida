package driver

import (
	"errors"
	"fmt"
)

// RowChangeKind is what a RowChange does to a table.
type RowChangeKind string

const (
	RowInsert RowChangeKind = "insert"
	RowUpdate RowChangeKind = "update"
	RowDelete RowChangeKind = "delete"
)

// RowChange is one edit to one row of a table, with values as text, the way
// the grid shows them. A nil value is NULL.
type RowChange struct {
	Kind RowChangeKind `json:"kind"`
	// Key holds the row's primary key values as read, for an update or a
	// delete.
	Key map[string]string `json:"key"`
	// Values are the new values by column. For an insert, columns left out
	// take their default; for an update, only changed columns are given.
	Values map[string]*string `json:"values"`
	// Original is the row as it was read, for an update or a delete. The
	// change applies only if the row still holds these values in the columns
	// it changes (an update) or in every column (a delete), so an edit never
	// overwrites someone else's.
	Original map[string]*string `json:"original"`
}

// RowProblem is a reason a change would fail, found before anything is
// sent: a value of the wrong type, a NULL in a NOT NULL column, a broken
// check constraint or a foreign key that points nowhere.
type RowProblem struct {
	// Change is the change's index in the list checked.
	Change int `json:"change"`
	// Column is the column at fault, or empty for the row as a whole.
	Column  string `json:"column"`
	Message string `json:"message"`
}

// RowsPlan is what committing a list of row changes would run, and what it
// would set off.
type RowsPlan struct {
	// Statements are the changes as SQL, one per change, with the values
	// written in as literals for reading and copying. What runs binds them.
	Statements []string     `json:"statements"`
	Problems   []RowProblem `json:"problems"`
	// Triggers are the triggers that fire, in words: "orders_touch (before
	// update)".
	Triggers []string `json:"triggers"`
	// Effects are what a change does to other tables: "Also deletes 2 rows
	// in order_items (ON DELETE CASCADE)".
	Effects []string `json:"effects"`
}

// RowsResult is what committing row changes did.
type RowsResult struct {
	Plan RowsPlan `json:"plan"`
	// Undo are statements that put the rows back as they were, newest change
	// first.
	Undo []string `json:"undo"`
	// Applied are the changes as the database keeps them, in commit order:
	// an insert's key as given, and the values set as stored ("12.50" for
	// "12.5"); a delete's Values are what an insert can put back. Rida keeps
	// them to undo the commit later.
	Applied []RowChange `json:"-"`
	// UndoFile is where the app kept the undo script, when the
	// connection's policy asks for one; the driver leaves it empty.
	UndoFile string `json:"undoFile"`
}

var (
	// ErrNoPrimaryKey is returned for a table without a primary key, whose
	// rows Rida cannot tell apart to change one.
	ErrNoPrimaryKey = errors.New("this table has no primary key, so Rida cannot tell its rows apart to change one")
	// ErrRowChanged is returned when a row was changed or deleted by someone
	// else since it was read.
	ErrRowChanged = errors.New("the row was changed or deleted since it was read; nothing was saved")
	// ErrRowProblems is returned when a commit is asked for with problems
	// still open.
	ErrRowProblems = errors.New("the changes have problems to fix first; nothing was saved")
)

// RowError is an error from one change of a commit. Nothing was saved,
// unless Saved says otherwise.
type RowError struct {
	Change int
	Err    error
	// Saved counts the changes before it that stay made, on a database
	// without transactions; RowsResult.Applied and Undo hold them.
	Saved int
}

func (e *RowError) Error() string {
	if e.Saved > 0 {
		return fmt.Sprintf("change %d: %v. The database has no transactions, so the %d before it were saved", e.Change+1, e.Err, e.Saved)
	}
	return fmt.Sprintf("change %d: %v", e.Change+1, e.Err)
}
func (e *RowError) Unwrap() error { return e.Err }
