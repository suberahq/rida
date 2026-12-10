package driver

import (
	"errors"
	"regexp"
)

// typeName is what a type written by the user may look like: words, an
// optional precision and array brackets ("int", "numeric(12,2)",
// "timestamp with time zone", "text[]"), and nothing that ends the
// statement or the clause around it.
var typeName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_ .]*(\(\s*\d+\s*(,\s*\d+\s*)?\))?(\s*\[\d*\])*$`)

// ValidTypeName reports whether typ can be used as a type in SQL Rida
// writes. Empty is not valid.
func ValidTypeName(typ string) bool { return typeName.MatchString(typ) }

// TableStructure is what the structure editor shows of a table: its columns
// with their keys and checks, and its indexes, constraints and triggers.
type TableStructure struct {
	Columns     []StructColumn     `json:"columns"`
	Indexes     []StructIndex      `json:"indexes"`
	Constraints []StructConstraint `json:"constraints"`
	Triggers    []StructTrigger    `json:"triggers"`
	// Views are the views that read the table.
	Views []string `json:"views"`
	// RowEstimate is the planner's count, or -1 when never analyzed.
	RowEstimate int64 `json:"rowEstimate"`
}

// StructColumn is one column as the structure editor shows it.
type StructColumn struct {
	Name string `json:"name"`
	// Type is as the engine writes it: "numeric(12,2)", "timestamp with time zone".
	Type string `json:"type"`
	// Default is the default expression as SQL, empty for none.
	Default string `json:"default"`
	NotNull bool   `json:"notNull"`
	// Identity is "always" or "by default" for identity columns; Generated is
	// the expression of a generated column. Neither is edited here.
	Identity  string `json:"identity"`
	Generated string `json:"generated"`
	// Keys are the keys and checks the column takes part in, in words:
	// "pk", "fk → customers.id", "unique", "check".
	Keys []string `json:"keys"`
	// Views are the views that read this column.
	Views []string `json:"views"`
	// Choices are the values the column allows, from an enum type or a
	// check constraint such as status IN ('a', 'b'); empty when any.
	Choices []string `json:"choices"`
	// Checks name the check constraints that read the column.
	Checks []string `json:"checks"`
}

type StructIndex struct {
	Name       string `json:"name"`
	Definition string `json:"definition"`
	Primary    bool   `json:"primary"`
	Unique     bool   `json:"unique"`
	// Valid is false for an index left unfinished by a failed CREATE INDEX
	// CONCURRENTLY.
	Valid     bool  `json:"valid"`
	SizeBytes int64 `json:"sizeBytes"`
}

type StructConstraint struct {
	Name string `json:"name"`
	// Kind is "primary key", "foreign key", "unique", "check" or "exclusion".
	Kind       string `json:"kind"`
	Definition string `json:"definition"`
	// Validated is false for a constraint added NOT VALID and not checked since.
	Validated bool `json:"validated"`
}

type StructTrigger struct {
	Name       string `json:"name"`
	Definition string `json:"definition"`
	Enabled    bool   `json:"enabled"`
}

// ColumnChange is one edit to a table's columns. Name is the column as it
// is, empty for a new one. For an existing column, the other fields are what
// it should become; those equal to the column's now change nothing.
type ColumnChange struct {
	Name    string `json:"name"`
	NewName string `json:"newName"`
	Type    string `json:"type"`
	// Default is an SQL expression, such as 'pending' or now(); empty drops
	// the default.
	Default string `json:"default"`
	NotNull bool   `json:"notNull"`
	Drop    bool   `json:"drop"`
}

// StructurePlan is what applying a set of column changes would run, and what
// that would cost the table and the sessions using it.
type StructurePlan struct {
	// Statements run in order, in one transaction.
	Statements []string `json:"statements"`
	// Rewrites is true when the table is copied in full, holding its lock all
	// the while; Scans is true when it is read in full to check a constraint.
	Rewrites bool `json:"rewrites"`
	Scans    bool `json:"scans"`
	// Lock says what other sessions wait for, in words.
	Lock string `json:"lock"`
	// Warnings are reasons the change may fail or surprise: a view that reads
	// a dropped column, a NOT NULL column added without a default.
	Warnings []string `json:"warnings"`
	// Summary counts the changes in words: "1 column added, 1 changed".
	Summary string `json:"summary"`
	// Runs says how the statements run, when not in one transaction:
	// "Changes run as one ALTER TABLE: all of them, or none."
	Runs string `json:"runs"`
}

var (
	// ErrNoChanges is returned for a set of changes that changes nothing.
	ErrNoChanges = errors.New("driver: nothing to change")
	// ErrTableBusy is returned when another session holds the table and the
	// change gave up waiting for it. Nothing was changed.
	ErrTableBusy = errors.New("another session is using the table, so the change gave up waiting for it; nothing was changed")
)
