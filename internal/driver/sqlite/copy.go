package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	sqlite "modernc.org/sqlite"
)

// A backup is a copy of the file made with SQLite's online backup, which
// copies pages while other connections keep reading and writing; a page
// written meanwhile starts the copy again, so it is consistent.

// copyStep is how many pages one backup step copies.
const copyStep = 1024

type backuper interface {
	NewBackup(dst string) (*sqlite.Backup, error)
	NewRestore(src string) (*sqlite.Backup, error)
}

// CopyTo copies the database to path with SQLite's online backup.
func (c *sqliteConn) CopyTo(ctx context.Context, path string, progress func(int64)) error {
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("%s is already there", path)
	}
	return c.conn.Raw(func(dc any) error {
		b, ok := dc.(backuper)
		if !ok {
			return errors.New("this SQLite cannot copy a database")
		}
		bk, err := b.NewBackup(path)
		if err != nil {
			return err
		}
		return step(ctx, bk, func(int64, int64) {
			if st, err := os.Stat(path); err == nil {
				progress(st.Size())
			}
		})
	})
}

// step runs a backup to the end, or until ctx is done.
func step(ctx context.Context, bk *sqlite.Backup, tick func(done, total int64)) error {
	var n int64
	for {
		if err := ctx.Err(); err != nil {
			_ = bk.Finish()
			return err
		}
		more, err := bk.Step(copyStep)
		if err != nil {
			_ = bk.Finish()
			return err
		}
		n += copyStep
		tick(n, -1)
		if !more {
			return bk.Finish()
		}
	}
}

// openCopy opens a copy read-only.
func openCopy(path string) (*sql.DB, error) {
	q := url.Values{}
	q.Set("mode", "ro")
	return sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}).String())
}

// CheckCopy reads a copy back with quick_check.
func (c *sqliteConn) CheckCopy(ctx context.Context, path string) error {
	db, err := openCopy(path)
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "PRAGMA quick_check(10)")
	if err != nil {
		if strings.Contains(err.Error(), "not a database") {
			return errors.New("it is not an SQLite database")
		}
		return err
	}
	defer rows.Close()
	var problems []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return err
		}
		if line != "ok" {
			problems = append(problems, line)
		}
	}
	if err := rows.Err(); err != nil {
		if strings.Contains(err.Error(), "not a database") {
			return errors.New("it is not an SQLite database")
		}
		return err
	}
	if len(problems) > 0 {
		return errors.New("quick_check found it damaged: " + strings.Join(problems, "; "))
	}
	return nil
}

// RestoreFrom replaces the database with the copy at path in one step,
// so other connections see it as it was or as restored, never between.
func (c *sqliteConn) RestoreFrom(ctx context.Context, path string, progress func(done, total int64)) error {
	if c.InTransaction() {
		return errors.New("a transaction is open on this connection; commit or roll it back first")
	}
	if err := c.CheckCopy(ctx, path); err != nil {
		return err
	}
	var total int64
	if db, err := openCopy(path); err == nil {
		_ = db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&total)
		db.Close()
	}
	return c.conn.Raw(func(dc any) error {
		b, ok := dc.(backuper)
		if !ok {
			return errors.New("this SQLite cannot restore a database")
		}
		bk, err := b.NewRestore(path)
		if err != nil {
			return err
		}
		progress(0, total)
		if _, err := bk.Step(-1); err != nil {
			_ = bk.Finish()
			return err
		}
		if err := bk.Finish(); err != nil {
			return err
		}
		progress(total, total)
		return nil
	})
}
