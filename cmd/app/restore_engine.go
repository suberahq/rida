package main

import (
	"context"
	"errors"
	"io"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/suberahq/rida/internal/backup"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

// An engine that backs up by itself restores by itself too, on a
// connection of the restore's own: a copy replaces the whole database at
// once; a script runs statement by statement, into a new database or the
// current one.

// prepareEngine is Prepare for an engine that backs up by itself.
func (s *RestoreService) prepareEngine(ctx context.Context, sessionID string, d driver.Driver, cfg driver.ConnConfig) (RestorePrep, error) {
	caps := d.Capabilities()
	prep := RestorePrep{Backups: []backup.Info{}, Copy: caps.Copy, Script: !caps.Copy}
	conn, f, err := engineConn(ctx, d, cfg)
	if err != nil {
		return prep, err
	}
	conn.Close(ctx)
	if f.database == "" {
		prep.Problem = "Choose a database for this connection to restore into."
		return prep, nil
	}
	prep.Server, prep.Database = f.server, f.database
	if prep.Dir, prep.DirShown, err = backup.DefaultDir(store.ConnectionFolder(connectionName(s.history, sessionID))); err != nil {
		return prep, err
	}
	if list, err := backup.List(prep.Dir); err == nil {
		prep.Backups = list
	}
	return prep, nil
}

// inspectEngine is Inspect for an engine that backs up by itself: the
// engine reads the backup through, and one it cannot use blocks.
func (s *RestoreService) inspectEngine(ctx context.Context, sessionID, path string, d driver.Driver, cfg driver.ConnConfig, c RestoreCheck) (RestoreCheck, error) {
	info, err := backup.Describe(path)
	if err != nil {
		return c, friendlyFileError(err)
	}
	if info.Format == backup.FormatDirectory {
		return c, errors.New("this is a folder; a backup of this database is one file")
	}
	info.Format = engineFormat(d)
	c.Archive = backup.Archive{Info: info, Tables: []backup.ArchiveTable{}, Counts: map[string]int{},
		Roles: []string{}, Extensions: []string{}, Schemas: []string{}}
	if m := info.Meta; m != nil {
		c.Archive.DumpedFrom = m.Server
		c.Needed = m.DatabaseSize
	}
	if c.Needed <= 0 {
		c.Needed = info.Size
	}
	conn, f, err := engineConn(ctx, d, cfg)
	if err != nil {
		return c, err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	c.Server = f.server
	switch cn := conn.(type) {
	case driver.CopyConn:
		c.Copy = true
		if err := cn.CheckCopy(ctx, path); err != nil {
			c.ToolProblem = "This file cannot be restored: " + err.Error()
		}
	case driver.DumpConn:
		c.Script = true
		file, err := os.Open(path)
		if err != nil {
			return c, friendlyFileError(err)
		}
		sum, err := cn.ReadDump(ctx, file)
		file.Close()
		if err != nil {
			return c, err
		}
		if c.Archive.DumpedFrom == "" {
			c.Archive.DumpedFrom = sum.From
		}
		for _, t := range sum.Tables {
			c.Archive.Tables = append(c.Archive.Tables, backup.ArchiveTable{Schema: f.database, Name: t.Name, Data: t.Rows > 0, Rows: t.Rows, Bytes: -1})
		}
		c.Archive.Counts = sum.Counts
		switch {
		case sum.Problem != "":
			c.ToolProblem = sum.Problem
		case !sum.Complete && sum.From != "":
			// A dump says where it came from and how it ends; one that
			// does not end so was cut short. A script written by hand
			// says neither.
			c.ToolProblem = "The script ends before the dump does: it was cut short, so restoring it would leave the database half made."
		}
		if dm, ok := conn.(driver.DatabaseMaker); ok {
			c.NewDatabase = true
			if dbs, err := dm.Databases(ctx); err == nil {
				c.Databases = dbs
			}
		}
		inScript := map[string]bool{}
		for _, t := range c.Archive.Tables {
			inScript[t.Key()] = true
		}
		if objs, err := conn.Objects(ctx); err == nil {
			for _, o := range objs {
				if key := o.Schema + "." + o.Name; o.Kind == driver.KindTable && inScript[key] {
					c.Existing[key] = o.RowEstimate
				}
			}
		}
	default:
		return c, errors.New("Rida cannot restore this kind of database")
	}
	s.mu.Lock()
	if s.read == nil {
		s.read = map[string]*inspected{}
	}
	s.read[sessionID] = &inspected{path: path, mod: modTime(path), archive: c.Archive, database: f.database, newDatabase: c.NewDatabase}
	s.mu.Unlock()
	return c, nil
}

// startEngine is Start for an engine that backs up by itself. A copy
// restores only into the current database; either way its name is typed
// to confirm.
func (s *RestoreService) startEngine(sessionID string, d driver.Driver, cfg driver.ConnConfig, o backup.RestoreOptions) (string, error) {
	if d.Capabilities().Copy && o.Into != backup.IntoCurrent {
		return "", errors.New("a copy restores only into the database it replaces")
	}
	o, in, err := s.prepared(sessionID, o)
	if err != nil {
		return "", err
	}
	if o.Into == backup.IntoNew && !in.newDatabase {
		return "", errors.New("this server's databases are fixed; restore into the current one")
	}
	if err := o.Check(in.database); err != nil {
		return "", err
	}
	if o.Into == backup.IntoCurrent && s.mgr != nil {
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
	go s.runEngine(ctx, id, sessionID, d, cfg, o)
	return id, nil
}

// reading counts the bytes read through it.
type reading struct {
	r io.Reader
	n atomic.Int64
}

func (r *reading) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.n.Add(int64(n))
	return n, err
}

func (s *RestoreService) runEngine(ctx context.Context, id, sessionID string, d driver.Driver, cfg driver.ConnConfig, o backup.RestoreOptions) {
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
	emit := func(stage backup.Stage, done, total int64, item string) {
		p := base
		p.State, p.Stage, p.Done, p.Total, p.Item, p.ElapsedMs = "running", stage, int(done), int(total), item, elapsed()
		s.emit(p)
	}
	emit(backup.StageRestoring, 0, 0, "")

	var cmd string
	conn, _, err := engineConn(ctx, d, cfg)
	if err == nil {
		defer conn.Close(context.WithoutCancel(ctx))
		switch cn := conn.(type) {
		case driver.CopyConn:
			cmd = "-- Restore: replace the database with the copy " + shownPath(o.Path)
			err = cn.RestoreFrom(ctx, o.Path, func(done, total int64) { emit(backup.StageRestoring, done, total, "") })
		case driver.DumpConn:
			cmd = "-- Restore: run the script " + shownPath(o.Path) + " in " + o.Database
			err = s.loadScript(ctx, d, cfg, cn, o, emit)
		default:
			err = errors.New("Rida cannot restore this kind of database")
		}
	}
	if err != nil && ctx.Err() != nil {
		err = backup.ErrCancelled
	}
	s.history.recordRun(sessionID, "Restore", cmd, started, 0, err)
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

// loadScript runs a script into the current database, or into a new one
// it makes first and removes again when the script fails or is stopped.
func (s *RestoreService) loadScript(ctx context.Context, d driver.Driver, cfg driver.ConnConfig, admin driver.DumpConn, o backup.RestoreOptions,
	emit func(stage backup.Stage, done, total int64, item string)) error {
	f, err := os.Open(o.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	var total int64
	if st, err := f.Stat(); err == nil {
		total = st.Size()
	}
	target := admin
	if o.Into == backup.IntoNew {
		maker, ok := admin.(driver.DatabaseMaker)
		if !ok {
			return errors.New("this server's databases are fixed; restore into the current one")
		}
		emit(backup.StageCreating, 0, total, o.Database)
		if err := maker.CreateDatabase(ctx, o.Database); err != nil {
			return err
		}
		ncfg := cfg
		ncfg.Database = o.Database
		nc, err := d.Open(ctx, ncfg)
		if err == nil {
			defer nc.Close(context.WithoutCancel(ctx))
			var ok bool
			if target, ok = nc.(driver.DumpConn); !ok {
				err = errors.New("Rida cannot restore this kind of database")
			}
		}
		if err == nil {
			err = load(ctx, target, f, total, emit)
		}
		if err != nil {
			emit(backup.StageCleaning, 0, 0, o.Database)
			if derr := maker.DropDatabase(context.WithoutCancel(ctx), o.Database); derr != nil {
				return errors.Join(err, errors.New("and removing "+o.Database+" again failed: "+derr.Error()))
			}
		}
		return err
	}
	return load(ctx, target, f, total, emit)
}

// load runs the script, reporting the bytes read of total at most ten
// times a second.
func load(ctx context.Context, c driver.DumpConn, f io.Reader, total int64, emit func(backup.Stage, int64, int64, string)) error {
	r := &reading{r: f}
	var last time.Time
	return c.Load(ctx, r, func(p driver.LoadProgress) {
		if time.Since(last) >= 100*time.Millisecond {
			last = time.Now()
			emit(backup.StageRestoring, min(r.n.Load(), total), total, p.Table)
		}
	})
}
