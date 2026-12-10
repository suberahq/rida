package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/backup"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

// An engine with Capabilities.Copy or Capabilities.Dump backs its
// database up itself, on a connection of the backup's own, with no
// outside tools: as a copy in its own file format, or as a script of its
// statements.

// engineBackup is the session's engine when it backs up by itself.
func (s *BackupService) engineBackup(sessionID string) (driver.Driver, driver.ConnConfig, bool) {
	name, cfg, err := s.mgr.ConnConfig(sessionID)
	if err != nil {
		return nil, cfg, false
	}
	d, err := driver.Lookup(name)
	if err != nil {
		return nil, cfg, false
	}
	caps := d.Capabilities()
	return d, cfg, caps.Copy || caps.Dump
}

// engineFormat is the one format an engine that backs up by itself
// writes.
func engineFormat(d driver.Driver) backup.Format {
	if d.Capabilities().Copy {
		return backup.FormatCopy
	}
	return backup.FormatPlain
}

// engineExt ends the engine's backup files.
func engineExt(d driver.Driver) string {
	if ext := d.Info().BackupExt; ext != "" {
		return ext
	}
	return ".sql"
}

// engineName is the engine and its version, as "MySQL 8.4.3".
func engineName(d driver.Driver, version string) string {
	if version == "" || strings.Contains(version, " ") {
		return version
	}
	return d.Info().Label + " " + version
}

// copyName is the database's name as screens show it: a file's name,
// without its folder, for an engine whose database is a file.
func copyName(d driver.Driver, cfg driver.ConnConfig) string {
	if d.Capabilities().File {
		return filepath.Base(driver.ExpandHome(cfg.Database))
	}
	return cfg.Database
}

// engineConn opens a connection of the backup's own, and reads the
// database's name, version and size.
func engineConn(ctx context.Context, d driver.Driver, cfg driver.ConnConfig) (driver.Conn, dbFacts, error) {
	f := dbFacts{database: copyName(d, cfg), size: -1}
	if d.Capabilities().File {
		if st, err := os.Stat(driver.ExpandHome(cfg.Database)); err == nil {
			f.size = st.Size()
		}
	}
	conn, err := d.Open(ctx, cfg)
	if err != nil {
		return nil, f, err
	}
	f.server = conn.ServerVersion()
	if dc, ok := conn.(driver.DumpConn); ok {
		if name, err := dc.Database(ctx); err == nil {
			f.database = name
		}
		if f.size < 0 {
			if n, err := dc.Size(ctx); err == nil {
				f.size = n
			}
		}
	}
	return conn, f, nil
}

// prepareEngine is Prepare for an engine that backs up by itself.
func (s *BackupService) prepareEngine(ctx context.Context, sessionID string, d driver.Driver, cfg driver.ConnConfig) (BackupPrep, error) {
	caps := d.Capabilities()
	prep := BackupPrep{Stamp: time.Now().Format("2006-01-02_1504"), Copy: caps.Copy, Script: !caps.Copy,
		Structure: !caps.Copy && d.Info().DumpStructure, Ext: engineExt(d), Note: d.Info().BackupNote}
	conn, f, err := engineConn(ctx, d, cfg)
	if err != nil {
		return prep, err
	}
	conn.Close(ctx)
	if f.database == "" {
		prep.Problem = "Choose a database for this connection to back up."
		return prep, nil
	}
	prep.Server, prep.Database, prep.DatabaseSize = f.server, f.database, f.size
	prep.Tool = backup.Tool{Version: engineName(d, f.server)}
	prep.Dir, prep.DirShown, err = backup.DefaultDir(store.ConnectionFolder(connectionName(s.history, sessionID)))
	return prep, err
}

// engineCommand is what history records for a backup an engine takes.
func engineCommand(o backup.Options) string {
	path, err := o.Path()
	if err != nil {
		path = o.FileName
	}
	what := "a copy of the database"
	if o.Format == backup.FormatPlain {
		what = "a script of the database"
		if len(o.Tables) > 0 {
			what = "a script of " + strings.Join(o.Tables, ", ")
		}
		if !o.Data {
			what += ", structure only"
		}
	}
	return "-- Backup: " + what + " to " + shownPath(path)
}

// counter counts the bytes written through it.
type counter struct {
	w io.Writer
	n int64
}

func (c *counter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// engineJob is the backup's Write and Check, by what the connection does.
func engineJob(conn driver.Conn, o backup.Options) (backup.EngineJob, error) {
	j := backup.EngineJob{Options: o}
	switch c := conn.(type) {
	case driver.CopyConn:
		j.Write = func(ctx context.Context, path string, progress func(backup.Progress)) error {
			return c.CopyTo(ctx, path, func(n int64) { progress(backup.Progress{Bytes: n}) })
		}
		j.Check = c.CheckCopy
	case driver.DumpConn:
		j.Write = func(ctx context.Context, path string, progress func(backup.Progress)) error {
			f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			w := &counter{w: f}
			err = c.Dump(ctx, w, driver.DumpOptions{Tables: o.Tables, Data: o.Data, ExcludeData: o.ExcludeData}, func(p driver.DumpProgress) {
				progress(backup.Progress{Table: p.Table, Done: p.Done, Total: p.Total, Bytes: w.n})
			})
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			return err
		}
		j.Check = func(ctx context.Context, path string) error {
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			sum, err := c.ReadDump(ctx, f)
			switch {
			case err != nil:
				return err
			case sum.Problem != "":
				return errors.New(sum.Problem)
			case !sum.Complete:
				return errors.New("it ends before the dump does")
			}
			return nil
		}
	default:
		return j, errors.New("Rida cannot back up this kind of database")
	}
	return j, nil
}

// runEngine takes a backup an engine writes itself; it is run like run.
func (s *BackupService) runEngine(ctx context.Context, id, sessionID string, d driver.Driver, cfg driver.ConnConfig, o backup.Options) {
	defer func() {
		s.mu.Lock()
		if r, ok := s.running[id]; ok {
			r.cancel()
			delete(s.running, id)
		}
		s.mu.Unlock()
	}()
	started := time.Now()
	elapsed := func() int64 { return time.Since(started).Milliseconds() }
	s.emit(BackupProgress{ID: id, State: "running", Stage: backup.StageDumping})

	var res backup.Result
	conn, f, err := engineConn(ctx, d, cfg)
	if err == nil {
		defer conn.Close(context.WithoutCancel(ctx))
		var j backup.EngineJob
		if j, err = engineJob(conn, o); err == nil {
			c, _ := s.history.connection(sessionID)
			j.Meta = backup.Meta{Connection: c.Name, Environment: string(c.Environment), Database: f.database,
				Server: f.server, Tool: engineName(d, f.server), DatabaseSize: f.size}
			res, err = backup.RunEngine(ctx, j, func(p backup.Progress) {
				s.emit(BackupProgress{ID: id, State: "running", Stage: p.Stage, Bytes: p.Bytes, Table: p.Table, ElapsedMs: elapsed()})
			})
		}
	}
	if err != nil && ctx.Err() != nil {
		err = backup.ErrCancelled
	}
	s.history.recordRun(sessionID, "Backup", engineCommand(o), started, 0, err)
	end := BackupProgress{ID: id, ElapsedMs: elapsed()}
	switch {
	case errors.Is(err, backup.ErrCancelled):
		end.State = "stopped"
	case err != nil:
		end.State, end.Error = "failed", err.Error()
		s.log.Info("backup failed", "backup", id)
	default:
		end.State, end.Warning, end.Info, end.Bytes = "done", res.Warning, &res.Info, res.Info.Size
	}
	s.emit(end)
}
