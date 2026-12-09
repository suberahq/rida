package sqlite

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

	"github.com/suberahq/rida/internal/driver"
)

// rowTable is what writing rows of a table needs to know about it.
type rowTable struct {
	table  string // the name, unquoted
	name   string // the name, quoted
	cols   []columnInfo
	byName map[string]int
	key    []string // primary key columns, in key order
	fks    []driver.ForeignKey
	refs   []rowRef
	trigs  []rowTrigger
	// rowid is true when the table has a rowid, so an inserted row can be
	// read back by it.
	rowid bool
}

// rowRef is another table's foreign key pointing at this one.
type rowRef struct {
	table              string
	childCols, keyCols []string
	onDelete           string // CASCADE, SET NULL, SET DEFAULT, RESTRICT or NO ACTION
}

type rowTrigger struct {
	name, timing, event string   // timing: before, after, instead of; event: insert, update, delete
	cols                []string // UPDATE OF these columns; empty for any
}

var triggerRe = regexp.MustCompile(`(?is)^\s*CREATE\s+(?:TEMP\s+|TEMPORARY\s+)?TRIGGER\s+(?:IF\s+NOT\s+EXISTS\s+)?(?:"(?:[^"]|"")*"|\S+)\s+(BEFORE\s+|AFTER\s+|INSTEAD\s+OF\s+)?(DELETE|INSERT|UPDATE)(?:\s+OF\s+(.+?))?\s+ON\s`)

func (c *sqliteConn) rowTable(ctx context.Context, o driver.Object) (*rowTable, error) {
	if o.Kind != driver.KindTable {
		return nil, fmt.Errorf("%s is not a table", o.Name)
	}
	cols, err := c.columnInfo(ctx, o.Name)
	if err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("there is no table %s", o.Name)
	}
	t := &rowTable{table: o.Name, name: dialect{}.QuoteIdent(o.Name), cols: cols, byName: map[string]int{}}
	var pk []columnInfo
	for i, col := range cols {
		t.byName[col.name] = i
		if col.pk > 0 {
			pk = append(pk, col)
		}
	}
	sort.Slice(pk, func(i, j int) bool { return pk[i].pk < pk[j].pk })
	for _, col := range pk {
		t.key = append(t.key, col.name)
	}

	var ddl string
	if err := c.conn.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE type = 'table' AND name = ?1", o.Name).Scan(&ddl); err != nil {
		return nil, err
	}
	t.rowid = !withoutRowidRe.MatchString(ddl)

	if t.fks, err = c.foreignKeys(ctx, o.Name); err != nil {
		return nil, err
	}
	tables, err := c.tables(ctx)
	if err != nil {
		return nil, err
	}
	for _, other := range tables {
		fks, err := c.refsFrom(ctx, other, o.Name)
		if err != nil {
			return nil, err
		}
		for _, r := range fks {
			if len(r.keyCols) == 0 || r.keyCols[0] == "" {
				r.keyCols = t.key
			}
			t.refs = append(t.refs, r)
		}
	}

	rows, err := c.conn.QueryContext(ctx, "SELECT name, sql FROM sqlite_schema WHERE type = 'trigger' AND tbl_name = ?1 ORDER BY name", o.Name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var def sql.NullString
		if err := rows.Scan(&name, &def); err != nil {
			return nil, err
		}
		m := triggerRe.FindStringSubmatch(def.String)
		if m == nil {
			continue
		}
		tr := rowTrigger{name: name, timing: "before", event: strings.ToLower(m[2])}
		if s := strings.ToLower(strings.Join(strings.Fields(m[1]), " ")); s != "" {
			tr.timing = s
		}
		for _, col := range strings.Split(m[3], ",") {
			if col = strings.Trim(strings.TrimSpace(col), "\"`[]"); col != "" {
				tr.cols = append(tr.cols, col)
			}
		}
		t.trigs = append(t.trigs, tr)
	}
	return t, rows.Err()
}

var withoutRowidRe = regexp.MustCompile(`(?i)\)\s*(?:STRICT\s*,\s*)?WITHOUT\s+ROWID`)

// refsFrom lists table's foreign keys that point at target.
func (c *sqliteConn) refsFrom(ctx context.Context, table, target string) ([]rowRef, error) {
	rows, err := c.conn.QueryContext(ctx,
		`SELECT id, "table", "from", "to", on_delete FROM pragma_foreign_key_list(?1) ORDER BY id, seq`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []rowRef
	last := -1
	for rows.Next() {
		var id int
		var ref, from, onDelete string
		var to sql.NullString
		if err := rows.Scan(&id, &ref, &from, &to, &onDelete); err != nil {
			return nil, err
		}
		if !strings.EqualFold(ref, target) {
			continue
		}
		if id != last {
			out = append(out, rowRef{table: table, onDelete: strings.ToUpper(onDelete)})
			last = id
		}
		r := &out[len(out)-1]
		r.childCols = append(r.childCols, from)
		r.keyCols = append(r.keyCols, to.String)
	}
	return out, rows.Err()
}

// affinity is a declared type's affinity, by SQLite's rules.
func affinity(typ string) string {
	t := strings.ToLower(typ)
	switch {
	case strings.Contains(t, "int"):
		return "integer"
	case strings.Contains(t, "char"), strings.Contains(t, "clob"), strings.Contains(t, "text"):
		return "text"
	case t == "" || strings.Contains(t, "blob"):
		return "blob"
	case strings.Contains(t, "real"), strings.Contains(t, "floa"), strings.Contains(t, "doub"):
		return "real"
	}
	return "numeric"
}

var wholeNumber = regexp.MustCompile(`^-?\d+$`)

var numberLiteral = regexp.MustCompile(`^-?(\d+\.?\d*|\.\d+)([eE][-+]?\d+)?$`)

// literal writes a value as SQL, for reading: numbers bare in a numeric
// column, blobs shown as \x… as blob literals, the rest quoted.
func literal(v *string, typ string) string {
	if v == nil {
		return "NULL"
	}
	aff := affinity(typ)
	if aff != "text" && aff != "blob" && numberLiteral.MatchString(*v) {
		return *v
	}
	if b, ok := blobValue(*v); ok && aff == "blob" {
		return "X'" + strings.ToUpper(hex.EncodeToString(b)) + "'"
	}
	return "'" + strings.ReplaceAll(*v, "'", "''") + "'"
}

// blobValue reads a blob as the grid shows it: \x and hex digits.
func blobValue(v string) ([]byte, bool) {
	if !strings.HasPrefix(v, `\x`) {
		return nil, false
	}
	b, err := hex.DecodeString(v[2:])
	return b, err == nil
}

// arg is a value to bind: text, which SQLite converts by the column's
// affinity, or bytes for a blob shown as \x….
func arg(v *string, typ string) any {
	if v == nil {
		return nil
	}
	if affinity(typ) == "blob" {
		if b, ok := blobValue(*v); ok {
			return b
		}
	}
	return *v
}

func (t *rowTable) col(name string) columnInfo { return t.cols[t.byName[name]] }

// readOnly reports whether a column is generated.
func (c columnInfo) readOnly() bool { return c.hidden == 2 || c.hidden == 3 }

// autoKey reports whether col is an INTEGER PRIMARY KEY, which SQLite
// fills in on insert.
func (t *rowTable) autoKey(col columnInfo) bool {
	return t.rowid && len(t.key) == 1 && t.key[0] == col.name && strings.EqualFold(col.typ, "integer")
}

// columnsOf lists the columns a change gives values for, in table order.
func (t *rowTable) columnsOf(values map[string]*string) []columnInfo {
	var out []columnInfo
	for _, col := range t.cols {
		if _, ok := values[col.name]; ok {
			out = append(out, col)
		}
	}
	return out
}

// where matches a row by its key, writing literals or binding args.
func (t *rowTable) where(key map[string]string, args *[]any) string {
	var parts []string
	for _, k := range t.key {
		v := key[k]
		if args == nil {
			parts = append(parts, dialect{}.QuoteIdent(k)+" = "+literal(&v, t.col(k).typ))
			continue
		}
		*args = append(*args, arg(&v, t.col(k).typ))
		parts = append(parts, fmt.Sprintf("%s = ?%d", dialect{}.QuoteIdent(k), len(*args)))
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
			return "INSERT INTO " + t.name + " DEFAULT VALUES;"
		}
		names, vals := make([]string, len(cols)), make([]string, len(cols))
		for i, col := range cols {
			names[i], vals[i] = q(col.name), literal(ch.Values[col.name], col.typ)
		}
		return "INSERT INTO " + t.name + " (" + strings.Join(names, ", ") + ")\nVALUES (" + strings.Join(vals, ", ") + ");"
	case driver.RowUpdate:
		var sets []string
		for _, col := range t.columnsOf(ch.Values) {
			sets = append(sets, q(col.name)+" = "+literal(ch.Values[col.name], col.typ))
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
		if len(cols) == 0 {
			return "INSERT INTO " + t.name + " DEFAULT VALUES", nil
		}
		names, marks := make([]string, len(cols)), make([]string, len(cols))
		for i, col := range cols {
			args = append(args, arg(ch.Values[col.name], col.typ))
			names[i], marks[i] = q(col.name), fmt.Sprintf("?%d", len(args))
		}
		return "INSERT INTO " + t.name + " (" + strings.Join(names, ", ") + ") VALUES (" + strings.Join(marks, ", ") + ")", args
	case driver.RowUpdate:
		var sets []string
		for _, col := range t.columnsOf(ch.Values) {
			args = append(args, arg(ch.Values[col.name], col.typ))
			sets = append(sets, fmt.Sprintf("%s = ?%d", q(col.name), len(args)))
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
	for name, v := range ch.Values {
		at, ok := t.byName[name]
		if !ok {
			add(name, "The table has no column "+name+".")
			continue
		}
		col := t.cols[at]
		switch {
		case col.readOnly():
			add(name, name+" is generated by the database and cannot be set.")
		case v == nil && col.notNull:
			add(name, name+" cannot be NULL.")
		case v == nil && t.autoKey(col) && ch.Kind == driver.RowUpdate:
			add(name, name+" is the row's key and cannot be NULL.")
		case v != nil && t.autoKey(col) && !wholeNumber.MatchString(*v):
			add(name, name+" must be a whole number.")
		}
	}
	if ch.Kind == driver.RowInsert {
		for _, col := range t.cols {
			if _, ok := ch.Values[col.name]; !ok && col.notNull && !col.dflt.Valid && !col.readOnly() && !t.autoKey(col) {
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
		fires := false
		for _, ch := range changes {
			if string(ch.Kind) != tr.event {
				continue
			}
			if tr.event == "update" && len(tr.cols) > 0 && !slices.ContainsFunc(tr.cols, func(c string) bool {
				_, ok := ch.Values[c]
				return ok
			}) {
				continue
			}
			fires = true
			break
		}
		if fires {
			out = append(out, fmt.Sprintf("%s (%s %s)", tr.name, tr.timing, tr.event))
		}
	}
	return out
}

func (c *sqliteConn) CheckRows(ctx context.Context, o driver.Object, changes []driver.RowChange) (driver.RowsPlan, error) {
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
	return c.checkRows(ctx, t, changes)
}

func (c *sqliteConn) checkRows(ctx context.Context, t *rowTable, changes []driver.RowChange) (driver.RowsPlan, error) {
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
			n, err := c.countRefs(ctx, t, r, ch.Key)
			if err != nil {
				return p, err
			}
			if n == 0 {
				continue
			}
			rows := plural(n, "row")
			switch r.onDelete {
			case "CASCADE":
				p.Effects = append(p.Effects, fmt.Sprintf("Also deletes %s in %s (ON DELETE CASCADE)", rows, r.table))
			case "SET NULL":
				p.Effects = append(p.Effects, fmt.Sprintf("Sets %s to NULL in %s of %s (ON DELETE SET NULL)", strings.Join(r.childCols, ", "), rows, r.table))
			case "SET DEFAULT":
				p.Effects = append(p.Effects, fmt.Sprintf("Sets %s to its default in %s of %s (ON DELETE SET DEFAULT)", strings.Join(r.childCols, ", "), rows, r.table))
			default:
				bad[i] = true
				p.Problems = append(p.Problems, driver.RowProblem{Change: i, Message: fmt.Sprintf(
					"%s in %s still point at this row through %s. Delete or change them first.", rows, r.table, strings.Join(r.childCols, ", "))})
			}
		}
	}
	// The rest the database finds itself: try each change in a transaction
	// that is rolled back.
	if _, err := c.conn.ExecContext(ctx, "BEGIN"); err != nil {
		return p, err
	}
	defer c.conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
	for i, ch := range changes {
		if bad[i] {
			continue
		}
		if _, err := c.conn.ExecContext(ctx, "SAVEPOINT rida_check"); err != nil {
			return p, err
		}
		query, args := t.statement(ch)
		_, err := c.conn.ExecContext(ctx, query, args...)
		if err != nil {
			if ctx.Err() != nil {
				return p, ctx.Err()
			}
			col, msg := c.explainRowError(ctx, t, ch, err)
			p.Problems = append(p.Problems, driver.RowProblem{Change: i, Column: col, Message: msg})
			if _, err := c.conn.ExecContext(ctx, "ROLLBACK TO rida_check"); err != nil {
				return p, err
			}
		}
		if _, err := c.conn.ExecContext(ctx, "RELEASE rida_check"); err != nil {
			return p, err
		}
	}
	sort.SliceStable(p.Problems, func(i, j int) bool { return p.Problems[i].Change < p.Problems[j].Change })
	return p, nil
}

// countRefs counts the rows of r's table that point at the row with key.
func (c *sqliteConn) countRefs(ctx context.Context, t *rowTable, r rowRef, key map[string]string) (int64, error) {
	var args []any
	var parts []string
	for j, child := range r.childCols {
		v := key[r.keyCols[j]]
		args = append(args, arg(&v, t.col(r.keyCols[j]).typ))
		parts = append(parts, fmt.Sprintf("%s = ?%d", dialect{}.QuoteIdent(child), len(args)))
	}
	var n int64
	err := c.conn.QueryRowContext(ctx, "SELECT count(*) FROM "+dialect{}.QuoteIdent(r.table)+" WHERE "+strings.Join(parts, " AND "), args...).Scan(&n)
	return n, err
}

var (
	notNullRe = regexp.MustCompile(`NOT NULL constraint failed: [^.\s]+\.(\S+)`)
	uniqueRe  = regexp.MustCompile(`UNIQUE constraint failed: ([^()]+?)(?: \(\d+\))?$`)
	checkRe   = regexp.MustCompile(`CHECK constraint failed: (.+?)(?: \(\d+\))?$`)
)

// explainRowError turns SQLite's message for a failed change into a
// problem in words, with the column at fault when there is one.
func (c *sqliteConn) explainRowError(ctx context.Context, t *rowTable, ch driver.RowChange, err error) (col, msg string) {
	s := err.Error()
	switch {
	case notNullRe.MatchString(s):
		col = notNullRe.FindStringSubmatch(s)[1]
		return col, col + " cannot be NULL."
	case uniqueRe.MatchString(s):
		var cols []string
		for _, part := range strings.Split(uniqueRe.FindStringSubmatch(s)[1], ",") {
			part = strings.TrimSpace(part)
			if i := strings.LastIndexByte(part, '.'); i >= 0 {
				part = part[i+1:]
			}
			cols = append(cols, part)
		}
		if len(cols) == 1 {
			return cols[0], "Another row already has this " + cols[0] + "."
		}
		return cols[0], "Another row already has these values in " + strings.Join(cols, ", ") + "."
	case checkRe.MatchString(s):
		return "", "Breaks the check " + checkRe.FindStringSubmatch(s)[1] + "."
	case strings.Contains(s, "FOREIGN KEY constraint failed"):
		if col, msg, ok := c.missingParent(ctx, t, ch); ok {
			return col, msg
		}
		return "", "Breaks a foreign key: a value points at a row that does not exist, or rows still point at this one."
	case strings.Contains(s, "datatype mismatch"):
		return "", "A value is not of its column's type."
	}
	return "", "SQLite refuses it: " + strings.TrimSpace(strings.TrimPrefix(s, "constraint failed: "))
}

// missingParent finds the foreign key whose new values point at no row.
func (c *sqliteConn) missingParent(ctx context.Context, t *rowTable, ch driver.RowChange) (col, msg string, ok bool) {
	if ch.Kind == driver.RowDelete {
		return "", "", false
	}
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
			parts = append(parts, fmt.Sprintf("%s = ?%d", dialect{}.QuoteIdent(fk.RefColumns[j]), len(args)))
			shown = append(shown, fmt.Sprintf("%s %s", fk.RefColumns[j], *v))
		}
		if skip {
			continue
		}
		var one int
		err := c.conn.QueryRowContext(ctx, "SELECT 1 FROM "+dialect{}.QuoteIdent(fk.RefTable)+" WHERE "+strings.Join(parts, " AND ")+" LIMIT 1", args...).Scan(&one)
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

// readRow reads a row as the grid shows it, by a WHERE clause; nil when
// there is none.
func (c *sqliteConn) readRow(ctx context.Context, t *rowTable, where string, args []any) (map[string]*string, error) {
	st, err := c.Query(ctx, "SELECT * FROM "+t.name+" WHERE "+where+" LIMIT 1", args...)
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

func (c *sqliteConn) ApplyRows(ctx context.Context, o driver.Object, changes []driver.RowChange, lockWait time.Duration) (driver.RowsResult, error) {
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
	res.Plan, err = c.checkRows(ctx, t, changes)
	if err != nil {
		return res, err
	}
	if len(res.Plan.Problems) > 0 {
		return res, driver.ErrRowProblems
	}

	// Wait at most lockWait for another process's lock on the file.
	wait := max(lockWait.Milliseconds(), 1)
	if _, err := c.conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout = %d", wait)); err != nil {
		return res, err
	}
	defer c.conn.ExecContext(context.WithoutCancel(ctx), fmt.Sprintf("PRAGMA busy_timeout = %d", busyTimeout.Milliseconds()))
	if _, err := c.conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		if strings.Contains(err.Error(), "database is locked") || strings.Contains(err.Error(), "SQLITE_BUSY") {
			return res, driver.ErrTableBusy
		}
		return res, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = c.conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()

	var undo []string
	applied := make([]driver.RowChange, len(changes))
	for i, ch := range changes {
		// The row must still be as it was read: in the columns an update
		// changes, or in every column for a delete.
		if ch.Kind != driver.RowInsert {
			var args []any
			now, err := c.readRow(ctx, t, t.where(ch.Key, &args), args)
			if err != nil {
				return res, &driver.RowError{Change: i, Err: err}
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
		r, err := c.conn.ExecContext(ctx, query, args...)
		if err != nil {
			return res, &driver.RowError{Change: i, Err: err}
		}
		if n, err := r.RowsAffected(); err == nil && n != 1 {
			return res, &driver.RowError{Change: i, Err: driver.ErrRowChanged}
		}

		// The row as stored, and its key after the change.
		key := map[string]string{}
		var stored map[string]*string
		switch ch.Kind {
		case driver.RowInsert:
			if t.rowid {
				id, err := r.LastInsertId()
				if err != nil {
					return res, &driver.RowError{Change: i, Err: err}
				}
				stored, err = c.readRow(ctx, t, "rowid = ?1", []any{id})
				if err != nil {
					return res, &driver.RowError{Change: i, Err: err}
				}
			} else {
				for _, k := range t.key {
					if v := ch.Values[k]; v != nil {
						key[k] = *v
					}
				}
				var args []any
				if stored, err = c.readRow(ctx, t, t.where(key, &args), args); err != nil {
					return res, &driver.RowError{Change: i, Err: err}
				}
			}
		case driver.RowUpdate:
			now := map[string]string{}
			for k, v := range ch.Key {
				now[k] = v
			}
			for _, k := range t.key {
				if v, ok := ch.Values[k]; ok && v != nil {
					now[k] = *v
				}
			}
			var args []any
			if stored, err = c.readRow(ctx, t, t.where(now, &args), args); err != nil {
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
	if _, err := c.conn.ExecContext(ctx, "COMMIT"); err != nil {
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

// insertable is a row's values an insert can put back: those not
// generated by the database.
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
