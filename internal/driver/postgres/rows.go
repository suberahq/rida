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
	bad := map[int]bool{}
	for i, ch := range changes {
		switch ch.Kind {
		case driver.RowInsert, driver.RowUpdate, driver.RowDelete:
		default:
			return p, fmt.Errorf("change %d: unknown kind %q", i+1, ch.Kind)
		}
		p.Statements = append(p.Statements, t.preview(ch))
		if probs := t.shape(i, ch); len(probs) > 0 {
			p.Problems = append(p.Problems, probs...)
			bad[i] = true
		}
	}
	p.Triggers = t.firing(changes)

	// The rest reads the database, inside a read-only transaction with a
	// short time limit so a slow check never holds anything up. Each kind of
	// check is one query for all the changes, so checking 500 rows costs
	// about what checking one does.
	if _, err := c.conn.Exec(ctx, "BEGIN READ ONLY", pgx.QueryExecModeSimpleProtocol); err != nil {
		return p, err
	}
	defer c.conn.Exec(context.WithoutCancel(ctx), "ROLLBACK", pgx.QueryExecModeSimpleProtocol)
	if _, err := c.conn.Exec(ctx, "SET LOCAL statement_timeout = '3s'", pgx.QueryExecModeSimpleProtocol); err != nil {
		return p, err
	}
	add := func(i int, col, msg string) {
		p.Problems = append(p.Problems, driver.RowProblem{Change: i, Column: col, Message: msg})
		bad[i] = true
	}
	if err := c.checkTypes(ctx, t, changes, bad, add); err != nil {
		return p, err
	}
	// Values of the wrong type would fail the casts below.
	good := map[int]bool{}
	for i, ch := range changes {
		if !bad[i] && ch.Kind != driver.RowDelete {
			good[i] = true
		}
	}
	if err := c.checkConstraints(ctx, t, changes, good, add); err != nil {
		return p, err
	}
	if err := c.checkForeignKeys(ctx, t, changes, good, add); err != nil {
		return p, err
	}
	effects, err := c.checkDeletes(ctx, t, changes, bad, add)
	if err != nil {
		return p, err
	}
	p.Effects = append(p.Effects, effects...)
	slices.SortStableFunc(p.Problems, func(a, b driver.RowProblem) int { return a.Change - b.Change })
	return p, nil
}

// changedAny is whether an update sets any of cols; an insert sets them all.
func changedAny(ch driver.RowChange, cols []string) bool {
	if ch.Kind == driver.RowInsert {
		return true
	}
	return slices.ContainsFunc(cols, func(col string) bool { _, ok := ch.Values[col]; return ok })
}

// valuesFrom is ROWS FROM over one text array per column, numbered: the
// way to send many rows of values in one query. The columns are named c1,
// c2… and the row number n.
func valuesFrom(width int) string {
	var fns, names []string
	for j := 1; j <= width; j++ {
		fns = append(fns, fmt.Sprintf("unnest($%d::text[])", j))
		names = append(names, fmt.Sprintf("c%d", j))
	}
	return "ROWS FROM (" + strings.Join(fns, ", ") + ") WITH ORDINALITY AS x(" + strings.Join(names, ", ") + ", n)"
}

// columnArgs turns rows of values into one array per column, for valuesFrom.
func columnArgs(rows [][]*string, width int) []any {
	args := make([]any, width)
	for j := range width {
		col := make([]*string, len(rows))
		for r, row := range rows {
			col[r] = row[j]
		}
		args[j] = col
	}
	return args
}

// checkTypes finds values that do not read as their column's type, each
// distinct value once. pg_input_error_info is PostgreSQL 16 and later;
// before that, the commit reports a bad value instead.
func (c *pgConn) checkTypes(ctx context.Context, t *rowTable, changes []driver.RowChange, bad map[int]bool, add func(int, string, string)) error {
	if c.serverMajor() < 16 {
		return nil
	}
	type value struct{ v, typ string }
	type use struct {
		change int
		col    string
		at     int
	}
	at := map[value]int{}
	var vals, types []string
	var uses []use
	for i, ch := range changes {
		if bad[i] || ch.Kind == driver.RowDelete {
			continue
		}
		for _, col := range t.columnsOf(ch.Values) {
			v := ch.Values[col.name]
			if v == nil {
				continue
			}
			k := value{*v, col.typ}
			j, ok := at[k]
			if !ok {
				j = len(vals)
				at[k] = j
				vals, types = append(vals, *v), append(types, col.typ)
			}
			uses = append(uses, use{i, col.name, j})
		}
	}
	if len(vals) == 0 {
		return nil
	}
	msgs := make([]*string, len(vals))
	rows, err := c.conn.Query(ctx, `SELECT x.n, (pg_catalog.pg_input_error_info(x.v, x.t)).message
		FROM unnest($1::text[], $2::text[]) WITH ORDINALITY AS x(v, t, n)`, vals, types)
	if err != nil {
		return err
	}
	for rows.Next() {
		var n int
		var msg *string
		if err := rows.Scan(&n, &msg); err != nil {
			rows.Close()
			return err
		}
		msgs[n-1] = msg
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, u := range uses {
		if m := msgs[u.at]; m != nil {
			add(u.change, u.col, fmt.Sprintf("%s is not a valid %s: %s.", strconv.Quote(vals[u.at]), types[u.at], strings.TrimSuffix(*m, ".")))
		}
	}
	return nil
}

// checkConstraints evaluates the check constraints each change could
// break, on the rows as the changes leave them, in one query.
func (c *pgConn) checkConstraints(ctx context.Context, t *rowTable, changes []driver.RowChange, good map[int]bool, add func(int, string, string)) error {
	var checks []rowCheck
	for _, k := range t.checks {
		for i := range good {
			if changedAny(changes[i], k.cols) {
				checks = append(checks, k)
				break
			}
		}
	}
	if len(checks) == 0 {
		return nil
	}
	// Only the columns the checks read are sent.
	var cols []rowCol
	for _, col := range t.cols {
		if slices.ContainsFunc(checks, func(k rowCheck) bool { return slices.Contains(k.cols, col.name) }) {
			cols = append(cols, col)
		}
	}
	var order []int
	var rows [][]*string
	for i := range changes {
		if !good[i] {
			continue
		}
		row := after(changes[i])
		vals := make([]*string, len(cols))
		for j, col := range cols {
			vals[j] = row[col.name]
		}
		order, rows = append(order, i), append(rows, vals)
	}
	var sel, exprs []string
	for j, col := range cols {
		sel = append(sel, fmt.Sprintf("CAST(x.c%d AS %s) AS %s", j+1, col.typ, sqlName(col.name)))
	}
	for _, k := range checks {
		exprs = append(exprs, "coalesce("+k.expr+", true)")
	}
	sql := "SELECT r.n, " + strings.Join(exprs, ", ") + " FROM (SELECT x.n, " + strings.Join(sel, ", ") +
		" FROM " + valuesFrom(len(cols)) + ") AS r"
	res, err := c.conn.Query(ctx, sql, columnArgs(rows, len(cols))...)
	if err != nil {
		return err
	}
	defer res.Close()
	ok := make([]bool, len(checks))
	dst := make([]any, len(checks)+1)
	var n int
	dst[0] = &n
	for j := range ok {
		dst[j+1] = &ok[j]
	}
	for res.Next() {
		if err := res.Scan(dst...); err != nil {
			return err
		}
		i := order[n-1]
		ch := changes[i]
		for j, k := range checks {
			if ok[j] || !changedAny(ch, k.cols) {
				continue
			}
			col := ""
			for _, kc := range k.cols {
				if _, set := ch.Values[kc]; set {
					col = kc
					break
				}
			}
			add(i, col, fmt.Sprintf("Breaks the check constraint %s: %s.", k.name, tidyExpr(k.expr)))
		}
	}
	return res.Err()
}

// checkForeignKeys finds foreign key values that point at no row, each
// distinct value once per key. A NULL in a foreign key points nowhere, and
// that is allowed.
func (c *pgConn) checkForeignKeys(ctx context.Context, t *rowTable, changes []driver.RowChange, good map[int]bool, add func(int, string, string)) error {
	for _, fk := range t.fks {
		at := map[string]int{}
		var tuples [][]*string
		uses := map[int][]int{} // tuple → changes
		for i := range changes {
			if !good[i] || !changedAny(changes[i], fk.cols) {
				continue
			}
			row := after(changes[i])
			tuple := make([]*string, len(fk.cols))
			null := false
			for j, col := range fk.cols {
				tuple[j] = row[col]
				null = null || tuple[j] == nil
			}
			if null {
				continue
			}
			var parts []string
			for _, v := range tuple {
				parts = append(parts, *v)
			}
			k := strings.Join(parts, "\x00")
			j, ok := at[k]
			if !ok {
				j = len(tuples)
				at[k] = j
				tuples = append(tuples, tuple)
			}
			uses[j] = append(uses[j], i)
		}
		if len(tuples) == 0 {
			continue
		}
		var conds []string
		for j, rc := range fk.refCols {
			conds = append(conds, fmt.Sprintf("p.%s = CAST(x.c%d AS %s)", sqlName(rc), j+1, fk.refTypes[j]))
		}
		sql := "SELECT x.n, EXISTS (SELECT 1 FROM " + fk.table + " AS p WHERE " + strings.Join(conds, " AND ") +
			") FROM " + valuesFrom(len(fk.cols))
		res, err := c.conn.Query(ctx, sql, columnArgs(tuples, len(fk.cols))...)
		if err != nil {
			return err
		}
		for res.Next() {
			var n int
			var exists bool
			if err := res.Scan(&n, &exists); err != nil {
				res.Close()
				return err
			}
			if exists {
				continue
			}
			var vals []string
			for j := range fk.cols {
				vals = append(vals, fk.refCols[j]+" = "+*tuples[n-1][j])
			}
			for _, i := range uses[n-1] {
				add(i, fk.cols[0], fmt.Sprintf("No row in %s has %s.", fk.table, strings.Join(vals, ", ")))
			}
		}
		res.Close()
		if err := res.Err(); err != nil {
			return err
		}
	}
	return nil
}

// checkDeletes counts, for each delete, the rows elsewhere pointing at the
// row: a problem when their key holds the row back, an effect when it
// cascades or clears them. Each table pointing here is one query; the
// effects are summed over the deletes.
func (c *pgConn) checkDeletes(ctx context.Context, t *rowTable, changes []driver.RowChange, bad map[int]bool, add func(int, string, string)) ([]string, error) {
	var deletes []int
	for i, ch := range changes {
		if ch.Kind == driver.RowDelete && !bad[i] {
			deletes = append(deletes, i)
		}
	}
	if len(deletes) == 0 {
		return nil, nil
	}
	var effects []string
	for _, ref := range t.refs {
		var order []int
		var rows [][]*string
		for _, i := range deletes {
			ch := changes[i]
			vals := make([]*string, len(ref.keyCols))
			null := false
			for j, parent := range ref.keyCols {
				if k, ok := ch.Key[parent]; ok {
					vals[j] = &k
				} else {
					vals[j] = ch.Original[parent]
				}
				null = null || vals[j] == nil
			}
			if !null {
				order, rows = append(order, i), append(rows, vals)
			}
		}
		if len(rows) == 0 {
			continue
		}
		var conds []string
		for j, child := range ref.childCols {
			conds = append(conds, fmt.Sprintf("r.%s = CAST(x.c%d AS %s)", sqlName(child), j+1, t.cols[t.byName[ref.keyCols[j]]].typ))
		}
		sql := "SELECT x.n, (SELECT count(*) FROM (SELECT 1 FROM " + ref.table + " AS r WHERE " + strings.Join(conds, " AND ") +
			" LIMIT 1000) AS s) FROM " + valuesFrom(len(ref.keyCols))
		res, err := c.conn.Query(ctx, sql, columnArgs(rows, len(ref.keyCols))...)
		if err != nil {
			return nil, err
		}
		var total int64
		capped := false
		for res.Next() {
			var n int
			var count int64
			if err := res.Scan(&n, &count); err != nil {
				res.Close()
				return nil, err
			}
			if count == 0 {
				continue
			}
			total += count
			capped = capped || count >= 1000
			if ref.onDelete == 'c' || ref.onDelete == 'n' || ref.onDelete == 'd' {
				continue
			}
			verb, they := "point", "they do"
			if count == 1 {
				verb, they = "points", "it does"
			}
			add(order[n-1], "", fmt.Sprintf("%s in %s %s at this row (%s), so it cannot be deleted while %s.",
				plural(count, "row"), ref.table, verb, ref.name, they))
		}
		res.Close()
		if err := res.Err(); err != nil {
			return nil, err
		}
		if total == 0 {
			continue
		}
		amount := countRows(total, capped)
		switch ref.onDelete {
		case 'c':
			effects = append(effects, fmt.Sprintf("Also deletes %s in %s (ON DELETE CASCADE).", amount, ref.table))
		case 'n':
			effects = append(effects, fmt.Sprintf("Sets %s to NULL in %s of %s.", strings.Join(ref.childCols, ", "), amount, ref.table))
		case 'd':
			effects = append(effects, fmt.Sprintf("Sets %s to its default in %s of %s.", strings.Join(ref.childCols, ", "), amount, ref.table))
		}
	}
	return effects, nil
}

// countRows is "2 rows", "12,400 rows", or "1,000 or more rows" when a
// count stopped at its limit.
func countRows(n int64, capped bool) string {
	s := thousands(n)
	if capped {
		s += " or more"
	}
	if n == 1 && !capped {
		return s + " row"
	}
	return s + " rows"
}

func thousands(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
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

// statement writes a change with its values bound, and the arguments. It
// returns the row's key and the columns it sets, as text, in the order of
// returned: what the database stored, which can differ from what was typed
// ("12.5" kept as "12.50").
// An update or delete matches the row only while it still holds the values
// read; comparing as text keeps that exact for every type.
func (t *rowTable) statement(ch driver.RowChange) (sql string, args []any, returned []string) {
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
	ret := func(name string) {
		if !slices.Contains(returned, name) {
			returned = append(returned, name)
			returning = append(returning, sqlName(name)+"::text")
		}
	}
	for _, k := range t.key {
		ret(k)
	}
	if ch.Kind != driver.RowDelete {
		for _, col := range t.columnsOf(ch.Values) {
			ret(col.name)
		}
	}
	switch ch.Kind {
	case driver.RowInsert:
		cols := t.columnsOf(ch.Values)
		if len(cols) == 0 {
			return "INSERT INTO " + t.name + " DEFAULT VALUES RETURNING " + strings.Join(returning, ", "), nil, returned
		}
		names, vals := make([]string, len(cols)), make([]string, len(cols))
		for i, col := range cols {
			names[i], vals[i] = sqlName(col.name), bind(ch.Values[col.name], col.typ)
		}
		return "INSERT INTO " + t.name + " (" + strings.Join(names, ", ") + ") VALUES (" + strings.Join(vals, ", ") +
			") RETURNING " + strings.Join(returning, ", "), args, returned
	case driver.RowUpdate:
		var sets, compare []string
		for _, col := range t.columnsOf(ch.Values) {
			sets = append(sets, sqlName(col.name)+" = "+bind(ch.Values[col.name], col.typ))
			if _, ok := ch.Original[col.name]; ok {
				compare = append(compare, col.name)
			}
		}
		return "UPDATE " + t.name + " SET " + strings.Join(sets, ", ") + " WHERE " + where(compare) +
			" RETURNING " + strings.Join(returning, ", "), args, returned
	default:
		var compare []string
		for _, col := range t.cols {
			if _, ok := ch.Original[col.name]; ok {
				compare = append(compare, col.name)
			}
		}
		return "DELETE FROM " + t.name + " WHERE " + where(compare) + " RETURNING " + strings.Join(returning, ", "), args, returned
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
	// All the statements go in one round trip; the results are read in order
	// and the first that fails, or matches no row, stops the commit.
	batch := &pgx.Batch{}
	returned := make([][]string, len(changes))
	for i, ch := range changes {
		sql, args, cols := t.statement(ch)
		returned[i] = cols
		batch.Queue(sql, args...)
	}
	results := tx.SendBatch(ctx, batch)
	var undo []string
	applied := make([]driver.RowChange, len(changes))
	for i, ch := range changes {
		// Every statement returns its row, so none returned means the row was
		// changed or deleted since it was read.
		var affected int64 = 1
		vals := make([]*string, len(returned[i]))
		ptrs := make([]any, len(vals))
		for j := range vals {
			ptrs[j] = &vals[j]
		}
		err = results.QueryRow().Scan(ptrs...)
		if errors.Is(err, pgx.ErrNoRows) {
			affected, err = 0, nil
		}
		stored := map[string]*string{}
		for j, name := range returned[i] {
			stored[name] = vals[j]
		}
		inserted := map[string]string{}
		for _, k := range t.key {
			if v := stored[k]; v != nil {
				inserted[k] = *v
			}
		}
		if err != nil {
			results.Close()
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
				err = driver.ErrTableBusy
			}
			return res, &driver.RowError{Change: i, Err: err}
		}
		if affected != 1 {
			results.Close()
			return res, &driver.RowError{Change: i, Err: driver.ErrRowChanged}
		}
		undo = append(undo, t.undo(ch, inserted))
		applied[i] = t.applied(ch, inserted, stored)
	}
	if err := results.Close(); err != nil {
		return res, err
	}
	if err := tx.Commit(ctx); err != nil {
		return res, err
	}
	slices.Reverse(undo)
	res.Undo = undo
	res.Applied = applied
	return res, nil
}

// applied is a committed change as the database keeps it: the row's key
// after the change, and the values it set as stored. For a delete, Values
// are the row's values that an insert can put back: the columns not
// generated by the database, as the undo script writes them.
func (t *rowTable) applied(ch driver.RowChange, key map[string]string, stored map[string]*string) driver.RowChange {
	out := driver.RowChange{Kind: ch.Kind, Key: key, Original: ch.Original}
	if ch.Kind == driver.RowDelete {
		out.Key = ch.Key
		out.Values = map[string]*string{}
		for name, v := range ch.Original {
			if at, ok := t.byName[name]; ok && !t.cols[at].readOnly {
				out.Values[name] = v
			}
		}
		return out
	}
	out.Values = map[string]*string{}
	for name := range ch.Values {
		if v, ok := stored[name]; ok {
			out.Values[name] = v
		}
	}
	return out
}
