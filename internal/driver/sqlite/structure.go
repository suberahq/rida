package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// SQLite changes a column in place only to rename it, add one at the end or
// drop one nothing else uses. Anything else, a type, a default or NOT NULL,
// is done as SQLite's documentation says: a new table with the new
// definition, the rows copied into it, the old one dropped and the new one
// renamed, its indexes and triggers made again, all in one transaction with
// foreign keys checked at the end.

// sqlToken is a token of SQL text and where it is.
type sqlToken struct {
	text       string
	start, end int
	// kind is 'w' for a word or number, 'i' for a quoted name, 's' for a
	// string and 'p' for punctuation.
	kind byte
}

func isWordByte(b byte) bool {
	return b == '_' || b == '$' || b >= 0x80 || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// tokenize splits SQL into tokens, skipping spaces and comments.
func tokenize(src string) []sqlToken {
	var out []sqlToken
	for i := 0; i < len(src); {
		ch := src[i]
		switch {
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '\f':
			i++
		case ch == '-' && i+1 < len(src) && src[i+1] == '-':
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case ch == '/' && i+1 < len(src) && src[i+1] == '*':
			if j := strings.Index(src[i+2:], "*/"); j >= 0 {
				i += j + 4
			} else {
				i = len(src)
			}
		case ch == '\'' || ch == '"' || ch == '`':
			j := i + 1
			for j < len(src) {
				if src[j] == ch {
					if j+1 < len(src) && src[j+1] == ch {
						j += 2
						continue
					}
					break
				}
				j++
			}
			end := min(j+1, len(src))
			kind := byte('i')
			if ch == '\'' {
				kind = 's'
			}
			out = append(out, sqlToken{src[i:end], i, end, kind})
			i = end
		case ch == '[':
			end := len(src)
			if j := strings.IndexByte(src[i:], ']'); j >= 0 {
				end = i + j + 1
			}
			out = append(out, sqlToken{src[i:end], i, end, 'i'})
			i = end
		case isWordByte(ch):
			j := i
			for j < len(src) && isWordByte(src[j]) {
				j++
			}
			out = append(out, sqlToken{src[i:j], i, j, 'w'})
			i = j
		default:
			out = append(out, sqlToken{src[i : i+1], i, i + 1, 'p'})
			i++
		}
	}
	return out
}

// name is what a word or quoted name token names.
func (t sqlToken) name() string {
	if t.kind != 'i' || len(t.text) < 2 {
		return t.text
	}
	q := t.text[0]
	inner := t.text[1 : len(t.text)-1]
	if q == '[' {
		return inner
	}
	return strings.ReplaceAll(inner, string([]byte{q, q}), string(q))
}

func (t sqlToken) is(word string) bool { return t.kind == 'w' && strings.EqualFold(t.text, word) }

// mentions reports whether tokens name name, as a word or quoted.
func mentions(toks []sqlToken, name string) bool {
	for _, t := range toks {
		if (t.kind == 'w' || t.kind == 'i') && strings.EqualFold(t.name(), name) {
			return true
		}
	}
	return false
}

// tableDef is a CREATE TABLE statement taken apart.
type tableDef struct {
	// parts are the column definitions and table constraints, in order.
	parts []tablePart
	// tail follows the closing parenthesis: WITHOUT ROWID, STRICT.
	tail string
}

type tablePart struct {
	raw    string
	tokens []sqlToken
	// column is the column a definition defines; empty for a constraint.
	column string
	// typ and clauses are a column's type and constraints, as written.
	typ     string
	clauses []clause
}

type clause struct {
	// kind is the clause's first keyword, after any CONSTRAINT name:
	// PRIMARY, NOT, NULL, UNIQUE, CHECK, DEFAULT, COLLATE, REFERENCES,
	// GENERATED or AS.
	kind string
	raw  string
}

var clauseStart = map[string]bool{"CONSTRAINT": true, "PRIMARY": true, "NOT": true, "NULL": true, "UNIQUE": true,
	"CHECK": true, "DEFAULT": true, "COLLATE": true, "REFERENCES": true, "GENERATED": true, "AS": true}

var tableConstraint = map[string]bool{"CONSTRAINT": true, "PRIMARY": true, "UNIQUE": true, "CHECK": true, "FOREIGN": true}

// parseTable takes apart the CREATE TABLE statement src.
func parseTable(src string) (tableDef, error) {
	toks := tokenize(src)
	open := slices.IndexFunc(toks, func(t sqlToken) bool { return t.text == "(" })
	if open < 0 {
		return tableDef{}, errors.New("Rida could not read this table's definition")
	}
	var def tableDef
	depth, from := 0, open+1
	cut := func(to int) {
		if to <= from {
			return
		}
		p := tablePart{tokens: toks[from:to], raw: src[toks[from].start:toks[to-1].end]}
		first := strings.ToUpper(toks[from].text)
		if toks[from].kind == 'i' || !tableConstraint[first] {
			p.column = toks[from].name()
			p.typ, p.clauses = columnParts(src, toks[from+1:to])
		}
		def.parts = append(def.parts, p)
	}
	for i := open; i < len(toks); i++ {
		switch toks[i].text {
		case "(":
			depth++
		case ")":
			depth--
			if depth == 0 {
				cut(i)
				def.tail = strings.TrimSpace(src[toks[i].end:])
				return def, nil
			}
		case ",":
			if depth == 1 {
				cut(i)
				from = i + 1
			}
		}
	}
	return tableDef{}, errors.New("Rida could not read this table's definition")
}

// columnParts splits what follows a column's name into its type and its
// constraint clauses.
func columnParts(src string, toks []sqlToken) (string, []clause) {
	depth, typeEnd := 0, len(toks)
	for i, t := range toks {
		if t.kind == 'w' && depth == 0 && clauseStart[strings.ToUpper(t.text)] {
			typeEnd = i
			break
		}
		switch t.text {
		case "(":
			depth++
		case ")":
			depth--
		}
	}
	typ := ""
	if typeEnd > 0 {
		typ = src[toks[0].start:toks[typeEnd-1].end]
	}
	var out []clause
	var cur []sqlToken
	kind := ""
	flush := func() {
		if len(cur) > 0 {
			out = append(out, clause{kind: kind, raw: src[cur[0].start:cur[len(cur)-1].end]})
		}
		cur, kind = nil, ""
	}
	depth = 0
	for i := typeEnd; i < len(toks); i++ {
		t := toks[i]
		word := strings.ToUpper(t.text)
		if t.kind == 'w' && depth == 0 && clauseStart[word] {
			// NOT DEFERRABLE belongs to a REFERENCES clause.
			deferrable := word == "NOT" && i+1 < len(toks) && toks[i+1].is("DEFERRABLE")
			named := kind == "CONSTRAINT" && len(cur) == 2
			// GENERATED ALWAYS AS and NOT NULL are one clause each.
			generated := word == "AS" && kind == "GENERATED"
			notNull := word == "NULL" && len(cur) > 0 && cur[len(cur)-1].is("NOT")
			switch {
			case deferrable || generated || notNull:
			case named:
				kind = word
			default:
				flush()
				kind = word
			}
		}
		switch t.text {
		case "(":
			depth++
		case ")":
			depth--
		}
		cur = append(cur, t)
	}
	flush()
	return typ, out
}

// schemaObject is an index, trigger or view as sqlite_schema keeps it.
type schemaObject struct {
	name, sql string
	toks      []sqlToken
}

// tableSchema is what changing a table's structure needs to know of it.
type tableSchema struct {
	sql     string
	def     tableDef
	cols    []columnInfo
	strict  bool
	autoinc bool
	// indexes and triggers are the table's own that were made by a
	// statement; views and uses are the views, and the triggers of other
	// tables, that name it.
	indexes, triggers, views, uses []schemaObject
}

func (c *sqliteConn) tableSchema(ctx context.Context, table string) (tableSchema, error) {
	var s tableSchema
	if err := c.conn.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE type = 'table' AND name = ?1", table).Scan(&s.sql); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return s, fmt.Errorf("%s is not a table, so its structure cannot be changed", table)
		}
		return s, err
	}
	def, err := parseTable(s.sql)
	if err != nil {
		return s, err
	}
	s.def = def
	for t := range strings.SplitSeq(def.tail, ",") {
		if strings.EqualFold(strings.TrimSpace(t), "STRICT") {
			s.strict = true
		}
	}
	s.autoinc = slices.ContainsFunc(tokenize(s.sql), func(t sqlToken) bool { return t.is("AUTOINCREMENT") })
	if s.cols, err = c.columnInfo(ctx, table); err != nil {
		return s, err
	}
	rows, err := c.conn.QueryContext(ctx, "SELECT type, name, tbl_name, sql FROM sqlite_schema WHERE type IN ('index', 'trigger', 'view') AND sql IS NOT NULL ORDER BY rowid")
	if err != nil {
		return s, err
	}
	defer rows.Close()
	for rows.Next() {
		var typ, name, tbl, text string
		if err := rows.Scan(&typ, &name, &tbl, &text); err != nil {
			return s, err
		}
		o := schemaObject{name: name, sql: text, toks: tokenize(text)}
		switch {
		case typ == "index" && strings.EqualFold(tbl, table):
			s.indexes = append(s.indexes, o)
		case typ == "trigger" && strings.EqualFold(tbl, table):
			s.triggers = append(s.triggers, o)
		case typ == "view" && mentions(o.toks, table):
			s.views = append(s.views, o)
		case typ == "trigger" && mentions(o.toks, table):
			s.uses = append(s.uses, o)
		}
	}
	return s, rows.Err()
}

func (s tableSchema) column(name string) (columnInfo, bool) {
	for _, c := range s.cols {
		if strings.EqualFold(c.name, name) {
			return c, true
		}
	}
	return columnInfo{}, false
}

var (
	literalDefault = regexp.MustCompile(`(?i)^(?:'(?:[^']|'')*'|[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:e[+-]?\d+)?|0x[0-9a-f]+|x'[0-9a-f]*'|null|true|false|current_time|current_date|current_timestamp)$`)
	strictTypes    = []string{"INT", "INTEGER", "REAL", "TEXT", "BLOB", "ANY"}
)

// columnDefault makes a default the user wrote fit a column definition:
// one expression, in parentheses unless it is a literal, that SQLite can
// work out.
func (c *sqliteConn) columnDefault(ctx context.Context, d string) (string, error) {
	if d == "" {
		return "", nil
	}
	toks := tokenize(d)
	// Between tokens there is only space, unless a comment was skipped.
	at := 0
	for _, t := range append(toks, sqlToken{start: len(d)}) {
		if strings.TrimSpace(d[at:t.start]) != "" {
			return "", errors.New("a default cannot hold a comment")
		}
		at = t.end
	}
	depth := 0
	wrapped := len(toks) > 0 && toks[0].text == "("
	for i, t := range toks {
		switch t.text {
		case "(":
			depth++
		case ")":
			depth--
			if depth == 0 && i < len(toks)-1 {
				wrapped = false
			}
		case ";":
			return "", errors.New("a default is one expression, without a semicolon")
		}
		if depth < 0 {
			return "", fmt.Errorf("the default %s has a ) with no ( before it", d)
		}
	}
	if depth != 0 {
		return "", fmt.Errorf("the default %s leaves a ( open", d)
	}
	if !literalDefault.MatchString(d) && !wrapped {
		d = "(" + d + ")"
	}
	var v any
	if err := c.conn.QueryRowContext(ctx, "SELECT "+d).Scan(&v); err != nil {
		return "", fmt.Errorf("SQLite cannot work out the default %s: %s", d, sqliteMessage(err))
	}
	return d, nil
}

// sameDefault reports whether a default as the user wrote it is the one a
// column has.
func sameDefault(user, cur string) bool {
	user, cur = strings.TrimSpace(user), strings.TrimSpace(cur)
	return user == cur || "("+user+")" == cur
}

// sqliteMessage is an error's text without the driver's prefix.
func sqliteMessage(err error) string {
	s := err.Error()
	if i := strings.Index(s, ": "); i >= 0 && strings.HasPrefix(s, "SQL logic error") {
		s = s[i+2:]
	}
	return strings.TrimSuffix(strings.TrimSuffix(s, " (1)"), " (19)")
}

// structPlan is a plan with what applying it checks.
type structPlan struct {
	driver.StructurePlan
	rebuild bool
	// views name the table; after a rebuild each must still work.
	views []string
}

func (c *sqliteConn) PlanStructure(ctx context.Context, o driver.Object, changes []driver.ColumnChange) (driver.StructurePlan, error) {
	if c.InTransaction() {
		return driver.StructurePlan{}, driver.ErrInTransaction
	}
	p, err := c.planStructure(ctx, o, changes)
	return p.StructurePlan, err
}

// colAlter is what becomes of an existing column.
type colAlter struct {
	final   string
	typ     *string
	dflt    *string
	notNull *bool
}

func (c *sqliteConn) planStructure(ctx context.Context, o driver.Object, changes []driver.ColumnChange) (structPlan, error) {
	sp := structPlan{StructurePlan: driver.StructurePlan{Statements: []string{}, Warnings: []string{}}}
	p := &sp.StructurePlan
	s, err := c.tableSchema(ctx, o.Name)
	if err != nil {
		return sp, err
	}
	q := dialect{}.QuoteIdent
	table := q(o.Name)
	warn := func(format string, args ...any) { p.Warnings = append(p.Warnings, fmt.Sprintf(format, args...)) }
	strictType := func(col, typ string) error {
		if s.strict && !slices.ContainsFunc(strictTypes, func(t string) bool { return strings.EqualFold(t, typ) }) {
			return fmt.Errorf("%s is a STRICT table, so %s must be INT, INTEGER, REAL, TEXT, BLOB or ANY", o.Name, col)
		}
		return nil
	}
	var rows int64 = -1
	countRows := func(where string) int64 {
		cctx, cancel := context.WithTimeout(ctx, countTimeout)
		defer cancel()
		var n int64
		if err := c.conn.QueryRowContext(cctx, "SELECT count(*) FROM "+table+where).Scan(&n); err != nil {
			return -1
		}
		return n
	}

	type colAdd struct {
		name, typ, dflt string
		notNull         bool
	}
	var adds []colAdd
	var renames [][2]string
	var drops []string
	alters := map[string]*colAlter{}
	final := map[string]bool{}
	for _, col := range s.cols {
		final[strings.ToLower(col.name)] = true
	}
	added, changed, dropped := 0, 0, 0

	for _, ch := range changes {
		ch.Name = strings.TrimSpace(ch.Name)
		ch.NewName = strings.TrimSpace(ch.NewName)
		ch.Type = strings.TrimSpace(ch.Type)
		ch.Default = strings.TrimSpace(ch.Default)

		if ch.Name == "" {
			if ch.Drop {
				continue
			}
			if ch.NewName == "" {
				return sp, errors.New("a new column needs a name")
			}
			if ch.Type == "" && s.strict {
				return sp, fmt.Errorf("the new column %s needs a type", ch.NewName)
			}
			if ch.Type != "" && !driver.ValidTypeName(ch.Type) {
				return sp, fmt.Errorf("%s is not a type SQLite takes", ch.Type)
			}
			if err := strictType(ch.NewName, ch.Type); err != nil {
				return sp, err
			}
			d, err := c.columnDefault(ctx, ch.Default)
			if err != nil {
				return sp, err
			}
			if final[strings.ToLower(ch.NewName)] {
				return sp, fmt.Errorf("%s already has a column named %s", o.Name, ch.NewName)
			}
			final[strings.ToLower(ch.NewName)] = true
			adds = append(adds, colAdd{ch.NewName, ch.Type, d, ch.NotNull})
			added++
			continue
		}

		col, ok := s.column(ch.Name)
		if !ok {
			return sp, fmt.Errorf("%s has no column %s; read the structure again", o.Name, ch.Name)
		}
		if ch.Drop {
			if col.pk > 0 {
				return sp, fmt.Errorf("%s is in the primary key of %s, so SQLite cannot drop it", col.name, o.Name)
			}
			for _, part := range s.def.parts {
				if part.column == "" && mentions(part.tokens[1:], col.name) {
					return sp, fmt.Errorf("%s is in %s, so dropping it needs that changed first", col.name, part.raw)
				}
				if part.column != "" && !strings.EqualFold(part.column, col.name) {
					for _, cl := range part.clauses {
						if (cl.kind == "GENERATED" || cl.kind == "AS" || cl.kind == "CHECK") && mentions(tokenize(cl.raw), col.name) {
							return sp, fmt.Errorf("%s is read by %s's %s, so dropping it needs that changed first", col.name, part.column, strings.ToLower(cl.kind))
						}
					}
				}
			}
			for _, v := range s.views {
				if mentions(v.toks, col.name) {
					warn("%s reads %s, so dropping it fails until the view is changed.", v.name, col.name)
				}
			}
			for _, t := range append(slices.Clone(s.triggers), s.uses...) {
				if mentions(t.toks, col.name) {
					warn("The trigger %s uses %s, so dropping it fails until the trigger is changed.", t.name, col.name)
				}
			}
			drops = append(drops, col.name)
			delete(final, strings.ToLower(col.name))
			dropped++
			continue
		}

		a := &colAlter{final: col.name}
		if ch.NewName != "" && ch.NewName != col.name {
			if strings.EqualFold(ch.NewName, col.name) {
				// SQLite's names ignore case, so only the spelling changes.
				renames = append(renames, [2]string{col.name, ch.NewName})
			} else {
				if final[strings.ToLower(ch.NewName)] {
					return sp, fmt.Errorf("%s already has a column named %s", o.Name, ch.NewName)
				}
				delete(final, strings.ToLower(col.name))
				final[strings.ToLower(ch.NewName)] = true
				renames = append(renames, [2]string{col.name, ch.NewName})
			}
			a.final = ch.NewName
		}
		fixed := col.hidden >= 2
		if ch.Type != "" && !strings.EqualFold(ch.Type, col.typ) {
			if fixed {
				return sp, fmt.Errorf("%s is a generated column; Rida does not change its type", col.name)
			}
			if !driver.ValidTypeName(ch.Type) {
				return sp, fmt.Errorf("%s is not a type SQLite takes", ch.Type)
			}
			if err := strictType(col.name, ch.Type); err != nil {
				return sp, err
			}
			a.typ = &ch.Type
			if col.pk > 0 && strings.EqualFold(col.typ, "integer") {
				warn("%s is the table's row id now; as %s it becomes an ordinary key, and rows get hidden row ids of their own.", a.final, ch.Type)
			}
			if s.strict {
				warn("Every value in %s must be %s, or the change stops.", a.final, ch.Type)
			} else {
				warn("SQLite turns values in %s into %s where it can and keeps the others as they are.", a.final, ch.Type)
			}
		}
		if !sameDefault(ch.Default, col.dflt.String) {
			if fixed {
				return sp, fmt.Errorf("%s is a generated column; Rida does not change its default", col.name)
			}
			d, err := c.columnDefault(ctx, ch.Default)
			if err != nil {
				return sp, err
			}
			a.dflt = &d
		}
		if ch.NotNull != col.notNull {
			if fixed {
				return sp, fmt.Errorf("%s is a generated column; Rida does not change whether it may be NULL", col.name)
			}
			if !ch.NotNull && col.pk > 0 && s.withoutRowid() {
				return sp, fmt.Errorf("%s is in the primary key, which needs it NOT NULL", col.name)
			}
			nn := ch.NotNull
			a.notNull = &nn
			if nn {
				switch n := countRows(" WHERE " + q(col.name) + " IS NULL"); {
				case n > 0:
					warn("%s of %s have no value in %s, so setting it NOT NULL fails until they have one.", plural(n, "row"), o.Name, a.final)
				case n < 0:
					warn("Setting %s NOT NULL fails if any row has no value in it.", a.final)
				}
			}
		}
		if a.typ != nil || a.dflt != nil || a.notNull != nil {
			alters[strings.ToLower(col.name)] = a
			sp.rebuild = true
		}
		if a.typ != nil || a.dflt != nil || a.notNull != nil || a.final != col.name {
			changed++
		}
	}

	// A column can be added in place only without a key, and with a
	// default that is a constant, which a NOT NULL one must have.
	for _, a := range adds {
		if a.notNull && a.dflt == "" {
			sp.rebuild = true
			if rows < 0 {
				rows = countRows("")
			}
			if rows != 0 {
				warn("%s is NOT NULL without a default, so adding it fails unless %s is empty.", a.name, o.Name)
			}
		}
		if strings.HasPrefix(a.dflt, "(") || strings.HasPrefix(strings.ToUpper(a.dflt), "CURRENT_") {
			sp.rebuild = true
		}
	}
	// A column in place is dropped only when no key or index holds it.
	for _, d := range drops {
		col, _ := s.column(d)
		if col.pk > 0 {
			continue
		}
		for _, part := range s.def.parts {
			if strings.EqualFold(part.column, d) {
				for _, cl := range part.clauses {
					if cl.kind == "UNIQUE" || cl.kind == "REFERENCES" {
						sp.rebuild = true
					}
				}
			}
		}
	}

	if len(adds)+len(renames)+len(drops)+len(alters) == 0 {
		return sp, driver.ErrNoChanges
	}

	for _, r := range renames {
		p.Statements = append(p.Statements, fmt.Sprintf("ALTER TABLE %s RENAME COLUMN %s TO %s;", table, q(r[0]), q(r[1])))
	}
	// Indexes on a dropped column go with it.
	var goneIndexes []string
	for _, ix := range s.indexes {
		open := slices.IndexFunc(ix.toks, func(t sqlToken) bool { return t.text == "(" })
		for _, d := range drops {
			if open >= 0 && mentions(ix.toks[open:], d) {
				goneIndexes = append(goneIndexes, ix.name)
				warn("The index %s, which uses %s, is dropped with it.", ix.name, d)
				break
			}
		}
	}

	addDef := func(a colAdd) string {
		out := q(a.name)
		if a.typ != "" {
			out += " " + a.typ
		}
		if a.dflt != "" {
			out += " DEFAULT " + a.dflt
		}
		if a.notNull {
			out += " NOT NULL"
		}
		return out
	}

	if !sp.rebuild {
		for _, ix := range goneIndexes {
			p.Statements = append(p.Statements, "DROP INDEX "+q(ix)+";")
		}
		for _, d := range drops {
			p.Statements = append(p.Statements, fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s;", table, q(d)))
		}
		for _, a := range adds {
			p.Statements = append(p.Statements, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s;", table, addDef(a)))
		}
		p.Rewrites = len(drops) > 0
	} else {
		// The table as the renames leave it: rename, read and roll back.
		after := s
		if len(renames) > 0 {
			if _, err := c.conn.ExecContext(ctx, "SAVEPOINT rida_plan"); err != nil {
				return sp, err
			}
			var rerr error
			for _, st := range p.Statements {
				if _, rerr = c.conn.ExecContext(ctx, st); rerr != nil {
					break
				}
			}
			if rerr == nil {
				after, rerr = c.tableSchema(ctx, o.Name)
			}
			_, _ = c.conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK TO rida_plan")
			_, _ = c.conn.ExecContext(context.WithoutCancel(ctx), "RELEASE rida_plan")
			if rerr != nil {
				return sp, fmt.Errorf("renaming fails: %s", sqliteMessage(rerr))
			}
		}
		renamed := func(name string) string {
			for _, r := range renames {
				if strings.EqualFold(r[0], name) {
					return r[1]
				}
			}
			return name
		}

		newName := "rida_new_" + o.Name
		var exists int
		if c.conn.QueryRowContext(ctx, "SELECT 1 FROM sqlite_schema WHERE name = ?1", newName).Scan(&exists) == nil {
			return sp, fmt.Errorf("%s already exists, maybe left by a change that stopped; drop it first", newName)
		}

		var parts, copied []string
		for _, part := range after.def.parts {
			if part.column == "" {
				parts = append(parts, part.raw)
				continue
			}
			// The column as it was, before any rename.
			var orig columnInfo
			for _, col := range s.cols {
				if strings.EqualFold(renamed(col.name), part.column) {
					orig = col
				}
			}
			if slices.ContainsFunc(drops, func(d string) bool { return strings.EqualFold(d, orig.name) }) {
				continue
			}
			if orig.hidden < 2 {
				copied = append(copied, q(part.column))
			}
			a := alters[strings.ToLower(orig.name)]
			if a == nil {
				parts = append(parts, part.raw)
				continue
			}
			def := part.tokens[0].text
			typ := part.typ
			if a.typ != nil {
				typ = *a.typ
			}
			if typ != "" {
				def += " " + typ
			}
			notNull := orig.notNull
			if a.notNull != nil {
				notNull = *a.notNull
			}
			dflt := ""
			for _, cl := range part.clauses {
				switch {
				case cl.kind == "DEFAULT":
					if a.dflt == nil {
						dflt = cl.raw
					}
				case cl.kind == "NOT" || cl.kind == "NULL":
					// Written again below.
				default:
					def += " " + cl.raw
				}
			}
			if a.dflt != nil && *a.dflt != "" {
				dflt = "DEFAULT " + *a.dflt
			}
			if dflt != "" {
				def += " " + dflt
			}
			if notNull {
				def += " NOT NULL"
			}
			parts = append(parts, def)
		}
		for _, a := range adds {
			// New columns go after the other columns, before the table's
			// constraints.
			at := slices.IndexFunc(parts, func(raw string) bool {
				t := tokenize(raw)
				return len(t) > 0 && t[0].kind == 'w' && tableConstraint[strings.ToUpper(t[0].text)]
			})
			if at < 0 {
				at = len(parts)
			}
			parts = slices.Insert(parts, at, addDef(a))
		}
		create := "CREATE TABLE " + q(newName) + " (\n  " + strings.Join(parts, ",\n  ") + "\n)"
		if after.def.tail != "" {
			create += " " + after.def.tail
		}
		p.Statements = append(p.Statements, create+";")
		cols := strings.Join(copied, ", ")
		p.Statements = append(p.Statements, fmt.Sprintf("INSERT INTO %s (%s)\n  SELECT %s FROM %s;", q(newName), cols, cols, table))
		if s.autoinc {
			// The new table counts on from where the old one got to.
			p.Statements = append(p.Statements,
				fmt.Sprintf("DELETE FROM sqlite_sequence WHERE name = %s;", sqlString(newName)),
				fmt.Sprintf("INSERT INTO sqlite_sequence (name, seq)\n  SELECT %s, seq FROM sqlite_sequence WHERE name = %s;", sqlString(newName), sqlString(o.Name)))
		}
		// The views and triggers that name the table still name it after
		// the swap; legacy_alter_table keeps the rename from reading them
		// while the table is away. Each view is checked before the commit.
		p.Statements = append(p.Statements,
			"DROP TABLE "+table+";",
			"PRAGMA legacy_alter_table = ON;",
			fmt.Sprintf("ALTER TABLE %s RENAME TO %s;", q(newName), table),
			"PRAGMA legacy_alter_table = OFF;")
		for _, ix := range after.indexes {
			if !slices.Contains(goneIndexes, ix.name) {
				p.Statements = append(p.Statements, ix.sql+";")
			}
		}
		for _, t := range after.triggers {
			p.Statements = append(p.Statements, t.sql+";")
		}
		for _, v := range s.views {
			sp.views = append(sp.views, v.name)
		}
		p.Rewrites = true
	}

	if p.Rewrites {
		p.Lock = "Other connections wait to write to the file while the table is copied"
	} else {
		p.Lock = "Brief, the table's definition only"
	}
	var summary []string
	for _, x := range []struct {
		n    int
		verb string
	}{{added, "added"}, {changed, "changed"}, {dropped, "dropped"}} {
		if x.n == 1 {
			summary = append(summary, "1 column "+x.verb)
		} else if x.n > 1 {
			summary = append(summary, fmt.Sprintf("%d columns %s", x.n, x.verb))
		}
	}
	p.Summary = strings.Join(summary, ", ")
	return sp, nil
}

// withoutRowid is true for a WITHOUT ROWID table, whose primary key may
// not hold NULL. An ordinary table's may, for old times' sake.
func (s tableSchema) withoutRowid() bool {
	return strings.Contains(strings.ToUpper(s.def.tail), "WITHOUT")
}

// sqlString writes s as an SQL string.
func sqlString(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func (c *sqliteConn) ApplyStructure(ctx context.Context, o driver.Object, changes []driver.ColumnChange, lockWait time.Duration) (driver.StructurePlan, error) {
	if c.InTransaction() {
		return driver.StructurePlan{}, driver.ErrInTransaction
	}
	sp, err := c.planStructure(ctx, o, changes)
	p := sp.StructurePlan
	if err != nil {
		return p, err
	}
	wait := max(lockWait.Milliseconds(), 1)
	if _, err := c.conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout = %d", wait)); err != nil {
		return p, err
	}
	defer c.conn.ExecContext(context.WithoutCancel(ctx), fmt.Sprintf("PRAGMA busy_timeout = %d", busyTimeout.Milliseconds()))
	if sp.rebuild {
		// Dropping the old table must not delete or check the rows that
		// point at it; foreign keys are checked before the commit instead.
		// SQLite changes this only outside a transaction.
		if _, err := c.conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
			return p, err
		}
		defer c.conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA foreign_keys = ON")
	}
	if _, err := c.conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		if busy(err) {
			return p, driver.ErrTableBusy
		}
		return p, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = c.conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	for _, st := range p.Statements {
		if _, err := c.conn.ExecContext(ctx, st); err != nil {
			if busy(err) {
				return p, driver.ErrTableBusy
			}
			return p, structError(o.Name, err)
		}
	}
	if sp.rebuild {
		for _, v := range sp.views {
			rows, err := c.conn.QueryContext(ctx, "SELECT * FROM "+dialect{}.QuoteIdent(v)+" LIMIT 0")
			if err != nil {
				return p, fmt.Errorf("the view %s would stop working: %s; nothing was changed", v, sqliteMessage(err))
			}
			rows.Close()
		}
		var n int64
		if err := c.conn.QueryRowContext(ctx, "SELECT count(*) FROM pragma_foreign_key_check(?1)", o.Name).Scan(&n); err != nil {
			return p, structError(o.Name, err)
		}
		if n > 0 {
			return p, fmt.Errorf("%s of %s would point at rows that do not exist; nothing was changed", plural(n, "row"), o.Name)
		}
	}
	if _, err := c.conn.ExecContext(ctx, "COMMIT"); err != nil {
		return p, structError(o.Name, err)
	}
	committed = true
	return p, nil
}

func busy(err error) bool {
	return strings.Contains(err.Error(), "database is locked") || strings.Contains(err.Error(), "SQLITE_BUSY")
}

var notNullFailed = regexp.MustCompile(`NOT NULL constraint failed: [^.]+\.(\S+)`)

// structError says in words why a statement of a structure change failed.
// Nothing was changed: the transaction is rolled back.
func structError(table string, err error) error {
	msg := strings.ReplaceAll(sqliteMessage(err), "rida_new_"+table, table)
	switch {
	case notNullFailed.MatchString(msg):
		col := notNullFailed.FindStringSubmatch(msg)[1]
		return fmt.Errorf("some rows of %s have no value in %s, so it cannot be NOT NULL; give them one first. Nothing was changed", table, col)
	case strings.Contains(msg, "Cannot add a NOT NULL column with default value NULL"):
		return fmt.Errorf("a NOT NULL column needs a default while %s has rows. Nothing was changed", table)
	case strings.Contains(msg, "cannot store"):
		return fmt.Errorf("a value does not fit its new type: %s. Nothing was changed", msg)
	case strings.Contains(msg, "UNIQUE constraint failed"):
		return fmt.Errorf("rows of %s share a value that must be unique: %s. Nothing was changed", table, msg)
	}
	return fmt.Errorf("%s. Nothing was changed", msg)
}
