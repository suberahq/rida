package driver

import "context"

// CopyConn is a connection whose database Rida backs up and restores by
// copying it whole, with the engine's own means rather than outside
// tools. Capabilities.Copy reports it; Info.BackupExt names the file.
type CopyConn interface {
	// CopyTo writes a consistent copy of the database to path, which does
	// not exist, reporting the bytes written so far.
	CopyTo(ctx context.Context, path string, progress func(bytes int64)) error
	// CheckCopy reads the copy at path back, saying what is wrong with it.
	CheckCopy(ctx context.Context, path string) error
	// RestoreFrom replaces everything in the database with the copy at
	// path, all at once, reporting how far it has got.
	RestoreFrom(ctx context.Context, path string, progress func(done, total int64)) error
}
