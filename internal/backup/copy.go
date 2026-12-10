package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// CopyJob is a backup an engine takes itself, as a copy of the database.
type CopyJob struct {
	Options Options
	// Meta is recorded beside the copy; RunCopy fills in the times and
	// what verifying found.
	Meta Meta
	// Copy writes the copy to path, reporting the bytes written.
	Copy func(ctx context.Context, path string, progress func(bytes int64)) error
	// Check reads a copy back.
	Check func(ctx context.Context, path string) error
}

// RunCopy takes a copy backup, reporting progress as the engine does. A
// copy stopped or failed leaves nothing behind.
func RunCopy(ctx context.Context, j CopyJob, progress func(Progress)) (Result, error) {
	o := j.Options
	if o.Format != FormatCopy {
		return Result{}, errors.New("this database is backed up as a copy")
	}
	if err := o.Check(); err != nil {
		return Result{}, err
	}
	path, err := o.Path()
	if err != nil {
		return Result{}, err
	}
	if _, err := os.Lstat(path); err == nil {
		return Result{}, ErrExists
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return Result{}, err
	}
	part := path + partSuffix
	clean := func() {
		// An engine may leave a journal beside the file it wrote.
		for _, p := range []string{part, part + "-journal", part + "-wal", part + "-shm"} {
			_ = os.Remove(p)
		}
	}
	clean()
	started := time.Now()
	progress(Progress{Stage: StageDumping})
	if err := j.Copy(ctx, part, func(n int64) { progress(Progress{Stage: StageDumping, Bytes: n}) }); err != nil {
		clean()
		if ctx.Err() != nil {
			return Result{}, ErrCancelled
		}
		return Result{}, err
	}
	took := time.Since(started)
	if err := os.Rename(part, path); err != nil {
		clean()
		return Result{}, err
	}
	clean()

	var warning string
	m := j.Meta
	m.Taken = started.UTC()
	m.DurationMs = took.Milliseconds()
	m.Options = o
	if o.Verify && j.Check != nil {
		progress(Progress{Stage: StageVerifying, Bytes: size(path)})
		err := j.Check(ctx, path)
		switch {
		case ctx.Err() != nil:
			// Stopped while reading back: the copy itself is whole.
		case err != nil:
			m.Verified = VerifyFailed
			warning = "Reading the backup back failed: " + err.Error()
		default:
			m.Verified = VerifyPassed
		}
	}
	if err := WriteMeta(path, m); err != nil {
		warning = "The backup is saved, but Rida could not keep its notes beside it: " + err.Error()
	}
	info, err := Describe(path)
	if err != nil {
		return Result{}, err
	}
	return Result{Info: info, Warning: warning}, nil
}
