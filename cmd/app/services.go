package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/backup"
	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/policy"
	"github.com/suberahq/rida/internal/store"
)

// ConnectionService opens and closes sessions. Passwords go from the form to
// the keychain and the driver; they are never sent back to the UI.
type ConnectionService struct {
	mgr     *core.Manager
	conns   *store.Connections
	secrets store.Secrets
	// history learns which saved connection each session is; nil records
	// nothing.
	history *historyRecorder
	// onTestStep, when set, hears a running test's steps.
	onTestStep func(TestProgress)
	// saved and boards follow a connection's new name; nil skips them.
	saved  *store.SavedQueries
	boards *store.Boards
	// migrationsDir and backupsDir hold a folder per connection, which
	// follows its new name; empty skips them.
	migrationsDir string
	backupsDir    string
	undoDir       string
	notes         *store.NotesStore
	policies      *store.Policies
}

// saveConnection saves c, and when it renames a saved connection, ties
// the saved queries and boards for the old name to the new one.
func (s *ConnectionService) saveConnection(c store.Connection) error {
	old, err := s.conns.Get(c.ID)
	if err := s.conns.Save(c); err != nil {
		return err
	}
	name := strings.TrimSpace(c.Name)
	if err != nil || old.Name == name {
		return nil
	}
	if s.saved != nil {
		if _, err := s.saved.RenameConnection(old.Name, name); err != nil {
			return fmt.Errorf("renamed, but saved queries still name %s: %w", old.Name, err)
		}
	}
	if s.boards != nil {
		if _, err := s.boards.RenameConnection(old.Name, name); err != nil {
			return fmt.Errorf("renamed, but boards still name %s: %w", old.Name, err)
		}
	}
	if s.migrationsDir != "" {
		if err := store.MoveConnectionFolder(s.migrationsDir, old.Name, name); err != nil {
			return fmt.Errorf("renamed, but the migration files are still in the folder of %s: %w", old.Name, err)
		}
	}
	if s.undoDir != "" {
		if err := store.MoveConnectionFolder(s.undoDir, old.Name, name); err != nil {
			return fmt.Errorf("renamed, but the undo scripts are still in the folder of %s: %w", old.Name, err)
		}
	}
	if s.notes != nil {
		if err := s.notes.RenameConnection(old.Name, name); err != nil {
			return fmt.Errorf("renamed, but the semantic notes are still in the folder of %s: %w", old.Name, err)
		}
	}
	if s.policies != nil {
		if err := s.policies.RenameConnection(old.Name, name); err != nil {
			return fmt.Errorf("renamed, but the policies still name %s: %w", old.Name, err)
		}
	}
	if s.backupsDir != "" {
		from, to := filepath.Join(s.backupsDir, store.ConnectionFolder(old.Name)), filepath.Join(s.backupsDir, store.ConnectionFolder(name))
		if _, err := backup.MoveAll(from, to, name); err != nil {
			return fmt.Errorf("renamed, but backups are still in the folder of %s: %w", old.Name, err)
		}
	}
	return nil
}

// ConnectForm is what the connection form submits.
type ConnectForm struct {
	// ConnectionID selects a saved connection; empty saves a new one.
	ConnectionID string `json:"connectionId"`
	// Name is required and must differ from other saved connections' names.
	Name     string `json:"name"`
	Driver   string `json:"driver"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Database string `json:"database"`
	User     string `json:"user"`
	// Environment is required: local, staging or production.
	Environment store.Environment `json:"environment"`
	// Password, when empty for a saved connection, is read from the keychain.
	Password string `json:"password"`
	// TLS says whether to encrypt, and whether to check the certificate.
	TLS driver.TLSMode `json:"tls"`
	// TLSCA, TLSCert and TLSKey are the CA certificate that signs the
	// server's, and a client certificate and its key; each may be empty.
	TLSCA   string `json:"tlsCa"`
	TLSCert string `json:"tlsCert"`
	TLSKey  string `json:"tlsKey"`
	// SSH, when set, is the SSH server to connect through.
	SSH *store.SSHTunnel `json:"ssh"`
	// SSHSecret is the SSH key's passphrase or the SSH password. When
	// empty for a saved connection, it is read from the keychain.
	SSHSecret string `json:"sshSecret"`
}

// EventConnectionTest carries a connection test's steps as they change.
const EventConnectionTest = "connection:test"

// TestProgress is a running connection test's steps.
type TestProgress struct {
	TestID string          `json:"testId"`
	Steps  []core.TestStep `json:"steps"`
}

// ErrEnvironmentRequired is returned when the form names no environment.
var ErrEnvironmentRequired = errors.New("choose the environment: local, staging or production")

// check covers what every action on the form needs.
func (f ConnectForm) check() error {
	if f.Driver == "" {
		return errors.New("choose a driver")
	}
	if !f.Environment.Valid() {
		return ErrEnvironmentRequired
	}
	if !f.TLS.Valid() {
		return fmt.Errorf("unknown TLS mode %q", f.TLS)
	}
	return f.checkTLSFiles()
}

// checkTLSFiles reads the form's certificate files, unless TLS is off.
func (f ConnectForm) checkTLSFiles() error {
	if f.TLS == driver.TLSOff {
		return nil
	}
	return driver.CheckTLSFiles(strings.TrimSpace(f.TLSCA), strings.TrimSpace(f.TLSCert), strings.TrimSpace(f.TLSKey))
}

// tlsFiles are the form's certificate files, or none when TLS is off.
func (f ConnectForm) tlsFiles() (ca, cert, key string) {
	if f.TLS == driver.TLSOff {
		return "", "", ""
	}
	return strings.TrimSpace(f.TLSCA), strings.TrimSpace(f.TLSCert), strings.TrimSpace(f.TLSKey)
}

// DeleteResult describes a deleted connection.
type DeleteResult struct {
	// KeychainError is set when the connection was deleted but its password
	// could not be removed from the keychain.
	KeychainError string `json:"keychainError"`
}

// ConnectResult describes the opened session.
type ConnectResult struct {
	Session      core.SessionInfo `json:"session"`
	ConnectionID string           `json:"connectionId"`
	// KeychainError is set when the session opened but the password could not
	// be saved to the keychain.
	KeychainError string `json:"keychainError"`
}

// SaveResult describes a connection saved without connecting.
type SaveResult struct {
	Connection store.Connection `json:"connection"`
	// KeychainError is set when the connection was saved but its password
	// could not be saved to the keychain.
	KeychainError string `json:"keychainError"`
}

// connection is the saved form of f, with a new ID if it has none.
func (f ConnectForm) connection() store.Connection {
	c := store.Connection{
		ID: f.ConnectionID, Name: f.Name, Driver: f.Driver, Host: f.Host, Port: f.Port, Database: f.Database, User: f.User,
		Environment: f.Environment, TLS: string(f.TLS), SSH: f.ssh(),
	}
	c.TLSCA, c.TLSCert, c.TLSKey = f.tlsFiles()
	if c.ID == "" {
		c.ID = newConnectionID()
	}
	return c
}

// ssh is the form's tunnel, or nil when it has no SSH host.
func (f ConnectForm) ssh() *store.SSHTunnel {
	if f.SSH == nil || strings.TrimSpace(f.SSH.Host) == "" {
		return nil
	}
	t := *f.SSH
	t.Host, t.User, t.KeyFile = strings.TrimSpace(t.Host), strings.TrimSpace(t.User), strings.TrimSpace(t.KeyFile)
	return &t
}

// saveSecrets saves the form's password and SSH secret, when given, to
// the keychain; the error is the first that failed, as text.
func (s *ConnectionService) saveSecrets(c store.Connection, f ConnectForm) string {
	if f.Password != "" {
		if err := s.secrets.Set(c.SecretKey(), f.Password); err != nil {
			return err.Error()
		}
	}
	if f.SSHSecret != "" && c.SSH != nil {
		if err := s.secrets.Set(c.SSHSecretKey(), f.SSHSecret); err != nil {
			return err.Error()
		}
	}
	return ""
}

// copySecrets copies a connection's password and SSH secret to its copy.
func (s *ConnectionService) copySecrets(from, to store.Connection) string {
	for _, k := range [][2]string{{from.SecretKey(), to.SecretKey()}, {from.SSHSecretKey(), to.SSHSecretKey()}} {
		secret, err := s.secrets.Get(k[0])
		switch {
		case errors.Is(err, store.ErrSecretNotFound):
		case err != nil:
			return err.Error()
		default:
			if err := s.secrets.Set(k[1], secret); err != nil {
				return err.Error()
			}
		}
	}
	return ""
}

// Drivers lists the registered database drivers.
func (s *ConnectionService) Drivers() []string { return driver.Names() }

// Engine is a driver as the connect form offers it.
type Engine struct {
	// Driver is its name, such as "postgres".
	Driver string `json:"driver"`
	// Label names it for people, such as "PostgreSQL".
	Label string `json:"label"`
	// File is true when the database is a file on this computer, with no
	// host, user, password, TLS or tunnel.
	File bool `json:"file"`
}

// engineLabels name the drivers for people.
var engineLabels = map[string]string{"postgres": "PostgreSQL", "sqlite": "SQLite"}

// Engines lists the drivers the connect form offers, PostgreSQL first.
func (s *ConnectionService) Engines() []Engine {
	var out []Engine
	for _, name := range driver.Names() {
		d, err := driver.Lookup(name)
		if err != nil {
			continue
		}
		label := engineLabels[name]
		if label == "" {
			label = name
		}
		out = append(out, Engine{Driver: name, Label: label, File: d.Capabilities().File})
	}
	slices.SortStableFunc(out, func(a, b Engine) int {
		if (a.Driver == "postgres") != (b.Driver == "postgres") {
			if a.Driver == "postgres" {
				return -1
			}
			return 1
		}
		return 0
	})
	return out
}

// fileDriver reports whether the driver opens a file on this computer.
func fileDriver(name string) bool {
	d, err := driver.Lookup(name)
	return err == nil && d.Capabilities().File
}

// normalized is f without what a database file does not use: a host,
// port, user, password, TLS and an SSH tunnel. The path is trimmed.
func (f ConnectForm) normalized() ConnectForm {
	if !fileDriver(f.Driver) {
		return f
	}
	f.Host, f.Port, f.User, f.Password = "", 0, "", ""
	f.TLS, f.TLSCA, f.TLSCert, f.TLSKey = driver.TLSPrefer, "", "", ""
	f.SSH, f.SSHSecret = nil, ""
	f.Database = strings.TrimSpace(f.Database)
	return f
}

// Saved lists saved connections, without passwords.
func (s *ConnectionService) Saved() ([]store.Connection, error) { return s.conns.List() }

// Connect opens a session and saves the connection, with its password in the
// OS keychain.
func (s *ConnectionService) Connect(ctx context.Context, f ConnectForm) (ConnectResult, error) {
	f = f.normalized()
	if err := f.check(); err != nil {
		return ConnectResult{}, err
	}
	saved := f.connection()
	// Check the name before connecting, so a bad name never leaves an open
	// session behind an error.
	if err := s.conns.Check(saved); err != nil {
		return ConnectResult{}, err
	}
	cfg, err := s.connConfig(f)
	if err != nil {
		return ConnectResult{}, err
	}
	info, err := s.mgr.Connect(ctx, f.Driver, cfg)
	if err != nil {
		return ConnectResult{}, err
	}
	res := ConnectResult{Session: info, ConnectionID: saved.ID}
	saved.LastUsed = time.Now().UTC().Truncate(time.Second)
	s.history.track(info.ID, saved)
	if err := s.saveConnection(saved); err != nil {
		return res, err
	}
	res.KeychainError = s.saveSecrets(saved, f)
	return res, nil
}

// Save saves the connection without connecting, for example to rename it. A
// password, when given, replaces the one in the keychain; an empty password
// leaves it as it is.
func (s *ConnectionService) Save(f ConnectForm) (SaveResult, error) {
	f = f.normalized()
	if err := f.check(); err != nil {
		return SaveResult{}, err
	}
	saved := f.connection()
	if err := s.saveConnection(saved); err != nil {
		return SaveResult{}, err
	}
	// Return the connection as stored, with its name trimmed.
	res := SaveResult{Connection: saved}
	res.Connection.Name = strings.TrimSpace(saved.Name)
	res.KeychainError = s.saveSecrets(saved, f)
	return res, nil
}

// connConfig is f as driver settings, with the saved password and SSH
// secret when the form leaves them empty for a saved connection. The
// caller closes the tunnel, or hands it to a session that does.
func (s *ConnectionService) connConfig(f ConnectForm) (driver.ConnConfig, error) {
	password := f.Password
	if password == "" && f.ConnectionID != "" {
		p, err := s.secrets.Get(store.Connection{ID: f.ConnectionID}.SecretKey())
		if err != nil && !errors.Is(err, store.ErrSecretNotFound) {
			return driver.ConnConfig{}, err
		}
		password = p
	}
	cfg := driver.ConnConfig{Host: f.Host, Port: f.Port, Database: f.Database, User: f.User, Password: password, TLS: f.TLS}
	cfg.CAFile, cfg.CertFile, cfg.KeyFile = f.tlsFiles()
	t, err := tunnelFor(s.secrets, store.Connection{ID: f.ConnectionID, SSH: f.ssh()}, f.SSHSecret)
	if err != nil {
		return driver.ConnConfig{}, err
	}
	cfg.Tunnel = t
	return cfg, nil
}

// Test tests the form's settings one step at a time, saving nothing. The
// steps arrive as EventConnectionTest events with testID as they run.
func (s *ConnectionService) Test(ctx context.Context, f ConnectForm, testID string) (core.ConnTest, error) {
	f = f.normalized()
	if f.Driver == "" {
		return core.ConnTest{}, errors.New("choose a driver")
	}
	if !f.TLS.Valid() {
		return core.ConnTest{}, fmt.Errorf("unknown TLS mode %q", f.TLS)
	}
	if err := f.checkTLSFiles(); err != nil {
		return core.ConnTest{}, err
	}
	cfg, err := s.connConfig(f)
	if err != nil {
		return core.ConnTest{}, err
	}
	if cfg.Tunnel != nil {
		defer cfg.Tunnel.Close()
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return s.mgr.Diagnose(ctx, f.Driver, cfg, func(steps []core.TestStep) {
		if s.onTestStep != nil {
			s.onTestStep(TestProgress{TestID: testID, Steps: steps})
		}
	})
}

// Delete removes a saved connection and its password.
func (s *ConnectionService) Delete(id string) (DeleteResult, error) {
	if err := s.conns.Delete(id); err != nil {
		return DeleteResult{}, err
	}
	var res DeleteResult
	c := store.Connection{ID: id}
	for _, key := range []string{c.SecretKey(), c.SSHSecretKey()} {
		if err := s.secrets.Delete(key); err != nil && !errors.Is(err, store.ErrSecretNotFound) && res.KeychainError == "" {
			res.KeychainError = err.Error()
		}
	}
	return res, nil
}

// AddDatabase saves a connection to another database on the session's
// server, as one just restored: a copy of the session's connection,
// password included, named "<name> (<database>)".
func (s *ConnectionService) AddDatabase(sessionID, database string) (SaveResult, error) {
	conn, ok := s.history.connection(sessionID)
	if !ok || conn.ID == "" {
		return SaveResult{}, errors.New("this connection is not saved")
	}
	orig, err := s.conns.Get(conn.ID)
	if err != nil {
		return SaveResult{}, err
	}
	database = strings.TrimSpace(database)
	if database == "" {
		return SaveResult{}, errors.New("name the database")
	}
	dup := orig
	dup.ID, dup.Database, dup.LastUsed = newConnectionID(), database, time.Time{}
	base := fmt.Sprintf("%s (%s)", strings.TrimSpace(orig.Name), database)
	for n := 1; ; n++ {
		dup.Name = base
		if n > 1 {
			dup.Name = fmt.Sprintf("%s %d", base, n)
		}
		err = s.conns.Save(dup)
		if !errors.Is(err, store.ErrNameTaken) || n > 50 {
			break
		}
	}
	if err != nil {
		return SaveResult{}, err
	}
	res := SaveResult{Connection: dup, KeychainError: s.copySecrets(orig, dup)}
	return res, nil
}

// Duplicate saves a copy of a connection, password included, named
// "<name> copy".
func (s *ConnectionService) Duplicate(id string) (SaveResult, error) {
	orig, err := s.conns.Get(id)
	if err != nil {
		return SaveResult{}, err
	}
	dup := orig
	dup.ID = newConnectionID()
	if dup.Name, err = s.conns.CopyName(orig.Name); err != nil {
		return SaveResult{}, err
	}
	if err := s.conns.Save(dup); err != nil {
		return SaveResult{}, err
	}
	res := SaveResult{Connection: dup, KeychainError: s.copySecrets(orig, dup)}
	return res, nil
}

// Disconnect closes a session.
func (s *ConnectionService) Disconnect(ctx context.Context, sessionID string) error {
	return s.mgr.Disconnect(ctx, sessionID)
}

// QueryService runs statements and serves result windows to the grid.
type QueryService struct {
	mgr *core.Manager
	// history knows each session's saved connection, and so its
	// environment.
	history *historyRecorder
	// policies say when to keep an undo script, in undoDir's folder for
	// the connection; nil keeps none.
	policies *PolicyService
	undoDir  string
}

// Run starts sql and returns its query ID. Progress arrives as
// "query:progress" events.
func (s *QueryService) Run(sessionID, sql string) (string, error) {
	id, err := s.mgr.Run(sessionID, sql)
	s.blocked(sessionID, sql, err)
	return id, err
}

// blocked keeps a statement a policy stopped before it started in
// history, as the audit shows it.
func (s *QueryService) blocked(sessionID, sql string, err error) {
	var pe *core.PolicyError
	if errors.As(err, &pe) && !pe.Review {
		s.history.recordBlocked(sessionID, "you", sql, pe.Policy, pe.Reason)
	}
}

// RunParams starts sql like Run, sending each :name in it as a bound value:
// values[name], or NULL when null. types[name], when set, is the type the
// value is read as.
func (s *QueryService) RunParams(sessionID, sql string, values map[string]*string, types map[string]string) (string, error) {
	id, err := s.mgr.RunParams(sessionID, sql, values, types)
	s.blocked(sessionID, sql, err)
	return id, err
}

// StatementPart is one statement of the editor's text.
type StatementPart struct {
	// SQL is the statement as written, without its semicolon.
	SQL string `json:"sql"`
	// Command is its first keyword, upper case: SELECT, UPDATE, CREATE.
	Command string `json:"command"`
	// Reads is true when it cannot change anything.
	Reads bool `json:"reads"`
}

// Statements splits text into its statements, as the editor runs them one
// at a time. Semicolons in quotes, comments and dollar-quoted bodies do not
// split.
func (s *QueryService) Statements(text string) []StatementPart {
	out := []StatementPart{}
	for _, st := range policy.Classify(text) {
		cmd, _, _ := strings.Cut(st.Words, " ")
		out = append(out, StatementPart{SQL: st.Text, Command: cmd, Reads: !st.Changes()})
	}
	return out
}

// Gate checks a statement against the connection's policy before it
// runs. A write that needs approval runs first in a transaction that is
// rolled back; Gate.Approval then lets RunApproved run it. values bind
// :names as in RunParams; nil when there are none.
func (s *QueryService) Gate(ctx context.Context, sessionID, sql string, values map[string]*string, types map[string]string) (core.Gate, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	g, err := s.mgr.Gate(ctx, sessionID, sql, values, types)
	if err == nil && g.Blocked != "" && !g.Review {
		s.history.recordBlocked(sessionID, "you", sql, g.Policy, g.Blocked)
	}
	return g, err
}

// RunApproved starts a write that its dry run checked and you approved.
func (s *QueryService) RunApproved(sessionID, sql string, values map[string]*string, types map[string]string, token string) (string, error) {
	return s.mgr.RunApproved(sessionID, sql, values, types, token)
}

// explainTimeout bounds how long Explain lets a statement run to measure it.
const explainTimeout = 60 * time.Second

// Explain shows how the database runs sql, step by step. A statement that
// only reads runs, read-only, to measure each step; one that writes is
// planned only. values bind :names as in RunParams; nil when there are
// none. Cancelling the call stops it on the server.
func (s *QueryService) Explain(ctx context.Context, sessionID, sql string, values map[string]*string, types map[string]string) (driver.Plan, error) {
	p, err := s.mgr.Explain(ctx, sessionID, sql, values, types, true, explainTimeout)
	if err != nil {
		return driver.Plan{}, err
	}
	if s.history != nil {
		s.history.recordRun(sessionID, "you", "EXPLAIN "+sql, time.Now().Add(-time.Duration(p.PlanningMs+p.ExecutionMs)*time.Millisecond), 0, nil)
	}
	return p, nil
}

// Cancel stops a running query on the server.
func (s *QueryService) Cancel(queryID string) error { return s.mgr.Cancel(queryID) }

// Rows returns up to limit rows from offset. A null cell is SQL NULL.
func (s *QueryService) Rows(queryID string, offset, limit int) ([][]*string, error) {
	return s.mgr.Rows(queryID, int64(offset), int64(limit))
}

// Progress returns a query's current state.
func (s *QueryService) Progress(queryID string) (core.Progress, error) {
	return s.mgr.Progress(queryID)
}

// Browse starts reading rows of a table or view, like Run: those matching
// sel's filters, in sel.OrderBy order, at most sel.Limit.
func (s *QueryService) Browse(sessionID string, sel driver.Select) (string, error) {
	return s.mgr.Browse(sessionID, sel)
}

// Routine describes a function or procedure, for the function viewer.
func (s *QueryService) Routine(ctx context.Context, sessionID string, o driver.Object) (driver.RoutineInfo, error) {
	return s.mgr.Routine(ctx, sessionID, o)
}

// TryRoutine runs a function read-only with the given arguments, a nil
// one being NULL. It returns at most core.MaxTryRows rows.
func (s *QueryService) TryRoutine(ctx context.Context, sessionID string, o driver.Object, args []*string) (driver.TryResult, error) {
	return s.mgr.TryRoutine(ctx, sessionID, o, args)
}

// Schema describes the tables of a schema, for the schema viewer.
func (s *QueryService) Schema(ctx context.Context, sessionID, schema string) (driver.SchemaInfo, error) {
	return s.mgr.Schema(ctx, sessionID, schema)
}

// Catalog describes a schema's other objects and the database's roles,
// extensions and schemas, for the objects page.
func (s *QueryService) Catalog(ctx context.Context, sessionID, schema string) (driver.Catalog, error) {
	return s.mgr.Catalog(ctx, sessionID, schema)
}

// RoleAccess says what a role may do on the tables of a schema.
func (s *QueryService) RoleAccess(ctx context.Context, sessionID, schema, role string) (driver.RoleAccess, error) {
	return s.mgr.RoleAccess(ctx, sessionID, schema, role)
}

// Reconnect opens a new connection for a session that lost its own, within
// ten seconds.
func (s *QueryService) Reconnect(ctx context.Context, sessionID string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return s.mgr.Reconnect(ctx, sessionID)
}

// LookupResult is a few rows read at once.
type LookupResult struct {
	Columns []driver.Column `json:"columns"`
	Rows    [][]*string     `json:"rows"`
}

// Lookup reads a few rows matching sel, for searching a foreign key's
// table from a cell.
func (s *QueryService) Lookup(ctx context.Context, sessionID string, sel driver.Select) (LookupResult, error) {
	cols, rows, err := s.mgr.Lookup(ctx, sessionID, sel)
	if err != nil {
		return LookupResult{}, err
	}
	return LookupResult{Columns: cols, Rows: rows}, nil
}

// References lists the foreign keys pointing at a table from Objects.
func (s *QueryService) References(ctx context.Context, sessionID string, o driver.Object) ([]driver.Reference, error) {
	return s.mgr.References(ctx, sessionID, o)
}

// CountRows counts the rows matching each Select, stopping at max+1; -1
// marks a count that timed out or failed.
func (s *QueryService) CountRows(ctx context.Context, sessionID string, sels []driver.Select, max int64) ([]int64, error) {
	return s.mgr.CountRows(ctx, sessionID, sels, max)
}

// Columns describes the columns of a table or view from Objects.
func (s *QueryService) Columns(ctx context.Context, sessionID string, o driver.Object) ([]driver.TableColumn, error) {
	return s.mgr.Columns(ctx, sessionID, o)
}

// Objects lists the session's tables, views, functions and procedures for
// the sidebar.
func (s *QueryService) Objects(ctx context.Context, sessionID string) ([]driver.Object, error) {
	return s.mgr.Objects(ctx, sessionID)
}

// Definition returns the source of a function or procedure from Objects.
func (s *QueryService) Definition(ctx context.Context, sessionID string, o driver.Object) (string, error) {
	return s.mgr.Definition(ctx, sessionID, o)
}

// Close releases a query's result.
func (s *QueryService) Close(queryID string) error { return s.mgr.CloseQuery(queryID) }

// ServiceShutdown cancels running queries and closes sessions on exit.
func (s *QueryService) ServiceShutdown() error {
	s.mgr.Shutdown(context.Background())
	return nil
}

func newConnectionID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
