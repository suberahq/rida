package main

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/suberahq/rida/internal/backup"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

// An engine with Capabilities.Copy restores a copy itself: it replaces
// the whole database at once, on a connection of the restore's own.

// prepareCopy is Prepare for an engine that copies its database.
func (s *RestoreService) prepareCopy(ctx context.Context, sessionID string, d driver.Driver, cfg driver.ConnConfig) (RestorePrep, error) {
	prep := RestorePrep{Backups: []backup.Info{}, Copy: true, CopyExt: d.Info().CopyExt}
	conn, f, err := copyFacts(ctx, d, cfg)
	if err != nil {
		return prep, err
	}
	conn.Close(ctx)
	prep.Server, prep.Database = f.server, f.database
	if prep.Dir, prep.DirShown, err = backup.DefaultDir(store.ConnectionFolder(connectionName(s.history, sessionID))); err != nil {
		return prep, err
	}
	if list, err := backup.List(prep.Dir); err == nil {
		prep.Backups = list
	}
	return prep, nil
}

// inspectCopy is Inspect for an engine that copies its database: the
// engine reads the copy through, and a copy it cannot use blocks.
func (s *RestoreService) inspectCopy(ctx context.Context, sessionID, path string, d driver.Driver, cfg driver.ConnConfig, c RestoreCheck) (RestoreCheck, error) {
	c.Copy = true
	info, err := backup.Describe(path)
	if err != nil {
		return c, friendlyFileError(err)
	}
	if info.Format == backup.FormatDirectory {
		return c, errors.New("this is a folder; a copy of this database is one file")
	}
	info.Format = backup.FormatCopy
	c.Archive = backup.Archive{Info: info, Tables: []backup.ArchiveTable{}, Counts: map[string]int{},
		Roles: []string{}, Extensions: []string{}, Schemas: []string{}}
	if m := info.Meta; m != nil {
		c.Archive.DumpedFrom = m.Server
	}
	c.Needed = info.Size
	conn, f, err := copyFacts(ctx, d, cfg)
	if err != nil {
		return c, err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	c.Server = f.server
	cc, ok := conn.(driver.CopyConn)
	if !ok {
		return c, errors.New("Rida cannot restore this kind of database")
	}
	if err := cc.CheckCopy(ctx, path); err != nil {
		c.ToolProblem = "This file cannot be restored: " + err.Error()
	}
	s.mu.Lock()
	if s.read == nil {
		s.read = map[string]*inspected{}
	}
	s.read[sessionID] = &inspected{path: path, mod: modTime(path), archive: c.Archive}
	s.mu.Unlock()
	return c, nil
}

// startCopy is Start for an engine that copies its database: only into
// the current database, named to confirm.
func (s *RestoreService) startCopy(sessionID string, d driver.Driver, cfg driver.ConnConfig, o backup.RestoreOptions) (string, error) {
	if o.Into != backup.IntoCurrent {
		return "", errors.New("a copy restores only into the database it replaces")
	}
	o, _, err := s.prepared(sessionID, o)
	if err != nil {
		return "", err
	}
	if err := o.Check(copyName(d, cfg)); err != nil {
		return "", err
	}
	if s.mgr != nil {
		if err := s.mgr.WriteAllowed(sessionID, 0, false); err != nil {
			return "", err
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	for _, r := range s.running {
		if r.session == sessionID {
			s.mu.Unlock()
			cancel()
			return "", errors.New("a restore on this connection is already running")
		}
	}
	if s.running == nil {
		s.running = map[string]*runningBackup{}
	}
	s.count++
	id := "restore-" + strconv.Itoa(s.count)
	s.running[id] = &runningBackup{session: sessionID, cancel: cancel}
	s.mu.Unlock()
	go s.runCopy(ctx, id, sessionID, d, cfg, o)
	return id, nil
}

func (s *RestoreService) runCopy(ctx context.Context, id, sessionID string, d driver.Driver, cfg driver.ConnConfig, o backup.RestoreOptions) {
	defer func() {
		s.mu.Lock()
		if r, ok := s.running[id]; ok {
			r.cancel()
			delete(s.running, id)
		}
		s.mu.Unlock()
	}()
	started := time.Now()
	base := RestoreProgress{ID: id, Into: o.Into, Database: o.Database}
	elapsed := func() int64 { return time.Since(started).Milliseconds() }
	p := base
	p.State, p.Stage = "running", backup.StageRestoring
	s.emit(p)

	conn, _, err := copyFacts(ctx, d, cfg)
	if err == nil {
		defer conn.Close(context.WithoutCancel(ctx))
		cc, ok := conn.(driver.CopyConn)
		if !ok {
			err = errors.New("Rida cannot restore this kind of database")
		} else {
			err = cc.RestoreFrom(ctx, o.Path, func(done, total int64) {
				p := base
				p.State, p.Stage, p.Done, p.Total, p.ElapsedMs = "running", backup.StageRestoring, int(done), int(total), elapsed()
				s.emit(p)
			})
		}
	}
	if err != nil && ctx.Err() != nil {
		err = backup.ErrCancelled
	}
	s.history.recordRun(sessionID, "Restore", "-- Restore: replace the database with the copy "+shownPath(o.Path), started, 0, err)
	end := base
	end.ElapsedMs = elapsed()
	switch {
	case errors.Is(err, backup.ErrCancelled):
		end.State = "stopped"
	case err != nil:
		end.State, end.Error = "failed", err.Error()
		s.log.Info("restore failed", "restore", id)
	default:
		end.State = "done"
	}
	s.emit(end)
}
