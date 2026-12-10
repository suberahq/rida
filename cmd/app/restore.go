package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/suberahq/rida/internal/backup"
	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/store"
)

// EventRestoreProgress carries a running restore's progress.
const EventRestoreProgress = "restore:progress"

// RestoreService restores backups with the pg_restore, or for a SQL
// script the psql, found on this computer: into a new database beside
// the session's, or over the session's own in one transaction.
type RestoreService struct {
	backups *BackupService
	mgr     *core.Manager
	history *historyRecorder
	emit    func(RestoreProgress)
	log     *slog.Logger

	mu      sync.Mutex
	running map[string]*runningBackup
	count   int
	// read is the archive each session last checked, so the command and
	// the restore do not read it again.
	read map[string]*inspected
}

type inspected struct {
	path     string
	mod      time.Time
	archive  backup.Archive
	existing backup.Existing
	major    int
	// database is the current database's name, for an engine that
	// restores by itself, and newDatabase whether it can make another.
	database    string
	newDatabase bool
}

// RestorePrep is what the restore screen needs to start.
type RestorePrep struct {
	// Problem says why restores cannot run here, as for an engine other
	// than PostgreSQL.
	Problem  string `json:"problem"`
	Server   string `json:"server"`
	Database string `json:"database"`
	// Dir is where backups of this database go, and DirShown how to show it.
	Dir      string        `json:"dir"`
	DirShown string        `json:"dirShown"`
	Backups  []backup.Info `json:"backups"`
	// Copy is true when the engine restores a copy of the whole database
	// itself, replacing the current one; Script when Rida runs a script of
	// the engine's statements itself. Neither runs an outside tool.
	Copy   bool `json:"copy"`
	Script bool `json:"script"`
}

// RestoreBlocker is an object in the current database, not in the
// backup, that needs a table the restore replaces: dropping the table
// fails, so the restore would stop and change nothing.
type RestoreBlocker struct {
	Object string `json:"object"`
	Table  string `json:"table"`
}

// RestoreCheck is what Rida found out before a restore.
type RestoreCheck struct {
	Archive backup.Archive `json:"archive"`
	// Copy is true for a copy the engine restores itself, and Script for
	// a script Rida runs itself; ToolProblem then says why it cannot be
	// restored.
	Copy   bool `json:"copy"`
	Script bool `json:"script"`
	// NewDatabase is true when a script can go into a new database; a
	// server whose databases are fixed restores into the current one.
	NewDatabase bool `json:"newDatabase"`
	// Tool is the pg_restore, or psql for a SQL script, a restore uses;
	// ToolProblem says why it will not do.
	Tool        backup.Tool `json:"tool"`
	ToolProblem string      `json:"toolProblem"`
	// Server is the server's version, as "16.4".
	Server string `json:"server"`
	// VersionProblem warns of a restore into an older server.
	VersionProblem    string   `json:"versionProblem"`
	MissingRoles      []string `json:"missingRoles"`
	MissingExtensions []string `json:"missingExtensions"`
	// MissingSchemas are made before the restore, in a new database.
	MissingSchemas []string `json:"missingSchemas"`
	// MissingSchemasHere are those the current database lacks.
	MissingSchemasHere []string `json:"missingSchemasHere"`
	// Existing are the archive's tables the current database has, as
	// schema.name, with estimated rows; -1 when not known.
	Existing map[string]int64 `json:"existing"`
	// Blockers stop a restore into the current database.
	Blockers []RestoreBlocker `json:"blockers"`
	// Databases are the server's databases, to keep a new name new.
	Databases []string `json:"databases"`
	// Needed is about how much space the restored database takes; -1 when
	// not known.
	Needed int64 `json:"needed"`
}

// RestoreProgress is a running restore's state, sent as it changes.
type RestoreProgress struct {
	ID        string       `json:"id"`
	State     string       `json:"state"` // running, done, failed, stopped
	Stage     backup.Stage `json:"stage"`
	Done      int          `json:"done"`
	Total     int          `json:"total"`
	Item      string       `json:"item"`
	ElapsedMs int64        `json:"elapsedMs"`
	Error     string       `json:"error"`
	// Errors counts statements skipped in a restore that ran to its end;
	// Warning has what they said.
	Errors  int    `json:"errors"`
	Warning string `json:"warning"`
	// Into and Database say where it went.
	Into     backup.Into `json:"into"`
	Database string      `json:"database"`
}

// Prepare reads the session's database and lists the backups of it in
// the usual folder.
func (s *RestoreService) Prepare(ctx context.Context, sessionID string) (RestorePrep, error) {
	if d, cfg, ok := s.backups.engineBackup(sessionID); ok {
		return s.prepareEngine(ctx, sessionID, d, cfg)
	}
	prep := RestorePrep{Backups: []backup.Info{}}
	t, _, err := s.backups.target(sessionID)
	if err != nil {
		if errors.Is(err, core.ErrNoSession) {
			return prep, err
		}
		prep.Problem = strings.Replace(err.Error(), "backups use pg_dump", "restores use pg_restore", 1)
		return prep, nil
	}
	f, err := s.backups.facts(ctx, sessionID, t)
	if errors.Is(err, core.ErrBusy) {
		return prep, errors.New("a query is running on this connection; try again when it ends")
	}
	if err != nil {
		return prep, err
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

// Inspect reads the backup at path and checks it against the session's
// server: versions, roles, extensions, and what is there already.
func (s *RestoreService) Inspect(ctx context.Context, sessionID, path string) (RestoreCheck, error) {
	c := RestoreCheck{Existing: map[string]int64{}, MissingRoles: []string{}, MissingExtensions: []string{},
		MissingSchemas: []string{}, MissingSchemasHere: []string{}, Blockers: []RestoreBlocker{}, Databases: []string{}, Needed: -1}
	p, err := backup.ExpandHome(strings.TrimSpace(path))
	if err != nil {
		return c, err
	}
	if d, cfg, ok := s.backups.engineBackup(sessionID); ok {
		return s.inspectEngine(ctx, sessionID, p, d, cfg, c)
	}
	t, _, err := s.backups.target(sessionID)
	if err != nil {
		return c, err
	}
	f, err := s.backups.facts(ctx, sessionID, t)
	if errors.Is(err, core.ErrBusy) {
		return c, errors.New("a query is running on this connection; try again when it ends")
	}
	if err != nil {
		return c, err
	}
	c.Server = f.server
	tools := backup.Find(ctx, backup.Dirs(), f.major)
	info, err := backup.Describe(p)
	if err != nil {
		return c, friendlyFileError(err)
	}
	if info.Format == backup.FormatPlain {
		c.Tool = tools.Psql
	} else {
		c.Tool = tools.Restore
	}
	a, err := backup.ReadArchive(ctx, tools, p)
	c.Archive = a
	if err != nil {
		return c, err
	}
	c.ToolProblem = toolProblem(info.Format, c.Tool, a, f.major)
	if m := a.Info.Meta; m != nil && m.DatabaseSize > 0 {
		c.Needed = m.DatabaseSize
	}
	if from := backup.ServerMajor(majorNum(a.DumpedFrom)); from > 0 && f.major > 0 && f.major < from {
		c.VersionProblem = fmt.Sprintf("The backup comes from PostgreSQL %s and this server is %s: what newer versions added may not restore.", a.DumpedFrom, f.server)
	}

	q := func(sql string) [][]*string {
		_, rows, _, err := s.mgr.QueryReadOnly(ctx, sessionID, sql, nil, 100_000, 20*time.Second)
		if err != nil {
			s.log.Info("restore check failed", "error", err)
			return nil
		}
		return rows
	}
	have := map[string]bool{}
	for _, r := range q("SELECT rolname FROM pg_roles") {
		have[str(r[0])] = true
	}
	for _, r := range a.Roles {
		if len(have) > 0 && !have[r] {
			c.MissingRoles = append(c.MissingRoles, r)
		}
	}
	available, installed := map[string]bool{}, []string{}
	for _, r := range q("SELECT name, installed_version IS NOT NULL FROM pg_available_extensions") {
		available[str(r[0])] = true
		if str(r[1]) == "t" || str(r[1]) == "true" {
			installed = append(installed, str(r[0]))
		}
	}
	for _, e := range a.Extensions {
		if len(available) > 0 && !available[e] && e != "plpgsql" {
			c.MissingExtensions = append(c.MissingExtensions, e)
		}
	}
	var schemas []string
	for _, r := range q("SELECT nspname FROM pg_namespace") {
		schemas = append(schemas, str(r[0]))
	}
	c.MissingSchemas = orEmpty(backup.MissingSchemas(a.Entries, nil))
	c.MissingSchemasHere = orEmpty(backup.MissingSchemas(a.Entries, schemas))
	for _, r := range q("SELECT datname FROM pg_database ORDER BY 1") {
		c.Databases = append(c.Databases, str(r[0]))
	}
	inArchive := map[string]bool{}
	for _, tb := range a.Tables {
		inArchive[tb.Key()] = true
	}
	for _, r := range q(`SELECT n.nspname || '.' || c.relname, c.reltuples::bigint
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p') AND n.nspname NOT IN ('pg_catalog', 'information_schema')`) {
		if key := str(r[0]); inArchive[key] {
			rows, err := strconv.ParseInt(str(r[1]), 10, 64)
			if err != nil {
				rows = -1
			}
			c.Existing[key] = rows
		}
	}
	c.Blockers = blockers(q, a)

	s.mu.Lock()
	if s.read == nil {
		s.read = map[string]*inspected{}
	}
	s.read[sessionID] = &inspected{path: p, mod: modTime(p), archive: a, major: f.major,
		existing: backup.Existing{Schemas: schemas, Extensions: installed}}
	s.mu.Unlock()
	return c, nil
}

// blockers are the views and foreign keys in the current database, not in
// the archive, on tables it replaces.
func blockers(q func(string) [][]*string, a backup.Archive) []RestoreBlocker {
	inArchive := map[string]bool{}
	for _, e := range a.Entries {
		inArchive[e.Kind+" "+e.Schema+"."+e.Name] = true
	}
	out := []RestoreBlocker{}
	rows := q(`SELECT DISTINCT 'VIEW', dn.nspname || '.' || dc.relname, n.nspname || '.' || c.relname, dc.relkind::text
		FROM pg_depend d
		JOIN pg_rewrite r ON r.oid = d.objid AND d.classid = 'pg_rewrite'::regclass
		JOIN pg_class dc ON dc.oid = r.ev_class
		JOIN pg_namespace dn ON dn.oid = dc.relnamespace
		JOIN pg_class c ON c.oid = d.refobjid AND d.refclassid = 'pg_class'::regclass
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE dc.oid <> c.oid AND c.relkind IN ('r', 'p')
		UNION
		SELECT 'FK', fn.nspname || '.' || fc.relname || ' ' || k.conname, n.nspname || '.' || c.relname, ''
		FROM pg_constraint k
		JOIN pg_class fc ON fc.oid = k.conrelid JOIN pg_namespace fn ON fn.oid = fc.relnamespace
		JOIN pg_class c ON c.oid = k.confrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE k.contype = 'f' AND k.conrelid <> k.confrelid`)
	for _, r := range rows {
		kind, obj, table := str(r[0]), str(r[1]), str(r[2])
		if !inArchive["TABLE "+table] {
			continue
		}
		switch kind {
		case "VIEW":
			if str(r[3]) == "m" {
				kind = "MATERIALIZED VIEW"
			}
			if inArchive[kind+" "+obj] {
				continue
			}
			obj = strings.ToLower(kind) + " " + obj
		case "FK":
			on, _, _ := strings.Cut(obj, " ")
			if inArchive["TABLE "+on] {
				continue // replaced too, and its keys with it
			}
			obj = "foreign key " + obj
		}
		out = append(out, RestoreBlocker{Object: obj, Table: table})
	}
	slices.SortFunc(out, func(x, y RestoreBlocker) int { return strings.Compare(x.Object, y.Object) })
	return out
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// majorNum turns "16.4" into 160004 and "9.6.2" into 90602, as
// server_version_num reads.
func majorNum(v string) string {
	parts := strings.Split(v, ".")
	n, err := strconv.Atoi(parts[0])
	if err != nil {
		return ""
	}
	if n < 10 && len(parts) > 1 {
		m, _ := strconv.Atoi(parts[1])
		return strconv.Itoa(n*10000 + m*100)
	}
	return strconv.Itoa(n * 10000)
}

// toolProblem says why tool cannot restore a with a server of major
// version server, or "".
func toolProblem(f backup.Format, tool backup.Tool, a backup.Archive, server int) string {
	name := "pg_restore"
	if f == backup.FormatPlain {
		name = "psql"
	}
	if tool.Path == "" {
		return name + " was not found on this computer. Install the PostgreSQL client tools, or set RIDA_PG_BIN to their folder."
	}
	if f != backup.FormatPlain {
		if by := backup.ServerMajor(majorNum(a.DumpedBy)); by > tool.Major {
			return fmt.Sprintf("pg_restore %s cannot read a backup taken by pg_dump %s. Install the PostgreSQL %d client tools, or set RIDA_PG_BIN to their folder.",
				tool.Version, a.DumpedBy, by)
		}
		return backup.TooOld(name, tool, server)
	}
	return ""
}

func friendlyFileError(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("there is no backup at this path")
	}
	return err
}

func modTime(p string) time.Time {
	st, err := os.Stat(p)
	if err != nil {
		return time.Time{}
	}
	return st.ModTime()
}

// checked is what Inspect read of path for the session, if it is still
// the same file.
func (s *RestoreService) checked(sessionID, path string) (*inspected, error) {
	p, err := backup.ExpandHome(strings.TrimSpace(path))
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	in := s.read[sessionID]
	s.mu.Unlock()
	if in == nil || in.path != p || !in.mod.Equal(modTime(p)) {
		return nil, errors.New("check the backup again; it changed since")
	}
	return in, nil
}

// prepared is o with its path expanded and the archive read for it.
func (s *RestoreService) prepared(sessionID string, o backup.RestoreOptions) (backup.RestoreOptions, *inspected, error) {
	in, err := s.checked(sessionID, o.Path)
	if err != nil {
		return o, nil, err
	}
	o.Path = in.path
	o.Database = strings.TrimSpace(o.Database)
	return o, in, nil
}

// Command is what a restore runs, to show and copy. It has no password.
func (s *RestoreService) Command(sessionID string, o backup.RestoreOptions) (string, error) {
	if _, _, ok := s.backups.engineBackup(sessionID); ok {
		return "", nil
	}
	t, _, err := s.backups.target(sessionID)
	if err != nil {
		return "", err
	}
	o, in, err := s.prepared(sessionID, o)
	if err != nil {
		return "", err
	}
	if o.Database == "" {
		o.Database = "new_database"
	}
	have, schemas := backup.Existing{}, []string(nil)
	if o.Into == backup.IntoCurrent {
		have, schemas = in.existing, in.existing.Schemas
	}
	chosen, cut := backup.Chosen(in.archive.Entries, o.Skip, have)
	missing := backup.MissingSchemas(chosen, schemas)
	return backup.RestoreCommand(t, o, in.archive.Info.Format, cut, missing), nil
}

// Start runs a restore in the background and returns its id. Progress
// comes as EventRestoreProgress.
func (s *RestoreService) Start(sessionID string, o backup.RestoreOptions) (string, error) {
	if d, cfg, ok := s.backups.engineBackup(sessionID); ok {
		return s.startEngine(sessionID, d, cfg, o)
	}
	t, password, err := s.backups.target(sessionID)
	if err != nil {
		return "", err
	}
	if err := s.backups.forwardTarget(sessionID, &t); err != nil {
		return "", err
	}
	o, in, err := s.prepared(sessionID, o)
	if err != nil {
		return "", err
	}
	if err := o.Check(t.Database); err != nil {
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

	job := backup.RestoreJob{
		Tools: backup.Find(ctx, backup.Dirs(), in.major), Target: t, Password: password, Options: o,
		Archive: in.archive, Existing: in.existing, ServerMajor: in.major,
	}
	go s.run(ctx, id, sessionID, job)
	return id, nil
}

func (s *RestoreService) run(ctx context.Context, id, sessionID string, job backup.RestoreJob) {
	defer func() {
		s.mu.Lock()
		if r, ok := s.running[id]; ok {
			r.cancel()
			delete(s.running, id)
		}
		s.mu.Unlock()
	}()
	o := job.Options
	started := time.Now()
	base := RestoreProgress{ID: id, Into: o.Into, Database: o.Database}
	elapsed := func() int64 { return time.Since(started).Milliseconds() }
	p := base
	p.State = "running"
	s.emit(p)

	var err error
	if msg := toolProblem(job.Archive.Info.Format, pick(job), job.Archive, job.ServerMajor); msg != "" {
		err = errors.New(msg)
	}
	var res backup.RestoreResult
	if err == nil {
		res, err = backup.Restore(ctx, job, func(pr backup.Progress) {
			p := base
			p.State, p.Stage, p.Done, p.Total, p.Item, p.ElapsedMs = "running", pr.Stage, pr.Done, pr.Total, pr.Table, elapsed()
			s.emit(p)
		})
	}
	have, schemas := backup.Existing{}, []string(nil)
	if o.Into == backup.IntoCurrent {
		have, schemas = job.Existing, job.Existing.Schemas
	}
	chosen, cut := backup.Chosen(job.Archive.Entries, o.Skip, have)
	cmd := backup.RestoreCommand(job.Target, o, job.Archive.Info.Format, cut, backup.MissingSchemas(chosen, schemas))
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
		end.State, end.Errors, end.Warning = "done", res.Errors, res.Warning
	}
	s.emit(end)
}

func pick(j backup.RestoreJob) backup.Tool {
	if j.Archive.Info.Format == backup.FormatPlain {
		return j.Tools.Psql
	}
	return j.Tools.Restore
}

// Cancel stops a running restore. Into a new database, the database is
// dropped; into the current one, nothing it did stays.
func (s *RestoreService) Cancel(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.running[id]; ok {
		r.cancel()
	}
}

// ChooseFile asks for a backup to restore, starting at dir: a file, or a
// folder backup. It returns "" when the dialog was cancelled.
func (s *RestoreService) ChooseFile(dir string) (string, error) {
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
		SetTitle("Choose a backup to restore").
		SetDirectory(start).
		CanChooseFiles(true).
		CanChooseDirectories(true).
		PromptForSingleSelection()
	if err != nil || path == "" {
		return "", err
	}
	return shownPath(path), nil
}

// ServiceShutdown stops running restores, which undoes what they did.
func (s *RestoreService) ServiceShutdown() error {
	s.mu.Lock()
	for _, r := range s.running {
		r.cancel()
	}
	s.mu.Unlock()
	return nil
}
