package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/policy"
	"github.com/suberahq/rida/internal/store"
)

// ChangeManager is the part of the core the schema change review uses.
type ChangeManager interface {
	ReviewChange(ctx context.Context, sessionID, sql string, opts driver.ChangeOptions) (driver.ChangeReview, error)
	RunChange(ctx context.Context, sessionID, statement string) (driver.ChangeRun, error)
	RunChangeOn(ctx context.Context, driverName string, cfg driver.ConnConfig, statement string, pol *policy.Policy) (driver.ChangeReview, driver.ChangeRun, error)
	ChangeProgress(ctx context.Context, sessionID, schema, table string) (driver.ChangeProgress, error)
	ChangeAllowed(sessionID, statement string) error
	LeftInvalid(ctx context.Context, sessionID, statement string) (string, error)
}

// ChangeService serves the schema change review: what a change would
// lock, cost and need, its effect on the connection's queries, and running
// it, on staging first when there is one.
type ChangeService struct {
	mgr     ChangeManager
	history *historyRecorder
	saved   *store.SavedQueries
	conns   *store.Connections
	secrets store.Secrets
	// migrationsDir holds a folder of migration files per connection.
	migrationsDir string
	log           *slog.Logger
	// policies hold changes to the connection's policy; nil applies none.
	policies *PolicyService
}

// reviewTimeout bounds a review, a trial included.
const reviewTimeout = 3 * time.Minute

// ReviewRequest is a statement to review and how.
type ReviewRequest struct {
	SQL string `json:"sql"`
	// AsWritten keeps the statement as given, with no safer form.
	AsWritten bool `json:"asWritten"`
	// Trial measures the effect by making the change in a transaction that
	// is rolled back.
	Trial bool `json:"trial"`
	// Context is the query that suggested the change, such as one whose
	// plan wanted an index; it is compared first.
	Context string `json:"context"`
}

// StagingTarget is a saved connection marked staging, to try a change on.
type StagingTarget struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ChangeReviewView is a review with the connection it is for.
type ChangeReviewView struct {
	driver.ChangeReview
	Connection  string            `json:"connection"`
	Environment store.Environment `json:"environment"`
	Staging     []StagingTarget   `json:"staging"`
	ReviewedAt  time.Time         `json:"reviewedAt"`
	// Policy names the connection's policy, or is empty.
	Policy string `json:"policy"`
	// NeedsStaging is true while the policy asks for the change to run on
	// a staging connection first and it has not.
	NeedsStaging bool `json:"needsStaging"`
}

// Review reads what a schema change would do on the session's database,
// without making it.
func (s *ChangeService) Review(ctx context.Context, sessionID string, req ReviewRequest) (ChangeReviewView, error) {
	ctx, cancel := context.WithTimeout(ctx, reviewTimeout)
	defer cancel()
	c, _ := s.history.connection(sessionID)
	opts := driver.ChangeOptions{
		Production: c.Environment == store.EnvProduction,
		AsWritten:  req.AsWritten,
		Trial:      req.Trial,
		Queries:    s.queries(sessionID, c, req.Context),
	}
	rv, err := s.mgr.ReviewChange(ctx, sessionID, req.SQL, opts)
	if err != nil {
		return ChangeReviewView{}, err
	}
	v := ChangeReviewView{ChangeReview: rv, Connection: c.Name, Environment: c.Environment, Staging: []StagingTarget{}, ReviewedAt: time.Now().UTC()}
	if p, ok := s.policies.forSession(sessionID); ok {
		v.Policy = p.Name
	}
	if err := s.mgr.ChangeAllowed(sessionID, rv.Statement); err != nil {
		var pe *core.PolicyError
		switch {
		case errors.As(err, &pe) && pe.Check == policy.CheckApprove:
			v.NeedsStaging = true
		case v.Blocked == "":
			v.Blocked = err.Error()
		}
	}
	if s.conns != nil && c.Environment != store.EnvStaging {
		if list, err := s.conns.List(); err == nil {
			for _, o := range list {
				if o.ID != c.ID && o.Environment == store.EnvStaging && o.Driver == c.Driver {
					v.Staging = append(v.Staging, StagingTarget{ID: o.ID, Name: o.Name})
				}
			}
		}
	}
	return v, nil
}

// queries are the ones to plan before and after: the one that suggested
// the change, then the connection's saved queries, then its recent ones.
// Only statements that read are taken; the driver keeps those that name
// the table.
func (s *ChangeService) queries(sessionID string, c store.Connection, context string) []driver.EffectQuery {
	var out []driver.EffectQuery
	seen := map[string]bool{}
	add := func(label, sql string) {
		sql = strings.TrimSpace(sql)
		key := squash(sql)
		if sql == "" || seen[key] || readOnlyPolicy(sql) != nil || len(core.Params(sql)) > 0 {
			return
		}
		seen[key] = true
		out = append(out, driver.EffectQuery{Label: label, SQL: sql})
	}
	add("The query you were looking at", context)
	if s.saved != nil && c.Name != "" {
		if list, err := s.saved.For(c.Name).List(); err == nil {
			for _, q := range list.Queries {
				add(q.Name, q.SQL)
			}
		}
	}
	for _, sql := range s.history.recentSQL(sessionID, 40) {
		add(firstLine(sql), sql)
	}
	return out
}

// firstLine labels a query from history by its first line.
func firstLine(sql string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(sql), "\n")
	line = strings.Join(strings.Fields(line), " ")
	if len(line) > 70 {
		line = strings.TrimSpace(line[:67]) + "…"
	}
	return line
}

// ChangeOutcome is how a change ran. Error is set when it failed, with
// Invalid naming an index a failed concurrent build left behind.
type ChangeOutcome struct {
	driver.ChangeRun
	Error string `json:"error"`
}

// Run makes a reviewed change on the session's database, on a connection
// of its own, and keeps it in history. Cancelling stops it; Leftover then
// says whether it left an invalid index.
func (s *ChangeService) Run(ctx context.Context, sessionID, statement string) (ChangeOutcome, error) {
	started := time.Now()
	run, err := s.mgr.RunChange(ctx, sessionID, statement)
	s.history.recordRun(sessionID, "Schema change", statement, started, 0, err)
	if err != nil {
		s.log.Warn("schema change failed", "session", sessionID, "invalid", run.Invalid != "")
		return ChangeOutcome{ChangeRun: run, Error: err.Error()}, nil
	}
	s.log.Info("schema change made", "session", sessionID, "ms", run.Ms)
	return ChangeOutcome{ChangeRun: run}, nil
}

// Leftover names the invalid index a stopped or failed concurrent build
// of the statement left behind, or "" when there is none.
func (s *ChangeService) Leftover(ctx context.Context, sessionID, statement string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return s.mgr.LeftInvalid(ctx, sessionID, statement)
}

// StagingRun is a change made on a staging connection first.
type StagingRun struct {
	ChangeOutcome
	Connection string `json:"connection"`
	// Checks are the review's checks on staging, where the table's size
	// may differ.
	Checks []driver.ChangeCheck `json:"checks"`
}

// RunOnStaging makes the change as written on another saved connection,
// marked staging, with its password from the keychain.
func (s *ChangeService) RunOnStaging(ctx context.Context, connectionID, statement string) (StagingRun, error) {
	if s.conns == nil {
		return StagingRun{}, errors.New("no saved connections")
	}
	c, err := s.conns.Get(connectionID)
	if err != nil {
		return StagingRun{}, err
	}
	if c.Environment != store.EnvStaging {
		return StagingRun{}, fmt.Errorf("%s is not marked staging", c.Name)
	}
	password, err := s.secrets.Get(c.SecretKey())
	if err != nil && !errors.Is(err, store.ErrSecretNotFound) {
		return StagingRun{}, err
	}
	cfg := driver.ConnConfig{Host: c.Host, Port: c.Port, Database: c.Database, User: c.User, Password: password, TLS: driver.TLSMode(c.TLS)}
	var pol *policy.Policy
	if p, ok := s.policies.forConnection(c); ok {
		pol = &p
	}
	rv, run, err := s.mgr.RunChangeOn(ctx, c.Driver, cfg, statement, pol)
	out := StagingRun{ChangeOutcome: ChangeOutcome{ChangeRun: run}, Connection: c.Name, Checks: rv.Checks}
	if err != nil {
		s.log.Warn("schema change on staging failed", "connection", c.ID)
		out.Error = err.Error()
	} else {
		s.log.Info("schema change made on staging", "connection", c.ID, "ms", run.Ms)
	}
	return out, nil
}

// Progress reads how far an index build on the table is.
func (s *ChangeService) Progress(ctx context.Context, sessionID, schema, table string) (driver.ChangeProgress, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return s.mgr.ChangeProgress(ctx, sessionID, schema, table)
}

// changeFile names a migration file: a UTC timestamp, then what it does.
func changeFile(summary string, now time.Time) string {
	slug := strings.Trim(unsafeFileChars.ReplaceAllString(strings.ToLower(summary), "_"), "_")
	if len(slug) > 60 {
		slug = strings.TrimRight(slug[:60], "_")
	}
	if slug == "" {
		slug = "change"
	}
	return now.UTC().Format("20060102150405") + "_" + slug + ".sql"
}

// changeText is the migration file for a change: in a transaction when it
// can run in one, and its rollback as a comment.
func changeText(rv driver.ChangeReview, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "-- %s\n-- Written by Rida on %s.\n", rv.Summary, now.UTC().Format("2006-01-02 15:04 UTC"))
	stmt := strings.TrimRight(strings.TrimSpace(rv.Statement), ";") + ";"
	if rv.InTransaction {
		fmt.Fprintf(&b, "\nBEGIN;\n\n%s\n\nCOMMIT;\n", stmt)
	} else {
		fmt.Fprintf(&b, "-- It cannot run inside a transaction.\n\n%s\n", stmt)
	}
	if rv.Rollback != "" {
		b.WriteString("\n-- To undo:\n")
		for _, line := range strings.Split(rv.Rollback, "\n") {
			b.WriteString("-- " + line + "\n")
		}
	}
	return b.String()
}

// SaveFile asks where to save the change as a migration file, starting in
// the connection's folder, and writes it. It returns "" when cancelled.
func (s *ChangeService) SaveFile(sessionID string, rv driver.ChangeReview) (string, error) {
	if strings.TrimSpace(rv.Statement) == "" {
		return "", driver.ErrNoChanges
	}
	now := time.Now()
	dir, _ := os.UserHomeDir()
	if s.migrationsDir != "" {
		d := filepath.Join(s.migrationsDir, store.ConnectionFolder(connectionName(s.history, sessionID)))
		if os.MkdirAll(d, 0o755) == nil {
			dir = d
		}
	}
	return saveTextIn(dir, changeFile(rv.Summary, now), "SQL", changeText(rv, now))
}
