package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

// ErrProductionRows is returned when row changes would be committed on a
// production connection. Rida has no guarded review for production yet, so
// it shows the change to copy instead.
var ErrProductionRows = errors.New("row changes are not committed on production from Rida yet; copy the SQL to run it yourself")

// CheckRows says what committing row changes would run and set off, and
// what would fail, without changing anything.
func (s *QueryService) CheckRows(ctx context.Context, sessionID string, o driver.Object, changes []driver.RowChange) (driver.RowsPlan, error) {
	return s.mgr.CheckRows(ctx, sessionID, o, changes)
}

// ApplyRows commits row changes in one transaction. It refuses on a
// production connection, and on a session not opened from a saved
// connection, whose environment is not known.
func (s *QueryService) ApplyRows(ctx context.Context, sessionID string, o driver.Object, changes []driver.RowChange) (driver.RowsResult, error) {
	c, ok := s.history.connection(sessionID)
	if !ok || c.Environment == store.EnvProduction {
		return driver.RowsResult{}, ErrProductionRows
	}
	return s.mgr.ApplyRows(ctx, sessionID, o, changes)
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
