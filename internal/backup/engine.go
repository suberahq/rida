package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// EngineJob is a backup the engine takes itself, over Rida's own
// connection: a copy of the database (FormatCopy), or a script of its
// statements (FormatPlain).
type EngineJob struct {
	Options Options
	// Meta is recorded beside the backup; RunEngine fills in the times
	// and what verifying found.
	Meta Meta
	// Write writes the backup to path, which does not exist, reporting
	// how far it has got.
	Write func(ctx context.Context, path string, progress func(Progress)) error
	// Check reads a backup back.
	Check func(ctx context.Context, path string) error
}

// RunEngine takes a backup the engine writes itself, reporting progress
// as it goes. A backup stopped or failed leaves nothing behind.
func RunEngine(ctx context.Context, j EngineJob, progress func(Progress)) (Result, error) {
	o := j.Options
	if o.Format != FormatCopy && o.Format != FormatPlain {
		return Result{}, errors.New("an engine writes a copy or a script")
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
	if err := j.Write(ctx, part, func(p Progress) { p.Stage = StageDumping; progress(p) }); err != nil {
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
