package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

// ErrProductionStructure is returned when a structure change would run on
// a production connection. Rida has no guarded review yet, so it shows the
// change to copy or save instead.
var ErrProductionStructure = errors.New("structure changes do not run on production from Rida yet; copy the SQL or save it as a migration file")

// Structure describes a table for the structure editor.
func (s *QueryService) Structure(ctx context.Context, sessionID string, o driver.Object) (driver.TableStructure, error) {
	return s.mgr.Structure(ctx, sessionID, o)
}

// PlanStructure says what applying column changes would run and cost,
// without changing anything.
func (s *QueryService) PlanStructure(ctx context.Context, sessionID string, o driver.Object, changes []driver.ColumnChange) (driver.StructurePlan, error) {
	return s.mgr.PlanStructure(ctx, sessionID, o, changes)
}

// ApplyStructure makes column changes in one transaction. It refuses on a
// production connection, and on a session not opened from a saved
// connection, whose environment is not known.
func (s *QueryService) ApplyStructure(ctx context.Context, sessionID string, o driver.Object, changes []driver.ColumnChange) (driver.StructurePlan, error) {
	c, ok := s.history.connection(sessionID)
	if !ok || c.Environment == store.EnvProduction {
		return driver.StructurePlan{}, ErrProductionStructure
	}
	return s.mgr.ApplyStructure(ctx, sessionID, o, changes)
}

var unsafeFileChars = regexp.MustCompile(`[^a-z0-9_]+`)

// migrationFile names a migration the way most tools sort them: a UTC
// timestamp, then what it does.
func migrationFile(table string, now time.Time) string {
	slug := strings.Trim(unsafeFileChars.ReplaceAllString(strings.ToLower(table), "_"), "_")
	if slug == "" {
		slug = "table"
	}
	return now.UTC().Format("20060102150405") + "_alter_" + slug + ".sql"
}

// migrationText is the file SaveMigration writes.
func migrationText(table, summary string, statements []string, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "-- %s: %s\n-- Written by Rida on %s.\n\nBEGIN;\n\n", table, summary, now.UTC().Format("2006-01-02 15:04 UTC"))
	for _, st := range statements {
		b.WriteString(st)
		b.WriteString("\n\n")
	}
	b.WriteString("COMMIT;\n")
	return b.String()
}

// SaveMigration asks where to save a structure change as an .sql file and
// writes it there. It returns the path, or "" when the dialog was
// cancelled.
func (s *QueryService) SaveMigration(table, summary string, statements []string) (string, error) {
	if len(statements) == 0 {
		return "", driver.ErrNoChanges
	}
	now := time.Now()
	return saveText(migrationFile(table, now), "SQL", migrationText(table, summary, statements, now))
}

// SaveDiagram asks where to save a schema diagram and writes the SVG there.
// It returns the path, or "" when the dialog was cancelled.
func (s *QueryService) SaveDiagram(schema, svg string) (string, error) {
	if !strings.HasPrefix(svg, "<svg") {
		return "", errors.New("not an SVG drawing")
	}
	slug := strings.Trim(unsafeFileChars.ReplaceAllString(strings.ToLower(schema), "_"), "_")
	if slug == "" {
		slug = "schema"
	}
	return saveText(slug+"-diagram.svg", "SVG", svg)
}

// saveText asks where to save text under a suggested file name, in the home
// folder, and writes it there. The name's extension is added when the
// chosen path has none. It returns "" when the dialog was cancelled.
func saveText(name, kind, text string) (string, error) {
	ext := filepath.Ext(name)
	dir, _ := os.UserHomeDir()
	path, err := application.Get().Dialog.SaveFile().
		SetFilename(name).
		SetDirectory(dir).
		CanCreateDirectories(true).
		AddFilter(kind, "*"+ext).
		PromptForSingleSelection()
	if err != nil || path == "" {
		return "", err
	}
	if filepath.Ext(path) == "" {
		path += ext
	}
	return path, os.WriteFile(path, []byte(text), 0o644)
}
