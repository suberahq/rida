package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/suberahq/rida/internal/backup"
	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

// EventBackupProgress carries a running backup's progress.
const EventBackupProgress = "backup:progress"

// BackupService takes backups of a session's database with the pg_dump
// found on this computer, and lists the backups in a folder. Backups only
// read, so they need no approval; each is still recorded in history.
type BackupService struct {
	mgr     *core.Manager
	history *historyRecorder
	emit    func(BackupProgress)
	log     *slog.Logger

	mu      sync.Mutex
	running map[string]*runningBackup
	count   int
}

type runningBackup struct {
	session string
	cancel  context.CancelFunc
}

// BackupPrep is what the backup screen needs to start.
type BackupPrep struct {
	// Problem says why backups cannot be taken here, such as an engine
	// pg_dump does not work with; empty when they can.
	Problem string `json:"problem"`
	// Tool is the pg_dump found; ToolProblem says why it will not do.
	Tool        backup.Tool `json:"tool"`
	ToolProblem string      `json:"toolProblem"`
	// Server is the server's version, as "16.4".
	Server       string `json:"server"`
	Database     string `json:"database"`
	DatabaseSize int64  `json:"databaseSize"`
	// Dir is where backups of this database go, and DirShown how to show it.
	Dir      string `json:"dir"`
	DirShown string `json:"dirShown"`
	// Stamp is now, for file names: "2026-12-08_1851".
	Stamp string `json:"stamp"`
	// Copy is true when the engine copies the database itself: the
	// backup is the whole database in one file, with no other choices.
	// Script is true when Rida writes the database as a script of the
	// engine's statements: the whole of it or chosen tables, with or
	// without rows. Either way no outside tool runs, Tool names the
	// engine, and Ext ends the file.
	Copy   bool   `json:"copy"`
	Script bool   `json:"script"`
	Ext    string `json:"ext"`
	// Structure is true when a script can hold the structure alone, and
	// leave out the rows of chosen tables.
	Structure bool `json:"structure"`
	// Note says how the engine's own backup sees the database.
	Note string `json:"note"`
}

// BackupProgress is a running backup's state, sent as it changes.
type BackupProgress struct {
	ID        string       `json:"id"`
	State     string       `json:"state"` // running, done, failed, stopped
	Stage     backup.Stage `json:"stage"`
	Bytes     int64        `json:"bytes"`
	Table     string       `json:"table"`
	ElapsedMs int64        `json:"elapsedMs"`
	Error     string       `json:"error"`
	Warning   string       `json:"warning"`
	// Info is the backup taken, once done.
	Info *backup.Info `json:"info"`
}

// target is the session's database as the tools reach it, and its password.
func (s *BackupService) target(sessionID string) (backup.Target, string, error) {
	name, cfg, err := s.mgr.ConnConfig(sessionID)
	if err != nil {
		return backup.Target{}, "", err
	}
	if d, err := driver.Lookup(name); err != nil || !d.Capabilities().Backup {
		return backup.Target{}, "", errors.New("Rida cannot back up this kind of database")
	}
	t := backup.Target{Host: cfg.Host, Port: cfg.Port, Database: cfg.Database, User: cfg.User, Options: maps.Clone(cfg.Options)}
	// The certificate files go to pg_dump and pg_restore as they went to
	// the session, unless the connection's options name their own.
	if cfg.TLS != driver.TLSOff {
		for k, v := range map[string]string{"sslrootcert": cfg.CAFile, "sslcert": cfg.CertFile, "sslkey": cfg.KeyFile} {
			if _, ok := t.Options[k]; !ok && v != "" {
				if t.Options == nil {
					t.Options = map[string]string{}
				}
				t.Options[k] = driver.ExpandHome(v)
			}
		}
	}
	if _, ok := cfg.Options["sslmode"]; !ok {
		switch cfg.TLS {
		case driver.TLSRequire:
			t.SSLMode = "require"
		case driver.TLSVerify:
			t.SSLMode = "verify-full"
		case driver.TLSOff:
			t.SSLMode = "disable"
		}
	}
	return t, cfg.Password, nil
}

// Prepare finds pg_dump and reads the database's name, version and size.
func (s *BackupService) Prepare(ctx context.Context, sessionID string) (BackupPrep, error) {
	if d, cfg, ok := s.engineBackup(sessionID); ok {
		return s.prepareEngine(ctx, sessionID, d, cfg)
	}
	prep := BackupPrep{Stamp: time.Now().Format("2006-01-02_1504")}
	t, _, err := s.target(sessionID)
	if err != nil {
		if errors.Is(err, core.ErrNoSession) {
			return prep, err
		}
		prep.Problem = err.Error()
		return prep, nil
	}
	f, err := s.facts(ctx, sessionID, t)
	if errors.Is(err, core.ErrBusy) {
		return prep, errors.New("a query is running on this connection; try again when it ends")
	}
	if err != nil {
		return prep, err
	}
	prep.Server, prep.Database, prep.DatabaseSize = f.server, f.database, f.size
	tools := backup.Find(ctx, backup.Dirs(), f.major)
	prep.Tool = tools.Dump
	if tools.Dump.Path == "" {
		prep.ToolProblem = "pg_dump was not found on this computer. Install the PostgreSQL client tools, or set RIDA_PG_BIN to their folder."
	} else {
		prep.ToolProblem = backup.TooOld("pg_dump", tools.Dump, f.major)
	}
	prep.Dir, prep.DirShown, err = backup.DefaultDir(store.ConnectionFolder(connectionName(s.history, sessionID)))
	return prep, err
}

type dbFacts struct {
	server   string // "16.4"
	major    int
	database string
	size     int64
}

// facts reads the server's version and the database's name and size.
func (s *BackupService) facts(ctx context.Context, sessionID string, t backup.Target) (dbFacts, error) {
	f := dbFacts{database: t.Database}
	_, rows, _, err := s.mgr.QueryReadOnly(ctx, sessionID,
		"SELECT current_setting('server_version_num'), current_setting('server_version'), current_database(), pg_database_size(current_database())",
		nil, 1, 15*time.Second)
	if err != nil {
		return f, err
	}
	if len(rows) == 1 && len(rows[0]) == 4 {
		r := rows[0]
		f.major = backup.ServerMajor(str(r[0]))
		f.server, _, _ = strings.Cut(str(r[1]), " ")
		f.database = str(r[2])
		f.size, _ = strconv.ParseInt(str(r[3]), 10, 64)
	}
	return f, nil
}

// tableStats are the server's estimates of each table's rows and size,
// kept with a backup so a restore can show them; none when a query is
// running on the connection.
func (s *BackupService) tableStats(ctx context.Context, sessionID string) []backup.TableStat {
	_, rows, _, err := s.mgr.QueryReadOnly(ctx, sessionID,
		`SELECT n.nspname || '.' || c.relname, greatest(c.reltuples, 0)::bigint, pg_total_relation_size(c.oid)
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p') AND n.nspname NOT IN ('pg_catalog', 'information_schema')
		AND n.nspname NOT LIKE 'pg_toast%'`, nil, 100_000, 15*time.Second)
	if err != nil {
		return nil
	}
	out := make([]backup.TableStat, 0, len(rows))
	for _, r := range rows {
		if len(r) != 3 {
			continue
		}
		n, _ := strconv.ParseInt(str(r[1]), 10, 64)
		b, _ := strconv.ParseInt(str(r[2]), 10, 64)
		out = append(out, backup.TableStat{Name: str(r[0]), Rows: n, Bytes: b})
	}
	return out
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// List lists the backups in dir, newest first; ~ is the home folder.
func (s *BackupService) List(dir string) ([]backup.Info, error) {
	d, err := backup.ExpandHome(dir)
	if err != nil {
		return nil, err
	}
	return backup.List(d)
}

// Free is the free space where dir is or would be; -1 when not known.
func (s *BackupService) Free(dir string) int64 {
	d, err := backup.ExpandHome(dir)
	if err != nil {
		return -1
	}
	n, ok := backup.Free(d)
	if !ok {
		return -1
	}
	return n
}

// Command is the command a backup runs, to show and copy. It has no
// password.
func (s *BackupService) Command(sessionID string, o backup.Options) (string, error) {
	if _, _, ok := s.engineBackup(sessionID); ok {
		return "", nil
	}
	t, _, err := s.target(sessionID)
	if err != nil {
		return "", err
	}
	return backup.Command("pg_dump", t, o), nil
}

// Start takes a backup in the background and returns its id. Progress
// comes as EventBackupProgress.
func (s *BackupService) Start(sessionID string, o backup.Options) (string, error) {
	if err := o.Check(); err != nil {
		return "", err
	}
	d, cfg, itself := s.engineBackup(sessionID)
	var t backup.Target
	var password string
	if itself {
		if o.Format != engineFormat(d) {
			return "", fmt.Errorf("this database is backed up in the %s format", engineFormat(d))
		}
	} else {
		if o.Format == backup.FormatCopy {
			return "", errors.New("this database cannot be backed up as a copy")
		}
		var err error
		if t, password, err = s.target(sessionID); err != nil {
			return "", err
		}
		if err := s.forwardTarget(sessionID, &t); err != nil {
			return "", err
		}
	}
	path, err := o.Path()
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(path); err == nil {
		return "", backup.ErrExists
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	for _, r := range s.running {
		if r.session == sessionID {
			s.mu.Unlock()
			cancel()
			return "", errors.New("a backup of this connection is already running")
		}
	}
	if s.running == nil {
		s.running = map[string]*runningBackup{}
	}
	s.count++
	id := "backup-" + strconv.Itoa(s.count)
	s.running[id] = &runningBackup{session: sessionID, cancel: cancel}
	s.mu.Unlock()

	if itself {
		go s.runEngine(ctx, id, sessionID, d, cfg, o)
	} else {
		go s.run(ctx, id, sessionID, t, password, o)
	}
	return id, nil
}

func (s *BackupService) run(ctx context.Context, id, sessionID string, t backup.Target, password string, o backup.Options) {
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

	// A query running on the connection leaves the size unknown; pg_dump
	// has connections of its own.
	f, _ := s.facts(ctx, sessionID, t)
	tools := backup.Find(ctx, backup.Dirs(), f.major)
	var res backup.Result
	err := error(nil)
	if msg := backup.TooOld("pg_dump", tools.Dump, f.major); msg != "" {
		err = errors.New(msg)
	}
	if err == nil {
		stats := s.tableStats(ctx, sessionID)
		conn, _ := s.history.connection(sessionID)
		res, err = backup.Run(ctx, backup.Job{
			Tools: tools, Target: t, Password: password, Options: o,
			Meta: backup.Meta{
				Connection: conn.Name, Environment: string(conn.Environment), Database: f.database,
				Host: t.Host, Server: f.server, DatabaseSize: f.size, Tables: stats,
			},
		}, func(p backup.Progress) {
			s.emit(BackupProgress{ID: id, State: "running", Stage: p.Stage, Bytes: p.Bytes, Table: p.Table, ElapsedMs: elapsed()})
		})
	}
	s.history.recordRun(sessionID, "Backup", backup.Command("pg_dump", t, o), started, 0, err)
	end := BackupProgress{ID: id, ElapsedMs: elapsed()}
	switch {
	case errors.Is(err, backup.ErrCancelled):
		end.State = "stopped"
	case err != nil:
		end.State, end.Error = "failed", err.Error()
		// The error is pg_dump's; it names objects, never the password.
		s.log.Info("backup failed", "backup", id)
	default:
		end.State, end.Warning, end.Info, end.Bytes = "done", res.Warning, &res.Info, res.Info.Size
	}
	s.emit(end)
}

// Cancel stops a running backup; what it wrote is removed.
func (s *BackupService) Cancel(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.running[id]; ok {
		r.cancel()
	}
}

// ChooseFolder asks for a folder to save backups in, starting at dir. It
// returns "" when the dialog was cancelled.
func (s *BackupService) ChooseFolder(dir string) (string, error) {
	start, _ := backup.ExpandHome(dir)
	for start != "" {
		if st, err := os.Stat(start); err == nil && st.IsDir() {
			break
		}
		up := filepath.Dir(start)
		if up == start {
			start = ""
			break
		}
		start = up
	}
	path, err := application.Get().Dialog.OpenFile().
		SetTitle("Choose a folder for backups").
		SetDirectory(start).
		CanChooseDirectories(true).
		CanChooseFiles(false).
		CanCreateDirectories(true).
		PromptForSingleSelection()
	if err != nil || path == "" {
		return "", err
	}
	return shownPath(path), nil
}

// Reveal shows a backup in the file manager.
func (s *BackupService) Reveal(path string) error {
	p, err := backup.ExpandHome(path)
	if err != nil {
		return err
	}
	if _, err := os.Stat(p); err != nil {
		return fmt.Errorf("%s is not there any more", filepath.Base(p))
	}
	return application.Get().Env.OpenFileManager(p, true)
}

// shownPath writes a path under the home folder with ~.
func shownPath(p string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	if rel, err := filepath.Rel(home, p); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		if rel == "." {
			return "~"
		}
		return "~/" + filepath.ToSlash(rel)
	}
	return p
}

// ServiceShutdown stops running backups, which removes what they wrote.
func (s *BackupService) ServiceShutdown() error {
	s.mu.Lock()
	for _, r := range s.running {
		r.cancel()
	}
	s.mu.Unlock()
	return nil
}
