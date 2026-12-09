package mysql

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/suberahq/rida/internal/driver"
)

// checkLockWait is how long trying changes waits for a row another
// session holds.
const checkLockWait = 2 * time.Second

// rowTable is what writing rows of a table needs to know about it.
type rowTable struct {
	schema, table string // unquoted
	name          string // schema.table, quoted
	cols          []column
	byName        map[string]int
	key           []string // primary key columns, in key order
	fks           []driver.ForeignKey
	refs          []rowRef
	trigs         []rowTrigger
	// uniques are the columns of each unique index, by its name.
	uniques map[string][]string
}

// rowRef is a foreign key, in any database, pointing at the table.
type rowRef struct {
	schema, table      string
	childCols, keyCols []string
	onDelete           string // CASCADE, SET NULL, SET DEFAULT, RESTRICT or NO ACTION
}

type rowTrigger struct{ name, timing, event string }

// transactional are the storage engines that roll back.
var transactional = map[string]bool{"innodb": true, "ndbcluster": true, "ndb": true}

func (c *mysqlConn) rowTable(ctx context.Context, o driver.Object) (*rowTable, error) {
	if o.Kind != driver.KindTable {
		return nil, fmt.Errorf("%s is not a table", o.Name)
	}
	var engine sql.NullString
	err := c.queryRow(ctx, "SELECT ENGINE FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND TABLE_TYPE = 'BASE TABLE'",
		[]any{o.Schema, o.Name}, &engine)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("there is no table %s", o.Name)
	}
	if err != nil {
		return nil, err
	}
	if !transactional[strings.ToLower(engine.String)] {
		return nil, fmt.Errorf("%s keeps its rows with the %s engine, which cannot roll back, so Rida cannot try an edit first or commit several at once", o.Name, engine.String)
	}
	cols, err := c.columns(ctx, o.Schema, o.Name)
	if err != nil {
		return nil, err
	}
	d := dialect{}
	t := &rowTable{schema: o.Schema, table: o.Name, name: d.QuoteIdent(o.Schema) + "." + d.QuoteIdent(o.Name),
		cols: cols, byName: map[string]int{}, uniques: map[string][]string{}}
	for i, col := range cols {
		t.byName[col.name] = i
	}
	idx, err := c.indexes(ctx, o.Schema, o.Name)
	if err != nil {
		return nil, err
	}
	for _, i := range idx[o.Name] {
		if i.name == "PRIMARY" {
			t.key = i.columns
		}
		if i.unique {
			t.uniques[i.name] = i.columns
		}
	}
	if t.fks, err = c.foreignKeys(ctx, o.Schema, o.Name); err != nil {
		return nil, err
	}
	if t.refs, err = c.rowRefs(ctx, o.Schema, o.Name); err != nil {
		return nil, err
	}
	rows, err := c.queryRows(ctx, `SELECT TRIGGER_NAME, ACTION_TIMING, EVENT_MANIPULATION
		FROM information_schema.TRIGGERS WHERE EVENT_OBJECT_SCHEMA = ? AND EVENT_OBJECT_TABLE = ? ORDER BY ACTION_ORDER`, o.Schema, o.Name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var tr rowTrigger
		if err := rows.Scan(&tr.name, &tr.timing, &tr.event); err != nil {
			return nil, err
		}
		tr.timing, tr.event = strings.ToLower(tr.timing), strings.ToLower(tr.event)
		t.trigs = append(t.trigs, tr)
	}
	return t, rows.Err()
}

// rowRefs are the foreign keys pointing at schema.table, with what
// deleting a row does to theirs.
func (c *mysqlConn) rowRefs(ctx context.Context, schema, table string) ([]rowRef, error) {
	rows, err := c.queryRows(ctx, `SELECT k.TABLE_SCHEMA, k.TABLE_NAME, k.CONSTRAINT_NAME, k.COLUMN_NAME, k.REFERENCED_COLUMN_NAME, r.DELETE_RULE
		FROM information_schema.KEY_COLUMN_USAGE k
		JOIN information_schema.REFERENTIAL_CONSTRAINTS r
			ON r.CONSTRAINT_SCHEMA = k.CONSTRAINT_SCHEMA AND r.CONSTRAINT_NAME = k.CONSTRAINT_NAME AND r.TABLE_NAME = k.TABLE_NAME
		WHERE k.REFERENCED_TABLE_SCHEMA = ? AND k.REFERENCED_TABLE_NAME = ?
		ORDER BY k.TABLE_SCHEMA, k.TABLE_NAME, k.CONSTRAINT_NAME, k.ORDINAL_POSITION`, schema, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []rowRef
	var last string
	for rows.Next() {
		var s, t, name, col, keyCol, rule string
		if err := rows.Scan(&s, &t, &name, &col, &keyCol, &rule); err != nil {
			return nil, err
		}
		if id := s + "." + t + "." + name; id != last {
			last = id
			out = append(out, rowRef{schema: s, table: t, onDelete: rule})
		}
		r := &out[len(out)-1]
		r.childCols = append(r.childCols, col)
		r.keyCols = append(r.keyCols, keyCol)
	}
	return out, rows.Err()
}

func (t *rowTable) col(name string) column { return t.cols[t.byName[name]] }

// readOnly reports whether the database computes a column's value.
func (col column) readOnly() bool {
	return strings.Contains(col.extra, "VIRTUAL GENERATED") || strings.Contains(col.extra, "STORED GENERATED")
}

func (col column) autoIncrement() bool { return strings.Contains(col.extra, "auto_increment") }

var (
	numberLiteral = regexp.MustCompile(`^-?(\d+\.?\d*|\.\d+)([eE][-+]?\d+)?$`)
	wholeNumber   = regexp.MustCompile(`^-?\d+$`)
	numericTypes  = map[string]bool{"tinyint": true, "smallint": true, "mediumint": true, "int": true, "integer": true,
		"bigint": true, "decimal": true, "numeric": true, "float": true, "double": true, "real": true, "year": true, "bit": true}
)

// blobValue reads binary data as the grid shows it: \x and hex digits.
func blobValue(v string) ([]byte, bool) {
	if !strings.HasPrefix(v, `\x`) {
		return nil, false
	}
	b, err := hex.DecodeString(v[2:])
	return b, err == nil
}

// literal writes a value as SQL, for reading: numbers bare in a numeric
// column, binary data shown as \x… as a hex literal, the rest quoted.
func literal(v *string, col column) string {
	if v == nil {
		return "NULL"
	}
	if numericTypes[col.dataType] && numberLiteral.MatchString(*v) {
		return *v
	}
	if b, ok := blobValue(*v); ok && binaryTypes[col.dataType] {
		return "X'" + strings.ToUpper(hex.EncodeToString(b)) + "'"
	}
	return "'" + strings.NewReplacer(`\`, `\\`, "'", "''").Replace(*v) + "'"
}

// arg is a value to bind: text, which MySQL converts to the column's type;
// bytes for binary data shown as \x…; a number for a BIT column, which
// would otherwise take the text's bytes.
func arg(v *string, col column) any {
	if v == nil {
		return nil
	}
	if binaryTypes[col.dataType] {
		if b, ok := blobValue(*v); ok {
			return b
		}
	}
	if col.dataType == "bit" {
		if n, err := strconv.ParseUint(*v, 10, 64); err == nil {
			return n
		}
	}
	return *v
}

// columnsOf lists the columns a change gives values for, in table order.
func (t *rowTable) columnsOf(values map[string]*string) []column {
	var out []column
	for _, col := range t.cols {
		if _, ok := values[col.name]; ok {
			out = append(out, col)
		}
	}
	return out
}

// where matches a row by its key, writing literals or binding args.
func (t *rowTable) where(key map[string]string, args *[]any) string {
	q := dialect{}.QuoteIdent
	var parts []string
	for _, k := range t.key {
		v := key[k]
		if args == nil {
			parts = append(parts, q(k)+" = "+literal(&v, t.col(k)))
			continue
		}
		*args = append(*args, arg(&v, t.col(k)))
		parts = append(parts, q(k)+" = ?")
	}
	return strings.Join(parts, " AND ")
}

// preview writes a change as SQL with its values in it, for reading.
func (t *rowTable) preview(ch driver.RowChange) string {
	q := dialect{}.QuoteIdent
	switch ch.Kind {
	case driver.RowInsert:
		cols := t.columnsOf(ch.Values)
		if len(cols) == 0 {
			return "INSERT INTO " + t.name + " () VALUES ();"
		}
		names, vals := make([]string, len(cols)), make([]string, len(cols))
		for i, col := range cols {
			names[i], vals[i] = q(col.name), literal(ch.Values[col.name], col)
		}
		return "INSERT INTO " + t.name + " (" + strings.Join(names, ", ") + ")\nVALUES (" + strings.Join(vals, ", ") + ");"
	case driver.RowUpdate:
		var sets []string
		for _, col := range t.columnsOf(ch.Values) {
			sets = append(sets, q(col.name)+" = "+literal(ch.Values[col.name], col))
		}
		return "UPDATE " + t.name + "\nSET " + strings.Join(sets, ",\n    ") + "\nWHERE " + t.where(ch.Key, nil) + ";"
	default:
		return "DELETE FROM " + t.name + "\nWHERE " + t.where(ch.Key, nil) + ";"
	}
}

// statement is a change as SQL to run, with its values bound.
func (t *rowTable) statement(ch driver.RowChange) (string, []any) {
	q := dialect{}.QuoteIdent
	var args []any
	switch ch.Kind {
	case driver.RowInsert:
		cols := t.columnsOf(ch.Values)
		names, marks := make([]string, len(cols)), make([]string, len(cols))
		for i, col := range cols {
			args = append(args, arg(ch.Values[col.name], col))
			names[i], marks[i] = q(col.name), "?"
		}
		return "INSERT INTO " + t.name + " (" + strings.Join(names, ", ") + ") VALUES (" + strings.Join(marks, ", ") + ")", args
	case driver.RowUpdate:
		var sets []string
		for _, col := range t.columnsOf(ch.Values) {
			args = append(args, arg(ch.Values[col.name], col))
			sets = append(sets, q(col.name)+" = ?")
		}
		return "UPDATE " + t.name + " SET " + strings.Join(sets, ", ") + " WHERE " + t.where(ch.Key, &args), args
	default:
		return "DELETE FROM " + t.name + " WHERE " + t.where(ch.Key, &args), args
	}
}

// shape finds what a change asks for that cannot be done at all: a missing
// key, an unknown or generated column, a NULL where none is allowed.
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
	names := make([]string, 0, len(ch.Values))
	for name := range ch.Values {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		v := ch.Values[name]
		at, ok := t.byName[name]
		if !ok {
			add(name, "The table has no column "+name+".")
			continue
		}
		col := t.cols[at]
		switch {
		case col.readOnly():
			add(name, name+" is generated by the database and cannot be set.")
		case v == nil && !col.nullable && !(col.autoIncrement() && ch.Kind == driver.RowInsert):
			add(name, name+" cannot be NULL.")
		case v != nil && col.autoIncrement() && !wholeNumber.MatchString(*v):
			add(name, name+" must be a whole number.")
		}
	}
	if ch.Kind == driver.RowInsert {
		for _, col := range t.cols {
			if _, ok := ch.Values[col.name]; !ok && !col.nullable && !col.dflt.Valid && !col.readOnly() && !col.autoIncrement() &&
				!strings.Contains(col.extra, "DEFAULT_GENERATED") {
				add(col.name, col.name+" needs a value: it cannot be NULL and has no default.")
			}
		}
	}
	return out
}

// firing lists the triggers the changes set off, in words.
func (t *rowTable) firing(changes []driver.RowChange) []string {
	out := []string{}
	for _, tr := range t.trigs {
		if slices.ContainsFunc(changes, func(ch driver.RowChange) bool { return string(ch.Kind) == tr.event }) {
			out = append(out, fmt.Sprintf("%s (%s %s)", tr.name, tr.timing, tr.event))
		}
	}
	return out
}

// editSession makes the session strict, so a value that does not fit its
// column is an error rather than a warning and a changed value, and makes
// it wait at most wait for a row another session holds. restore puts both
// back.
func (c *mysqlConn) editSession(ctx context.Context, wait time.Duration) (restore func(), err error) {
	var mode string
	var lockWait int64
	if err := c.queryRow(ctx, "SELECT @@SESSION.sql_mode, @@SESSION.innodb_lock_wait_timeout", nil, &mode, &lockWait); err != nil {
		return nil, err
	}
	strict := mode
	if !strings.Contains(mode, "STRICT_ALL_TABLES") {
		strict = strings.TrimPrefix(mode+",STRICT_ALL_TABLES", ",")
	}
	secs := max(int64((wait+time.Second-1)/time.Second), 1)
	if err := c.exec(ctx, "SET SESSION sql_mode = ?, SESSION innodb_lock_wait_timeout = ?", strict, secs); err != nil {
		return nil, err
	}
	return func() {
		_ = c.exec(context.WithoutCancel(ctx), "SET SESSION sql_mode = ?, SESSION innodb_lock_wait_timeout = ?", mode, lockWait)
	}, nil
}

// run runs a statement of Rida's own on the session and says what it did.
func (c *mysqlConn) run(ctx context.Context, query string, args ...any) (sql.Result, error) {
	stop := c.watch(ctx)
	defer stop()
	r, err := c.conn.ExecContext(context.WithoutCancel(ctx), query, args...)
	return r, c.fail(ctx, err)
}

func errNumber(err error) uint16 {
	var me *gomysql.MySQLError
	if errors.As(err, &me) {
		return me.Number
	}
	return 0
}

func (c *mysqlConn) CheckRows(ctx context.Context, o driver.Object, changes []driver.RowChange) (driver.RowsPlan, error) {
	if c.InTransaction() {
		return driver.RowsPlan{}, driver.ErrInTransaction
	}
	t, err := c.rowTable(ctx, o)
	if err != nil {
		return driver.RowsPlan{}, err
	}
	if len(t.key) == 0 {
		return driver.RowsPlan{}, driver.ErrNoPrimaryKey
	}
	restore, err := c.editSession(ctx, checkLockWait)
	if err != nil {
		return driver.RowsPlan{}, err
	}
	defer restore()
	return c.checkRows(ctx, t, changes, false)
}

// checkRows finds what the changes would break. A row another session
// holds is a problem to report, or with busyFails, a *RowError wrapping
// ErrTableBusy.
func (c *mysqlConn) checkRows(ctx context.Context, t *rowTable, changes []driver.RowChange, busyFails bool) (driver.RowsPlan, error) {
	p := driver.RowsPlan{Statements: []string{}, Problems: []driver.RowProblem{}, Triggers: t.firing(changes), Effects: []string{}}
	bad := map[int]bool{}
	for i, ch := range changes {
		p.Statements = append(p.Statements, t.preview(ch))
		for _, pr := range t.shape(i, ch) {
			p.Problems = append(p.Problems, pr)
			bad[i] = true
		}
	}
	// What deleting a row does to the rows that point at it.
	for i, ch := range changes {
		if ch.Kind != driver.RowDelete || bad[i] {
			continue
		}
		for _, r := range t.refs {
			n, err := c.countRefs(ctx, t, r, ch)
			if err != nil {
				return p, err
			}
			if n == 0 {
				continue
			}
			rows, table := plural(n, "row"), r.table
			if r.schema != t.schema {
				table = r.schema + "." + r.table
			}
			switch r.onDelete {
			case "CASCADE":
				p.Effects = append(p.Effects, fmt.Sprintf("Also deletes %s in %s (ON DELETE CASCADE)", rows, table))
			case "SET NULL":
				p.Effects = append(p.Effects, fmt.Sprintf("Sets %s to NULL in %s of %s (ON DELETE SET NULL)", strings.Join(r.childCols, ", "), rows, table))
			default:
				bad[i] = true
				p.Problems = append(p.Problems, driver.RowProblem{Change: i, Message: fmt.Sprintf(
					"%s in %s still point at this row through %s. Delete or change them first.", rows, table, strings.Join(r.childCols, ", "))})
			}
		}
	}
	// The rest the server finds itself: try each change in a transaction
	// that is rolled back.
	if err := c.exec(ctx, "BEGIN"); err != nil {
		return p, err
	}
	defer c.exec(context.WithoutCancel(ctx), "ROLLBACK")
	for i, ch := range changes {
		if bad[i] {
			continue
		}
		if err := c.exec(ctx, "SAVEPOINT rida_check"); err != nil {
			return p, err
		}
		query, args := t.statement(ch)
		if _, err := c.run(ctx, query, args...); err != nil {
			if ctx.Err() != nil {
				return p, ctx.Err()
			}
			if busyFails && errNumber(err) == 1205 {
				return p, &driver.RowError{Change: i, Err: driver.ErrTableBusy}
			}
			col, msg := c.explainRowError(ctx, t, ch, err)
			p.Problems = append(p.Problems, driver.RowProblem{Change: i, Column: col, Message: msg})
			if n := errNumber(err); n == 1213 || n == 0 {
				// A deadlock ends the transaction, and an error from
				// the client may have ended the session: try no more.
				break
			}
			if err := c.exec(ctx, "ROLLBACK TO SAVEPOINT rida_check"); err != nil {
				return p, err
			}
		}
		if err := c.exec(ctx, "RELEASE SAVEPOINT rida_check"); err != nil {
			return p, err
		}
	}
	sort.SliceStable(p.Problems, func(i, j int) bool { return p.Problems[i].Change < p.Problems[j].Change })
	return p, nil
}

// countRefs counts the rows of r's table that point at the row a delete
// removes.
func (c *mysqlConn) countRefs(ctx context.Context, t *rowTable, r rowRef, ch driver.RowChange) (int64, error) {
	q := dialect{}.QuoteIdent
	var args []any
	var parts []string
	for j, child := range r.childCols {
		v, ok := ch.Key[r.keyCols[j]]
		if !ok {
			if o := ch.Original[r.keyCols[j]]; o != nil {
				v = *o
			} else {
				return 0, nil
			}
		}
		args = append(args, arg(&v, t.col(r.keyCols[j])))
		parts = append(parts, q(child)+" = ?")
	}
	var n int64
	err := c.queryRow(ctx, "SELECT count(*) FROM "+q(r.schema)+"."+q(r.table)+" WHERE "+strings.Join(parts, " AND "), args, &n)
	return n, err
}

var (
	quotedRe = regexp.MustCompile(`'([^']*)'`)
	forColRe = regexp.MustCompile(`column '(?:[^'.]+\.)?([^']+)'`)
	dupKeyRe = regexp.MustCompile(`for key '(?:[^'.]+\.)?([^']+)'`)
)

// explainRowError turns MySQL's error for a failed change into a problem
// in words, with the column at fault when there is one.
func (c *mysqlConn) explainRowError(ctx context.Context, t *rowTable, ch driver.RowChange, err error) (col, msg string) {
	var me *gomysql.MySQLError
	if !errors.As(err, &me) {
		return "", err.Error()
	}
	s := me.Message
	if m := forColRe.FindStringSubmatch(s); m != nil {
		col = m[1]
	}
	typ := ""
	if at, ok := t.byName[col]; ok {
		typ = " (" + t.cols[at].typ + ")"
		if choices := enumValues(t.cols[at].typ); len(choices) > 0 && (me.Number == 1265 || me.Number == 1366) {
			return col, col + " must be one of " + strings.Join(choices, ", ") + "."
		}
	}
	switch me.Number {
	case 1048: // Column 'x' cannot be null
		if m := quotedRe.FindStringSubmatch(s); m != nil {
			return m[1], m[1] + " cannot be NULL."
		}
	case 1364: // Field 'x' doesn't have a default value
		if m := quotedRe.FindStringSubmatch(s); m != nil {
			return m[1], m[1] + " needs a value: it cannot be NULL and has no default."
		}
	case 1062: // Duplicate entry 'v' for key 't.k'
		if m := dupKeyRe.FindStringSubmatch(s); m != nil {
			cols := t.uniques[m[1]]
			switch {
			case len(cols) == 1:
				return cols[0], "Another row already has this " + cols[0] + "."
			case len(cols) > 1:
				return cols[0], "Another row already has these values in " + strings.Join(cols, ", ") + "."
			}
		}
		return "", "Another row already has these values."
	case 3819: // Check constraint 'c' is violated.
		if m := quotedRe.FindStringSubmatch(s); m != nil {
			return "", "Breaks the check " + m[1] + "."
		}
	case 1452: // Cannot add or update a child row
		if col, msg, ok := c.missingParent(ctx, t, ch); ok {
			return col, msg
		}
		return "", "Breaks a foreign key: a value points at a row that does not exist."
	case 1451: // Cannot delete or update a parent row
		return "", "Rows in other tables still point at this row. Delete or change them first."
	case 1366, 1292, 1411:
		if col != "" {
			return col, "Not a valid value for " + col + typ + "."
		}
	case 1264:
		return col, "Out of range for " + col + typ + "."
	case 1406:
		return col, "Too long for " + col + typ + "."
	case 1265:
		return col, "Does not fit " + col + typ + "."
	case 3140:
		return col, "Not valid JSON."
	case 1205:
		return "", "Another session is changing this row, so it could not be tried. Try again when it is done."
	case 1213:
		return "", "It deadlocked with another session. Try again."
	}
	return col, "MySQL refuses it: " + s
}

// missingParent finds the foreign key whose new values point at no row.
func (c *mysqlConn) missingParent(ctx context.Context, t *rowTable, ch driver.RowChange) (col, msg string, ok bool) {
	if ch.Kind == driver.RowDelete {
		return "", "", false
	}
	q := dialect{}.QuoteIdent
	row := map[string]*string{}
	if ch.Kind == driver.RowUpdate {
		for k, v := range ch.Original {
			row[k] = v
		}
	}
	for k, v := range ch.Values {
		row[k] = v
	}
	for _, fk := range t.fks {
		var args []any
		var parts, shown []string
		skip := false
		for j, child := range fk.Columns {
			v, given := row[child]
			if !given || v == nil {
				skip = true
				break
			}
			args = append(args, *v)
			parts = append(parts, q(fk.RefColumns[j])+" = ?")
			shown = append(shown, fmt.Sprintf("%s %s", fk.RefColumns[j], *v))
		}
		if skip {
			continue
		}
		var one int
		err := c.queryRow(ctx, "SELECT 1 FROM "+q(fk.RefSchema)+"."+q(fk.RefTable)+" WHERE "+strings.Join(parts, " AND ")+" LIMIT 1", args, &one)
		if errors.Is(err, sql.ErrNoRows) {
			return fk.Columns[0], fmt.Sprintf("No row in %s has %s.", fk.RefTable, strings.Join(shown, " and ")), true
		}
	}
	return "", "", false
}

func plural(n int64, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.FormatInt(n, 10) + " " + word + "s"
}

// readRow reads a row as the grid shows it, by a WHERE clause, locking it
// when lock is true; nil when there is none.
func (c *mysqlConn) readRow(ctx context.Context, t *rowTable, where string, args []any, lock bool) (map[string]*string, error) {
	q := "SELECT * FROM " + t.name + " WHERE " + where + " LIMIT 1"
	if lock {
		q += " FOR UPDATE"
	}
	st, err := c.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer st.Close()
	if !st.Next() {
		return nil, st.Err()
	}
	row := map[string]*string{}
	for i, col := range st.Columns() {
		if v := st.Row()[i]; v != nil {
			s := string(v)
			row[col.Name] = &s
		} else {
			row[col.Name] = nil
		}
	}
	return row, nil
}

func sameValue(a, b *string) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

func (c *mysqlConn) ApplyRows(ctx context.Context, o driver.Object, changes []driver.RowChange, lockWait time.Duration) (driver.RowsResult, error) {
	res := driver.RowsResult{Undo: []string{}}
	if c.InTransaction() {
		return res, driver.ErrInTransaction
	}
	t, err := c.rowTable(ctx, o)
	if err != nil {
		return res, err
	}
	if len(t.key) == 0 {
		return res, driver.ErrNoPrimaryKey
	}
	// MySQL waits for a row in whole seconds, at least one.
	restore, err := c.editSession(ctx, lockWait)
	if err != nil {
		return res, err
	}
	defer restore()
	res.Plan, err = c.checkRows(ctx, t, changes, true)
	if err != nil {
		return res, err
	}
	if len(res.Plan.Problems) > 0 {
		return res, driver.ErrRowProblems
	}
	if err := c.exec(ctx, "BEGIN"); err != nil {
		return res, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = c.exec(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	busy := func(i int, err error) error {
		if errNumber(err) == 1205 {
			err = driver.ErrTableBusy
		}
		return &driver.RowError{Change: i, Err: err}
	}

	var undo []string
	applied := make([]driver.RowChange, len(changes))
	for i, ch := range changes {
		// The row must still be as it was read: in the columns an update
		// changes, or in every column for a delete. Reading it locks it
		// until the commit.
		if ch.Kind != driver.RowInsert {
			var args []any
			now, err := c.readRow(ctx, t, t.where(ch.Key, &args), args, true)
			if err != nil {
				return res, busy(i, err)
			}
			if now == nil {
				return res, &driver.RowError{Change: i, Err: driver.ErrRowChanged}
			}
			for name, was := range ch.Original {
				if _, ok := t.byName[name]; !ok {
					continue
				}
				if _, changing := ch.Values[name]; ch.Kind == driver.RowUpdate && !changing {
					continue
				}
				if !sameValue(now[name], was) {
					return res, &driver.RowError{Change: i, Err: driver.ErrRowChanged}
				}
			}
		}
		query, args := t.statement(ch)
		r, err := c.run(ctx, query, args...)
		if err != nil {
			return res, busy(i, err)
		}
		// An update that sets what is already there changes no row; the
		// row was read and locked above, so that is not a lost row.
		if n, err := r.RowsAffected(); err == nil && (n > 1 || n == 0 && ch.Kind != driver.RowUpdate) {
			return res, &driver.RowError{Change: i, Err: driver.ErrRowChanged}
		}

		// The row as stored, and its key after the change.
		key := map[string]string{}
		var stored map[string]*string
		if ch.Kind != driver.RowDelete {
			at := map[string]string{}
			for k, v := range ch.Key {
				at[k] = v
			}
			for _, k := range t.key {
				if v, ok := ch.Values[k]; ok && v != nil {
					at[k] = *v
				} else if ch.Kind == driver.RowInsert && t.col(k).autoIncrement() {
					id, err := r.LastInsertId()
					if err != nil {
						return res, &driver.RowError{Change: i, Err: err}
					}
					at[k] = strconv.FormatInt(id, 10)
				}
			}
			var args []any
			if stored, err = c.readRow(ctx, t, t.where(at, &args), args, false); err != nil {
				return res, &driver.RowError{Change: i, Err: err}
			}
		}
		for _, k := range t.key {
			if v := stored[k]; v != nil {
				key[k] = *v
			}
		}
		undo = append(undo, t.undo(ch, key))
		applied[i] = t.applied(ch, key, stored)
	}
	if err := c.exec(ctx, "COMMIT"); err != nil {
		return res, err
	}
	committed = true
	slices.Reverse(undo)
	res.Undo = undo
	res.Applied = applied
	return res, nil
}

// undo writes what puts a committed change back, given the key the row
// has after it.
func (t *rowTable) undo(ch driver.RowChange, key map[string]string) string {
	switch ch.Kind {
	case driver.RowInsert:
		return t.preview(driver.RowChange{Kind: driver.RowDelete, Key: key})
	case driver.RowUpdate:
		back := map[string]*string{}
		for name := range ch.Values {
			back[name] = ch.Original[name]
		}
		return t.preview(driver.RowChange{Kind: driver.RowUpdate, Key: key, Values: back})
	default:
		return t.preview(driver.RowChange{Kind: driver.RowInsert, Values: t.insertable(ch.Original)})
	}
}

// insertable is a row's values an insert can put back: those the database
// does not compute.
func (t *rowTable) insertable(row map[string]*string) map[string]*string {
	out := map[string]*string{}
	for name, v := range row {
		if at, ok := t.byName[name]; ok && !t.cols[at].readOnly() {
			out[name] = v
		}
	}
	return out
}

// applied is a committed change as the database keeps it: the row's key
// after the change, and the values it set as stored. For a delete, Values
// are what an insert can put back.
func (t *rowTable) applied(ch driver.RowChange, key map[string]string, stored map[string]*string) driver.RowChange {
	out := driver.RowChange{Kind: ch.Kind, Key: key, Original: ch.Original}
	if ch.Kind == driver.RowDelete {
		out.Key = ch.Key
		out.Values = t.insertable(ch.Original)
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
