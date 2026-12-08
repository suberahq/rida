package postgres

import (
	"context"
	"regexp"
	"strings"

	"github.com/suberahq/rida/internal/driver"
)

// structEnumsSQL lists the labels of each enum-typed column, in order.
const structEnumsSQL = `
SELECT a.attname, ARRAY(SELECT e.enumlabel::text FROM pg_catalog.pg_enum e WHERE e.enumtypid = a.atttypid ORDER BY e.enumsortorder)
FROM pg_catalog.pg_attribute a
JOIN pg_catalog.pg_type t ON t.oid = a.atttypid
WHERE a.attrelid = $1 AND a.attnum > 0 AND NOT a.attisdropped AND t.typtype = 'e'`

// structChecksSQL lists the check constraints with the columns they read.
const structChecksSQL = `
SELECT c.conname, pg_catalog.pg_get_constraintdef(c.oid),
       ARRAY(SELECT a.attname::text FROM pg_catalog.pg_attribute a
             WHERE a.attrelid = c.conrelid AND a.attnum = ANY (c.conkey) ORDER BY a.attnum)
FROM pg_catalog.pg_constraint c
WHERE c.conrelid = $1 AND c.contype = 'c'
ORDER BY c.conname`

// columnChoices fills in each column's Choices and Checks.
func (c *pgConn) columnChoices(ctx context.Context, oid uint32, s *driver.TableStructure, byName map[string]int) error {
	rows, err := c.conn.Query(ctx, structEnumsSQL, oid)
	if err != nil {
		return err
	}
	for rows.Next() {
		var col string
		var labels []string
		if err := rows.Scan(&col, &labels); err != nil {
			rows.Close()
			return err
		}
		if i, ok := byName[col]; ok && labels != nil {
			s.Columns[i].Choices = labels
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	rows, err = c.conn.Query(ctx, structChecksSQL, oid)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name, def string
		var cols []string
		if err := rows.Scan(&name, &def, &cols); err != nil {
			return err
		}
		for _, col := range cols {
			if i, ok := byName[col]; ok {
				s.Columns[i].Checks = append(s.Columns[i].Checks, name)
			}
		}
		if len(cols) == 1 {
			if i, ok := byName[cols[0]]; ok && len(s.Columns[i].Choices) == 0 {
				if choices := choicesFromCheck(def); choices != nil {
					s.Columns[i].Choices = choices
				}
			}
		}
	}
	return rows.Err()
}

var (
	quotedLiteral = regexp.MustCompile(`'((?:[^']|'')*)'`)
	// castsAndPunct is what may surround the literals of an IN list as
	// PostgreSQL writes it back: casts, parentheses, commas and spaces.
	castsAndPunct = regexp.MustCompile(`^[\s,()]*(::[a-z ]+(\[\])?[\s,()]*)*$`)
)

// choicesFromCheck reads the allowed values out of a check constraint that
// is only "column IN (literals)", which PostgreSQL writes back as
// CHECK ((status = ANY (ARRAY['pending'::text, 'paid'::text]))). Anything
// else gives nil.
func choicesFromCheck(def string) []string {
	upper := strings.ToUpper(def)
	if strings.Count(upper, " = ANY (") != 1 || strings.Count(upper, "ARRAY[") != 1 ||
		strings.Contains(upper, " AND ") || strings.Contains(upper, " OR ") || strings.Contains(upper, "NOT ") {
		return nil
	}
	start := strings.Index(def, "ARRAY[")
	if start < 0 {
		return nil
	}
	// The list ends at the first ] outside a quoted literal.
	list := def[start+len("ARRAY["):]
	end, quoted := -1, false
	for i := 0; i < len(list) && end < 0; i++ {
		switch {
		case list[i] == '\'':
			quoted = !quoted
		case list[i] == ']' && !quoted:
			end = i
		}
	}
	if end < 0 {
		return nil
	}
	list = list[:end]
	matches := quotedLiteral.FindAllStringSubmatch(list, -1)
	if len(matches) == 0 || !castsAndPunct.MatchString(quotedLiteral.ReplaceAllString(list, "")) {
		return nil
	}
	out := make([]string, len(matches))
	for i, m := range matches {
		out[i] = strings.ReplaceAll(m[1], "''", "'")
	}
	return out
}
