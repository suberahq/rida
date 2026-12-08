package postgres

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/suberahq/rida/internal/driver"
)

// rowTable is what writing rows of a table needs to know about it.
type rowTable struct {
	name   string // schema.table, quoted as needed
	cols   []rowCol
	byName map[string]int
	key    []string // primary key columns, in key order
	checks []rowCheck
	fks    []rowFK // foreign keys of this table
	refs   []rowFK // foreign keys of other tables pointing here
	trigs  []rowTrigger
}

type rowCol struct {
	name, typ  string // typ as format_type writes it
	notNull    bool
	hasDefault bool
	// readOnly is true for generated columns and identity columns that
	// are GENERATED ALWAYS.
	readOnly bool
}

type rowCheck struct {
	name, expr string
	cols       []string
}

type rowFK struct {
	name               string
	table              string // the other table, as regclass writes it
	cols, refCols      []string
	refTypes           []string // types of refCols
	onDelete           byte     // confdeltype: a, r, c, n, d
	childCols, keyCols []string // for refs: child columns, and the key columns here they match
}

type rowTrigger struct {
	name   string
	tgtype int16
	cols   []string // UPDATE OF these columns; empty for any
	when   bool
}

const rowColsSQL = `
SELECT a.attname, pg_catalog.format_type(a.atttypid, a.atttypmod), a.attnotnull, a.atthasdef OR a.attidentity <> '',
       a.attidentity = 'a' OR a.attgenerated <> '',
       coalesce(array_position(k.conkey, a.attnum), 0)
FROM pg_catalog.pg_attribute a
LEFT JOIN pg_catalog.pg_constraint k ON k.conrelid = a.attrelid AND k.contype = 'p'
WHERE a.attrelid = $1 AND a.attnum > 0 AND NOT a.attisdropped
ORDER BY a.attnum`

const rowChecksSQL = `
SELECT c.conname, pg_catalog.pg_get_constraintdef(c.oid),
       ARRAY(SELECT a.attname::text FROM pg_catalog.pg_attribute a
             WHERE a.attrelid = c.conrelid AND a.attnum = ANY (c.conkey) ORDER BY a.attnum)
FROM pg_catalog.pg_constraint c
WHERE c.conrelid = $1 AND c.contype = 'c'`

// rowFKsSQL lists foreign keys from the table ($2 = false) or pointing at
// it ($2 = true), with columns in key order.
const rowFKsSQL = `
SELECT c.conname,
       CASE WHEN $2 THEN c.conrelid ELSE c.confrelid END::pg_catalog.regclass::text,
       ARRAY(SELECT a.attname::text FROM unnest(c.conkey) WITH ORDINALITY k(n, i)
             JOIN pg_catalog.pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.n ORDER BY k.i),
       ARRAY(SELECT a.attname::text FROM unnest(c.confkey) WITH ORDINALITY k(n, i)
             JOIN pg_catalog.pg_attribute a ON a.attrelid = c.confrelid AND a.attnum = k.n ORDER BY k.i),
       ARRAY(SELECT pg_catalog.format_type(a.atttypid, a.atttypmod) FROM unnest(c.confkey) WITH ORDINALITY k(n, i)
             JOIN pg_catalog.pg_attribute a ON a.attrelid = c.confrelid AND a.attnum = k.n ORDER BY k.i),
       c.confdeltype::text
FROM pg_catalog.pg_constraint c
WHERE c.contype = 'f' AND (CASE WHEN $2 THEN c.confrelid ELSE c.conrelid END) = $1
ORDER BY c.conname`

const rowTriggersSQL = `
SELECT t.tgname, t.tgtype,
       ARRAY(SELECT a.attname::text FROM pg_catalog.pg_attribute a
             WHERE a.attrelid = t.tgrelid AND a.attnum = ANY (t.tgattr::int2[])),
       t.tgqual IS NOT NULL
FROM pg_catalog.pg_trigger t
WHERE t.tgrelid = $1 AND NOT t.tgisinternal AND t.tgenabled <> 'D'
ORDER BY t.tgname`

func (c *pgConn) rowTable(ctx context.Context, o driver.Object) (*rowTable, error) {
	oid, err := tableOID(o)
	if err != nil {
		return nil, err
	}
	t := &rowTable{name: tableName(o), byName: map[string]int{}}
	rows, err := c.conn.Query(ctx, rowColsSQL, oid)
	if err != nil {
		return nil, err
	}
	keyAt := map[int]string{}
	for rows.Next() {
		var col rowCol
		var keyPos int
		if err := rows.Scan(&col.name, &col.typ, &col.notNull, &col.hasDefault, &col.readOnly, &keyPos); err != nil {
			rows.Close()
			return nil, err
		}
		if keyPos > 0 {
			keyAt[keyPos] = col.name
		}
		t.byName[col.name] = len(t.cols)
		t.cols = append(t.cols, col)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := 1; i <= len(keyAt); i++ {
		t.key = append(t.key, keyAt[i])
	}

	rows, err = c.conn.Query(ctx, rowChecksSQL, oid)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var k rowCheck
		var def string
		if err := rows.Scan(&k.name, &def, &k.cols); err != nil {
			rows.Close()
			return nil, err
		}
		// "CHECK (expr)" or "CHECK (expr) NOT VALID".
		def = strings.TrimSuffix(def, " NOT VALID")
		if strings.HasPrefix(def, "CHECK ") {
			k.expr = strings.TrimPrefix(def, "CHECK ")
			t.checks = append(t.checks, k)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for _, incoming := range []bool{false, true} {
		rows, err = c.conn.Query(ctx, rowFKsSQL, oid, incoming)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var fk rowFK
			var del string
			if err := rows.Scan(&fk.name, &fk.table, &fk.cols, &fk.refCols, &fk.refTypes, &del); err != nil {
				rows.Close()
				return nil, err
			}
			if del != "" {
				fk.onDelete = del[0]
			}
			if incoming {
				fk.childCols, fk.keyCols = fk.cols, fk.refCols
				t.refs = append(t.refs, fk)
			} else {
				t.fks = append(t.fks, fk)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	rows, err = c.conn.Query(ctx, rowTriggersSQL, oid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var tr rowTrigger
		if err := rows.Scan(&tr.name, &tr.tgtype, &tr.cols, &tr.when); err != nil {
			return nil, err
		}
		t.trigs = append(t.trigs, tr)
	}
	return t, rows.Err()
}

// serverMajor is the server's major version, such as 16, or 0 if unknown.
func (c *pgConn) serverMajor() int {
	n, _ := strconv.Atoi(leadingDigits.FindString(c.conn.PgConn().ParameterStatus("server_version")))
	return n
}

// tableName writes a table's name for SQL, quoting only what needs it.
func tableName(o driver.Object) string {
	return sqlName(o.Schema) + "." + sqlName(o.Name)
}

// sqlName writes a name for SQL, quoting only what needs it.
func sqlName(name string) string {
	if plain(name) {
		return name
	}
	return pgx.Identifier{name}.Sanitize()
}

var leadingDigits = regexp.MustCompile(`^\d+`)

var numberLiteral = regexp.MustCompile(`^-?(\d+(\.\d*)?|\.\d+)([eE][-+]?\d+)?$`)

// literal writes a value as SQL for reading: numbers and booleans bare in
// columns of those types, NULL, and everything else as a quoted string,
// which PostgreSQL reads as the column's type.
func literal(v *string, typ string) string {
	if v == nil {
		return "NULL"
	}
	switch {
	case isNumberType(typ) && numberLiteral.MatchString(*v):
		return *v
	case typ == "boolean" && (*v == "true" || *v == "false"):
		return *v
	}
	return "'" + strings.ReplaceAll(*v, "'", "''") + "'"
}

func isNumberType(typ string) bool {
	for _, p := range []string{"smallint", "integer", "bigint", "numeric", "real", "double precision"} {
		if typ == p || strings.HasPrefix(typ, p+"(") {
			return true
		}
	}
	return false
}

// columnsOf lists the columns of t that a change gives values for, in the
// table's order.
func (t *rowTable) columnsOf(values map[string]*string) []rowCol {
	var out []rowCol
	for _, col := range t.cols {
		if _, ok := values[col.name]; ok {
			out = append(out, col)
		}
	}
	return out
}

// preview writes a change as SQL with its values in it, for reading.
func (t *rowTable) preview(ch driver.RowChange) string {
	where := func() string {
		var parts []string
		for _, k := range t.key {
			v := ch.Key[k]
			parts = append(parts, sqlName(k)+" = "+literal(&v, t.cols[t.byName[k]].typ))
		}
		return strings.Join(parts, " AND ")
	}
	switch ch.Kind {
	case driver.RowInsert:
		cols := t.columnsOf(ch.Values)
		if len(cols) == 0 {
			return "INSERT INTO " + t.name + " DEFAULT VALUES;"
		}
		names, vals := make([]string, len(cols)), make([]string, len(cols))
		for i, col := range cols {
			names[i], vals[i] = sqlName(col.name), literal(ch.Values[col.name], col.typ)
		}
		return "INSERT INTO " + t.name + " (" + strings.Join(names, ", ") + ")\nVALUES (" + strings.Join(vals, ", ") + ");"
	case driver.RowUpdate:
		var sets []string
		for _, col := range t.columnsOf(ch.Values) {
			sets = append(sets, sqlName(col.name)+" = "+literal(ch.Values[col.name], col.typ))
		}
		return "UPDATE " + t.name + "\nSET " + strings.Join(sets, ",\n    ") + "\nWHERE " + where() + ";"
	default:
		return "DELETE FROM " + t.name + "\nWHERE " + where() + ";"
	}
}

// shape finds what a change asks for that cannot be done at all: a missing
// key, an unknown or read-only column, a NULL where none is allowed.
func (t *rowTable) shape(i int, ch driver.RowChange) []driver.RowProblem {
	var out []driver.RowProblem
	add := func(col, msg string) { out = append(out, driver.RowProblem{Change: i, Column: col, Message: msg}) }
	if ch.Kind != driver.RowInsert {
		for _, k := range t.key {
			if _, ok := ch.Key[k]; !ok {
				add(k, "The row's key "+k+" is missing.")
			}
		}
	}
	if ch.Kind == driver.RowDelete {
		return out
	}
	if ch.Kind == driver.RowUpdate && len(ch.Values) == 0 {
		add("", "Nothing is changed.")
	}
	for name, v := range ch.Values {
		at, ok := t.byName[name]
		if !ok {
			add(name, "The table has no column "+name+".")
			continue
		}
		col := t.cols[at]
		switch {
		case col.readOnly:
			add(name, name+" is generated by the database and cannot be set.")
		case v == nil && col.notNull:
			add(name, name+" cannot be NULL.")
		}
	}
	if ch.Kind == driver.RowInsert {
		for _, col := range t.cols {
			if _, ok := ch.Values[col.name]; !ok && col.notNull && !col.hasDefault && !col.readOnly {
				add(col.name, col.name+" needs a value: it cannot be NULL and has no default.")
			}
		}
	}
	return out
}

// after is the row as a change leaves it, for checking: the original row
// with the new values over it. Columns an insert leaves to their default
// are left out.
func after(ch driver.RowChange) map[string]*string {
	row := map[string]*string{}
	if ch.Kind == driver.RowUpdate {
		for k, v := range ch.Original {
			row[k] = v
		}
	}
	for k, v := range ch.Values {
		row[k] = v
	}
	return row
}

func (c *pgConn) CheckRows(ctx context.Context, o driver.Object, changes []driver.RowChange) (driver.RowsPlan, error) {
	if c.conn.PgConn().TxStatus() != 'I' {
		return driver.RowsPlan{}, driver.ErrInTransaction
	}
	t, err := c.rowTable(ctx, o)
	if err != nil {
		return driver.RowsPlan{}, err
	}
	if len(t.key) == 0 {
		return driver.RowsPlan{}, driver.ErrNoPrimaryKey
	}
	return c.checkRows(ctx, t, changes)
}

func (c *pgConn) checkRows(ctx context.Context, t *rowTable, changes []driver.RowChange) (driver.RowsPlan, error) {
	p := driver.RowsPlan{Statements: []string{}, Problems: []driver.RowProblem{}, Triggers: []string{}, Effects: []string{}}
	for i, ch := range changes {
		switch ch.Kind {
		case driver.RowInsert, driver.RowUpdate, driver.RowDelete:
		default:
			return p, fmt.Errorf("change %d: unknown kind %q", i+1, ch.Kind)
		}
		p.Statements = append(p.Statements, t.preview(ch))
		p.Problems = append(p.Problems, t.shape(i, ch)...)
	}
	p.Triggers = t.firing(changes)

	// The rest reads the database, inside a read-only transaction with a
	// short time limit so a slow check never holds anything up.
	if _, err := c.conn.Exec(ctx, "BEGIN READ ONLY", pgx.QueryExecModeSimpleProtocol); err != nil {
		return p, err
	}
	defer c.conn.Exec(context.WithoutCancel(ctx), "ROLLBACK", pgx.QueryExecModeSimpleProtocol)
	if _, err := c.conn.Exec(ctx, "SET LOCAL statement_timeout = '3s'", pgx.QueryExecModeSimpleProtocol); err != nil {
		return p, err
	}
	for i, ch := range changes {
		if slices.ContainsFunc(p.Problems, func(pr driver.RowProblem) bool { return pr.Change == i }) {
			continue
		}
		probs, effects, err := c.checkRow(ctx, t, i, ch)
		if err != nil {
			return p, err
		}
		p.Problems = append(p.Problems, probs...)
		p.Effects = append(p.Effects, effects...)
	}
	return p, nil
}

// checkRow checks one change against the database: that its values read
// as their columns' types, that the row keeps every check constraint, that
// its foreign keys point at rows that exist and, for a delete, what other
// rows it takes with it or is held back by.
func (c *pgConn) checkRow(ctx context.Context, t *rowTable, i int, ch driver.RowChange) ([]driver.RowProblem, []string, error) {
	var probs []driver.RowProblem
	var effects []string
	add := func(col, msg string) { probs = append(probs, driver.RowProblem{Change: i, Column: col, Message: msg}) }

	if ch.Kind == driver.RowDelete {
		for _, ref := range t.refs {
			n, err := c.countReferencing(ctx, t, ref, ch.Key, ch.Original)
			if err != nil {
				return nil, nil, err
			}
			if n == 0 {
				continue
			}
			rows := plural(n, "row")
			switch ref.onDelete {
			case 'c':
				effects = append(effects, fmt.Sprintf("Also deletes %s in %s (ON DELETE CASCADE).", rows, ref.table))
			case 'n':
				effects = append(effects, fmt.Sprintf("Sets %s to NULL in %s.", strings.Join(ref.childCols, ", "), rows+" of "+ref.table))
			case 'd':
				effects = append(effects, fmt.Sprintf("Sets %s to its default in %s.", strings.Join(ref.childCols, ", "), rows+" of "+ref.table))
			default:
				verb, they := "point", "they do"
				if n == 1 {
					verb, they = "points", "it does"
				}
				add("", fmt.Sprintf("%s in %s %s at this row (%s), so it cannot be deleted while %s.", rows, ref.table, verb, ref.name, they))
			}
		}
		return probs, effects, nil
	}

	// Types, all at once. pg_input_error_info is PostgreSQL 16 and later;
	// before that, the commit reports a bad value instead.
	cols := t.columnsOf(ch.Values)
	var vals, types, names []string
	for _, col := range cols {
		if v := ch.Values[col.name]; v != nil {
			vals, types, names = append(vals, *v), append(types, col.typ), append(names, col.name)
		}
	}
	typesOK := true
	if len(vals) > 0 && c.serverMajor() >= 16 {
		rows, err := c.conn.Query(ctx, `SELECT x.n, (pg_catalog.pg_input_error_info(x.v, x.t)).message
			FROM unnest($1::text[], $2::text[]) WITH ORDINALITY AS x(v, t, n)`, vals, types)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var n int
			var msg *string
			if err := rows.Scan(&n, &msg); err != nil {
				rows.Close()
				return nil, nil, err
			}
			if msg != nil {
				typesOK = false
				add(names[n-1], fmt.Sprintf("%s is not a valid %s: %s.", strconv.Quote(vals[n-1]), types[n-1], strings.TrimSuffix(*msg, ".")))
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
	}
	if !typesOK {
		return probs, nil, nil
	}

	row := after(ch)
	changed := func(cols []string) bool {
		return slices.ContainsFunc(cols, func(col string) bool { _, ok := ch.Values[col]; return ok })
	}

	// Check constraints, on the row as the change leaves it.
	var checks []rowCheck
	for _, k := range t.checks {
		if ch.Kind == driver.RowInsert || changed(k.cols) {
			checks = append(checks, k)
		}
	}
	if len(checks) > 0 {
		var sel []string
		var args []any
		for _, col := range t.cols {
			v, ok := row[col.name]
			if !ok {
				v = nil
			}
			args = append(args, v)
			sel = append(sel, fmt.Sprintf("CAST($%d::text AS %s) AS %s", len(args), col.typ, sqlName(col.name)))
		}
		var exprs []string
		for _, k := range checks {
			exprs = append(exprs, "coalesce("+k.expr+", true)")
		}
		sql := "SELECT " + strings.Join(exprs, ", ") + " FROM (SELECT " + strings.Join(sel, ", ") + ") AS r"
		ok := make([]bool, len(checks))
		ptrs := make([]any, len(checks))
		for j := range ok {
			ptrs[j] = &ok[j]
		}
		if err := c.conn.QueryRow(ctx, sql, args...).Scan(ptrs...); err != nil {
			return nil, nil, err
		}
		for j, k := range checks {
			if !ok[j] {
				col := ""
				for _, kc := range k.cols {
					if _, ok := ch.Values[kc]; ok {
						col = kc
						break
					}
				}
				add(col, fmt.Sprintf("Breaks the check constraint %s: %s.", k.name, tidyExpr(k.expr)))
			}
		}
	}

	// Foreign keys whose columns the change sets must point at a row.
	for _, fk := range t.fks {
		if ch.Kind == driver.RowUpdate && !changed(fk.cols) {
			continue
		}
		var conds []string
		var args []any
		skip := false
		for j, col := range fk.cols {
			v := row[col]
			if v == nil {
				skip = true // a NULL in a foreign key points nowhere, and that is allowed
				break
			}
			args = append(args, *v)
			conds = append(conds, fmt.Sprintf("%s = CAST($%d::text AS %s)", sqlName(fk.refCols[j]), len(args), fk.refTypes[j]))
		}
		if skip {
			continue
		}
		var exists bool
		sql := "SELECT EXISTS (SELECT 1 FROM " + fk.table + " WHERE " + strings.Join(conds, " AND ") + ")"
		if err := c.conn.QueryRow(ctx, sql, args...).Scan(&exists); err != nil {
			return nil, nil, err
		}
		if !exists {
			var vals []string
			for j, col := range fk.cols {
				vals = append(vals, fk.refCols[j]+" = "+*row[col])
			}
			add(fk.cols[0], fmt.Sprintf("No row in %s has %s.", fk.table, strings.Join(vals, ", ")))
		}
	}
	return probs, nil, nil
}

// countReferencing counts, up to 1,000, the rows of ref.table pointing at
// the row with this key.
func (c *pgConn) countReferencing(ctx context.Context, t *rowTable, ref rowFK, key map[string]string, original map[string]*string) (int64, error) {
	var conds []string
	var args []any
	for j, child := range ref.childCols {
		parent := ref.keyCols[j]
		var v *string
		if k, ok := key[parent]; ok {
			v = &k
		} else {
			v = original[parent]
		}
		if v == nil {
			return 0, nil
		}
		args = append(args, *v)
		conds = append(conds, fmt.Sprintf("%s = CAST($%d::text AS %s)", sqlName(child), len(args), t.cols[t.byName[parent]].typ))
	}
	var n int64
	sql := "SELECT count(*) FROM (SELECT 1 FROM " + ref.table + " WHERE " + strings.Join(conds, " AND ") + " LIMIT 1000) AS r"
	err := c.conn.QueryRow(ctx, sql, args...).Scan(&n)
	return n, err
}

var (
	literalCast = regexp.MustCompile(`('(?:[^']|'')*')::[a-z ]+(\[\])?`)
	numberCast  = regexp.MustCompile(`\((-?[\d.]+)\)::[a-z ]+`)
)

// tidyExpr writes a check expression as a person would: without the casts
// PostgreSQL adds to literals, and without its outer parentheses.
// "((total >= (0)::numeric))" is "total >= 0".
func tidyExpr(expr string) string {
	expr = numberCast.ReplaceAllString(literalCast.ReplaceAllString(expr, "$1"), "$1")
	for strings.HasPrefix(expr, "(") && strings.HasSuffix(expr, ")") && balanced(expr[1:len(expr)-1]) {
		expr = expr[1 : len(expr)-1]
	}
	return expr
}

// balanced is whether every parenthesis in s closes, outside quotes.
func balanced(s string) bool {
	depth, quoted := 0, false
	for _, r := range s {
		switch {
		case r == '\'':
			quoted = !quoted
		case quoted:
		case r == '(':
			depth++
		case r == ')':
			depth--
			if depth < 0 {
				return false
			}
		}
	}
	return depth == 0
}

// Trigger type bits, from PostgreSQL's pg_trigger.h.
const (
	tgRow     = 1 << 0
	tgBefore  = 1 << 1
	tgInsert  = 1 << 2
	tgDelete  = 1 << 3
	tgUpdate  = 1 << 4
	tgInstead = 1 << 6
)

// firing names the triggers the changes set off.
func (t *rowTable) firing(changes []driver.RowChange) []string {
	out := []string{}
	for _, tr := range t.trigs {
		var events []string
		for _, ev := range []struct {
			kind driver.RowChangeKind
			bit  int16
			word string
		}{{driver.RowInsert, tgInsert, "insert"}, {driver.RowUpdate, tgUpdate, "update"}, {driver.RowDelete, tgDelete, "delete"}} {
			if tr.tgtype&ev.bit == 0 {
				continue
			}
			hit := slices.ContainsFunc(changes, func(ch driver.RowChange) bool {
				if ch.Kind != ev.kind {
					return false
				}
				if ch.Kind == driver.RowUpdate && len(tr.cols) > 0 {
					return slices.ContainsFunc(tr.cols, func(col string) bool { _, ok := ch.Values[col]; return ok })
				}
				return true
			})
			if hit {
				events = append(events, ev.word)
			}
		}
		if len(events) == 0 {
			continue
		}
		when := "after"
		if tr.tgtype&tgBefore != 0 {
			when = "before"
		} else if tr.tgtype&tgInstead != 0 {
			when = "instead of"
		}
		note := fmt.Sprintf("%s (%s %s", tr.name, when, strings.Join(events, ", "))
		if tr.tgtype&tgRow == 0 {
			note += ", once per statement"
		}
		if tr.when {
			note += ", when its condition holds"
		}
		out = append(out, note+")")
	}
	return out
}

func plural(n int64, word string) string {
	if n == 1 {
		return "1 " + word
	}
	if n >= 1000 {
		return "1,000 or more " + word + "s"
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// statement writes a change with its values bound, and the arguments.
// An update or delete matches the row only while it still holds the values
// read; comparing as text keeps that exact for every type.
func (t *rowTable) statement(ch driver.RowChange) (string, []any) {
	var args []any
	bind := func(v *string, typ string) string {
		args = append(args, v)
		return fmt.Sprintf("CAST($%d::text AS %s)", len(args), typ)
	}
	where := func(compare []string) string {
		var parts []string
		for _, k := range t.key {
			v := ch.Key[k]
			parts = append(parts, sqlName(k)+" = "+bind(&v, t.cols[t.byName[k]].typ))
		}
		for _, name := range compare {
			if slices.Contains(t.key, name) {
				continue
			}
			if _, ok := t.byName[name]; !ok {
				continue
			}
			args = append(args, ch.Original[name])
			parts = append(parts, fmt.Sprintf("%s::text IS NOT DISTINCT FROM $%d::text", sqlName(name), len(args)))
		}
		return strings.Join(parts, " AND ")
	}
	var returning []string
	for _, k := range t.key {
		returning = append(returning, sqlName(k)+"::text")
	}
	switch ch.Kind {
	case driver.RowInsert:
		cols := t.columnsOf(ch.Values)
		if len(cols) == 0 {
			return "INSERT INTO " + t.name + " DEFAULT VALUES RETURNING " + strings.Join(returning, ", "), nil
		}
		names, vals := make([]string, len(cols)), make([]string, len(cols))
		for i, col := range cols {
			names[i], vals[i] = sqlName(col.name), bind(ch.Values[col.name], col.typ)
		}
		return "INSERT INTO " + t.name + " (" + strings.Join(names, ", ") + ") VALUES (" + strings.Join(vals, ", ") +
			") RETURNING " + strings.Join(returning, ", "), args
	case driver.RowUpdate:
		var sets, compare []string
		for _, col := range t.columnsOf(ch.Values) {
			sets = append(sets, sqlName(col.name)+" = "+bind(ch.Values[col.name], col.typ))
			if _, ok := ch.Original[col.name]; ok {
				compare = append(compare, col.name)
			}
		}
		return "UPDATE " + t.name + " SET " + strings.Join(sets, ", ") + " WHERE " + where(compare), args
	default:
		var compare []string
		for _, col := range t.cols {
			if _, ok := ch.Original[col.name]; ok {
				compare = append(compare, col.name)
			}
		}
		return "DELETE FROM " + t.name + " WHERE " + where(compare), args
	}
}

// undo writes what puts a committed change back, given the key an insert
// was given.
func (t *rowTable) undo(ch driver.RowChange, insertedKey map[string]string) string {
	switch ch.Kind {
	case driver.RowInsert:
		return t.preview(driver.RowChange{Kind: driver.RowDelete, Key: insertedKey})
	case driver.RowUpdate:
		back := map[string]*string{}
		for name := range ch.Values {
			back[name] = ch.Original[name]
		}
		return t.preview(driver.RowChange{Kind: driver.RowUpdate, Key: ch.Key, Values: back})
	default:
		row := map[string]*string{}
		for name, v := range ch.Original {
			if at, ok := t.byName[name]; ok && !t.cols[at].readOnly {
				row[name] = v
			}
		}
		return t.preview(driver.RowChange{Kind: driver.RowInsert, Values: row})
	}
}

func (c *pgConn) ApplyRows(ctx context.Context, o driver.Object, changes []driver.RowChange, lockWait time.Duration) (driver.RowsResult, error) {
	res := driver.RowsResult{Undo: []string{}}
	if c.conn.PgConn().TxStatus() != 'I' {
		return res, driver.ErrInTransaction
	}
	t, err := c.rowTable(ctx, o)
	if err != nil {
		return res, err
	}
	if len(t.key) == 0 {
		return res, driver.ErrNoPrimaryKey
	}
	res.Plan, err = c.checkRows(ctx, t, changes)
	if err != nil {
		return res, err
	}
	if len(res.Plan.Problems) > 0 {
		return res, driver.ErrRowProblems
	}

	tx, err := c.conn.Begin(ctx)
	if err != nil {
		return res, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL lock_timeout = '%dms'", max(lockWait.Milliseconds(), 1))); err != nil {
		return res, err
	}
	var undo []string
	for i, ch := range changes {
		sql, args := t.statement(ch)
		var affected int64
		inserted := map[string]string{}
		if ch.Kind == driver.RowInsert {
			keys := make([]string, len(t.key))
			ptrs := make([]any, len(t.key))
			for j := range keys {
				ptrs[j] = &keys[j]
			}
			err = tx.QueryRow(ctx, sql, args...).Scan(ptrs...)
			for j, k := range t.key {
				inserted[k] = keys[j]
			}
			affected = 1
		} else {
			var tag pgconn.CommandTag
			tag, err = tx.Exec(ctx, sql, args...)
			affected = tag.RowsAffected()
		}
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
				err = driver.ErrTableBusy
			}
			return res, &driver.RowError{Change: i, Err: err}
		}
		if affected != 1 {
			return res, &driver.RowError{Change: i, Err: driver.ErrRowChanged}
		}
		undo = append(undo, t.undo(ch, inserted))
	}
	if err := tx.Commit(ctx); err != nil {
		return res, err
	}
	slices.Reverse(undo)
	res.Undo = undo
	return res, nil
}
