package driver

import (
	"context"
	"io"
)

// DumpConn is a connection that backs its database up as a script of the
// engine's own statements, written over the connection with no outside
// tools, and restores a script by running it. Capabilities.Dump reports
// it; the script ends in ".sql".
type DumpConn interface {
	// Dump writes the database as a script, seen as it was at one moment.
	Dump(ctx context.Context, w io.Writer, o DumpOptions, progress func(DumpProgress)) error
	// ReadDump reads a script through without running it.
	ReadDump(ctx context.Context, r io.Reader) (DumpSummary, error)
	// Load runs a script's statements on the connection's database, one
	// by one, stopping at the first that fails.
	Load(ctx context.Context, r io.Reader, progress func(LoadProgress)) error
	// Size is about how much space the database takes; -1 when not known.
	Size(ctx context.Context) (int64, error)
	// Database is the name of the database the connection is on, as a
	// restore into it asks to type.
	Database(ctx context.Context) (string, error)
}

// DatabaseMaker is a DumpConn whose server makes databases, so a script
// can be restored into a new one.
type DatabaseMaker interface {
	// Databases are the server's databases, to keep a new name new.
	Databases(ctx context.Context) ([]string, error)
	// CreateDatabase makes an empty database like this one, to load a
	// script into; DropDatabase removes one, as when such a load fails.
	CreateDatabase(ctx context.Context, name string) error
	DropDatabase(ctx context.Context, name string) error
}

// DumpOptions say what a dump holds.
type DumpOptions struct {
	// Tables are the tables to dump, as schema.name; none is the whole
	// database, its views and routines included.
	Tables []string
	// Data writes the rows; without it only the structure, for an
	// engine whose Info.DumpStructure is set.
	Data bool
	// ExcludeData are tables whose rows are left out, by name; * matches
	// any run of characters.
	ExcludeData []string
}

// DumpProgress is how far a dump has got: the table it is on, as the
// Done-th of Total, and the rows of it written so far.
type DumpProgress struct {
	Table string
	Done  int
	Total int
	Rows  int64
}

// DumpSummary is what a script holds.
type DumpSummary struct {
	Statements int
	// From is the version of the server the script came from, when it
	// says.
	From string
	// Tables are those it makes, in its order, with the rows it inserts.
	Tables []DumpTable
	// Counts are how many it makes of each kind, as "VIEW": 2.
	Counts map[string]int
	// Complete is true when it ends as a whole dump does, not cut short.
	Complete bool
	// Problem says why it cannot be restored here, as for a script that
	// switches to another database.
	Problem string
}

// DumpTable is a table a script makes.
type DumpTable struct {
	Name string
	Rows int64
}

// LoadProgress is how far a load has got: the statements run, and the
// table the last was on.
type LoadProgress struct {
	Statements int
	Table      string
}
