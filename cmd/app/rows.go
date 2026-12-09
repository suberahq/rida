package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

// ErrProductionRows is returned when row changes would be committed on a
// session Rida cannot tie to a saved connection, so it does not know the
// environment.
var ErrProductionRows = errors.New("row changes are not committed on a connection Rida does not know; copy the SQL to run it yourself")

// ErrConfirmProduction is returned when row changes would be committed on
// production without the connection's name typed to confirm.
var ErrConfirmProduction = errors.New("type the connection's name to commit on production")

// CheckRows says what committing row changes would run and set off, and
// what would fail, without changing anything.
func (s *QueryService) CheckRows(ctx context.Context, sessionID string, o driver.Object, changes []driver.RowChange) (driver.RowsPlan, error) {
	return s.mgr.CheckRows(ctx, sessionID, o, changes)
}

// ApplyRows commits row changes in one transaction. On production, confirm
// must be the connection's name, typed. It refuses on a session not opened
// from a saved connection, whose environment is not known.
func (s *QueryService) ApplyRows(ctx context.Context, sessionID string, o driver.Object, changes []driver.RowChange, confirm string) (driver.RowsResult, error) {
	c, ok := s.history.connection(sessionID)
	if !ok {
		return driver.RowsResult{}, ErrProductionRows
	}
	if c.Environment == store.EnvProduction && strings.TrimSpace(confirm) != strings.TrimSpace(c.Name) {
		return driver.RowsResult{}, ErrConfirmProduction
	}
	res, err := s.mgr.ApplyRows(ctx, sessionID, o, changes)
	if err != nil {
		return res, err
	}
	if p, ok := s.policies.forSession(sessionID); ok && p.SaveUndo && len(res.Undo) > 0 && s.undoDir != "" {
		// The policy keeps every commit's undo script, in the connection's
		// folder; the commit stands even if the file cannot be written.
		f, werr := keepUndo(filepath.Join(s.undoDir, store.ConnectionFolder(c.Name)), o.Schema+"."+o.Name, res.Undo, time.Now())
		if werr != nil {
			return res, fmt.Errorf("committed, but the undo script was not kept: %w", werr)
		}
		res.UndoFile = shownPath(f)
	}
	return res, nil
}

// keepUndo writes an undo script into dir and returns its path.
func keepUndo(dir, table string, statements []string, now time.Time) (string, error) {
	slug := strings.Trim(unsafeFileChars.ReplaceAllString(strings.ToLower(table), "_"), "_")
	if slug == "" {
		slug = "table"
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	f := filepath.Join(dir, now.UTC().Format("20060102150405")+"_undo_"+slug+".sql")
	return f, os.WriteFile(f, []byte(undoText(table, statements, now)), 0o644)
}

// undoText is the file SaveUndo writes.
func undoText(table string, statements []string, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "-- Undo for row changes to %s, committed by Rida on %s.\n-- Run it to put the rows back as they were.\n\nBEGIN;\n\n",
		table, now.UTC().Format("2006-01-02 15:04 UTC"))
	for _, st := range statements {
		b.WriteString(st)
		b.WriteString("\n\n")
	}
	b.WriteString("COMMIT;\n")
	return b.String()
}

// SaveUndo asks where to save the undo script of a commit and writes it
// there. It returns the path, or "" when the dialog was cancelled.
func (s *QueryService) SaveUndo(table string, statements []string) (string, error) {
	if len(statements) == 0 {
		return "", errors.New("nothing to undo")
	}
	now := time.Now()
	slug := strings.Trim(unsafeFileChars.ReplaceAllString(strings.ToLower(table), "_"), "_")
	if slug == "" {
		slug = "table"
	}
	return saveText(now.UTC().Format("20060102150405")+"_undo_"+slug+".sql", "SQL", undoText(table, statements, now))
}
