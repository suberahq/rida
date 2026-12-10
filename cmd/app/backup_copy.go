package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/suberahq/rida/internal/backup"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

// An engine with Capabilities.Copy backs its database up itself, as a
// copy in its own file format, on a connection of the backup's own.

// copier is the session's engine when it backs up by copying.
func (s *BackupService) copier(sessionID string) (driver.Driver, driver.ConnConfig, bool) {
	name, cfg, err := s.mgr.ConnConfig(sessionID)
	if err != nil {
		return nil, cfg, false
	}
	d, err := driver.Lookup(name)
	if err != nil || !d.Capabilities().Copy {
		return nil, cfg, false
	}
	return d, cfg, true
}

// copyName is the database's name as screens show it: a file's name,
// without its folder, for an engine whose database is a file.
func copyName(d driver.Driver, cfg driver.ConnConfig) string {
	if d.Capabilities().File {
		return filepath.Base(driver.ExpandHome(cfg.Database))
	}
	return cfg.Database
}

// copyFacts opens a connection of the backup's own, and reads the
// database's name, version and size.
func copyFacts(ctx context.Context, d driver.Driver, cfg driver.ConnConfig) (driver.Conn, dbFacts, error) {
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
	return conn, f, nil
}

// prepareCopy is Prepare for an engine that copies its database.
func (s *BackupService) prepareCopy(ctx context.Context, sessionID string, d driver.Driver, cfg driver.ConnConfig) (BackupPrep, error) {
	prep := BackupPrep{Stamp: time.Now().Format("2006-01-02_1504"), Copy: true, CopyExt: d.Info().CopyExt}
	conn, f, err := copyFacts(ctx, d, cfg)
	if err != nil {
		return prep, err
	}
	conn.Close(ctx)
	prep.Server, prep.Database, prep.DatabaseSize = f.server, f.database, f.size
	prep.Tool = backup.Tool{Version: d.Info().Label + " " + f.server}
	prep.Dir, prep.DirShown, err = backup.DefaultDir(store.ConnectionFolder(connectionName(s.history, sessionID)))
	return prep, err
}

// copyCommand is what history records for a copy backup.
func copyCommand(o backup.Options) string {
	path, err := o.Path()
	if err != nil {
		path = o.FileName
	}
	return "-- Backup: a copy of the database to " + shownPath(path)
}

// runCopy takes a copy backup; it is run like run.
func (s *BackupService) runCopy(ctx context.Context, id, sessionID string, d driver.Driver, cfg driver.ConnConfig, o backup.Options) {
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
	conn, f, err := copyFacts(ctx, d, cfg)
	if err == nil {
		defer conn.Close(context.WithoutCancel(ctx))
		cc, ok := conn.(driver.CopyConn)
		if !ok {
			err = errors.New("Rida cannot copy this kind of database")
		} else {
			c, _ := s.history.connection(sessionID)
			res, err = backup.RunCopy(ctx, backup.CopyJob{
				Options: o, Copy: cc.CopyTo, Check: cc.CheckCopy,
				Meta: backup.Meta{Connection: c.Name, Environment: string(c.Environment), Database: f.database,
					Server: f.server, Tool: d.Info().Label + " " + f.server, DatabaseSize: f.size},
			}, func(p backup.Progress) {
				s.emit(BackupProgress{ID: id, State: "running", Stage: p.Stage, Bytes: p.Bytes, ElapsedMs: elapsed()})
			})
		}
	}
	s.history.recordRun(sessionID, "Backup", copyCommand(o), started, 0, err)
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
