package mssql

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

	mssql "github.com/microsoft/go-mssqldb"

	"github.com/suberahq/rida/internal/driver"
)

// checkLockWait is how long trying changes waits for a row another
// session holds.
const checkLockWait = 2 * time.Second

// checkSavepoint is the savepoint each change is tried under.
const checkSavepoint = "rida_check"

// rowTable is what writing rows of a table needs to know about it.
type rowTable struct {
	schema, table string // unquoted
	name          string // schema.table, quoted
	cols          []column
	byName        map[string]int
	key           []string // primary key columns, in key order
	fks           []fk
	refs          []rowRef
	trigs         []rowTrigger
	// uniques are the columns of each unique index, by its name, which a
	// key or unique constraint shares.
	uniques map[string][]string
	// checks are the enabled check constraints, by name.
	checks map[string]check
	// insteadOf is true when a trigger runs in place of a change.
	insteadOf bool
}

// rowRef is a foreign key, in any schema, pointing at the table.
type rowRef struct {
	schema, table      string
	childCols, keyCols []string
	onDelete           string // CASCADE, SET NULL, SET DEFAULT or NO ACTION
}

type rowTrigger struct{ name, timing, event string }

func (c *msConn) rowTable(ctx context.Context, o driver.Object) (*rowTable, error) {
	if o.Kind != driver.KindTable {
		return nil, fmt.Errorf("%s is not a table", o.Name)
	}
	d := dialect{}
	var n int
	if err := c.queryRow(ctx, "SELECT count(*) FROM sys.tables WHERE object_id = OBJECT_ID(@p1)", []any{d.table(o.Schema, o.Name)}, &n); err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, fmt.Errorf("there is no table %s", o.Name)
	}
	cols, err := c.columns(ctx, o.Schema, o.Name)
	if err != nil {
		return nil, err
	}
	t := &rowTable{schema: o.Schema, table: o.Name, name: d.table(o.Schema, o.Name), cols: cols,
		byName: map[string]int{}, uniques: map[string][]string{}, checks: map[string]check{}}
	for i, col := range cols {
		t.byName[col.name] = i
	}
	idx, err := c.indexes(ctx, o.Schema, o.Name)
	if err != nil {
		return nil, err
	}
	for _, i := range idx[o.Name] {
		if !i.unique {
			continue
		}
		var keys []string
		for _, k := range i.keys {
			keys = append(keys, strings.TrimSuffix(k, " DESC"))
		}
		if i.primary {
			t.key = keys
		}
		t.uniques[i.name] = keys
	}
	if t.fks, err = c.fks(ctx, o.Schema, o.Name); err != nil {
		return nil, err
	}
	checks, err := c.checks(ctx, o.Schema, o.Name)
	if err != nil {
		return nil, err
	}
	for _, k := range checks {
		if k.enabled {
			t.checks[k.name] = k
		}
	}
	if t.refs, err = c.rowRefs(ctx, t.name); err != nil {
		return nil, err
	}
	rows, err := c.queryRows(ctx, `SELECT r.name, r.is_instead_of_trigger, e.type_desc
		FROM sys.triggers r JOIN sys.trigger_events e ON e.object_id = r.object_id
		WHERE r.parent_id = OBJECT_ID(@p1) AND r.is_disabled = 0
		ORDER BY r.name, e.type`, t.name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var tr rowTrigger
		var instead bool
		if err := rows.Scan(&tr.name, &instead, &tr.event); err != nil {
			return nil, err
		}
		tr.timing, tr.event = "after", strings.ToLower(tr.event)
		if instead {
			tr.timing, t.insteadOf = "instead of", true
		}
		t.trigs = append(t.trigs, tr)
	}
	return t, rows.Err()
}

// rowRefs are the foreign keys pointing at the table, with what deleting
// a row does to theirs.
func (c *msConn) rowRefs(ctx context.Context, table string) ([]rowRef, error) {
	rows, err := c.queryRows(ctx, `SELECT OBJECT_SCHEMA_NAME(f.parent_object_id), OBJECT_NAME(f.parent_object_id), f.name, pc.name, rc.name,
			f.delete_referential_action_desc
		FROM sys.foreign_keys f
		JOIN sys.foreign_key_columns k ON k.constraint_object_id = f.object_id
		JOIN sys.columns pc ON pc.object_id = k.parent_object_id AND pc.column_id = k.parent_column_id
		JOIN sys.columns rc ON rc.object_id = k.referenced_object_id AND rc.column_id = k.referenced_column_id
		WHERE f.referenced_object_id = OBJECT_ID(@p1) AND f.is_disabled = 0
		ORDER BY 1, 2, f.name, k.constraint_column_id`, table)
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
			out = append(out, rowRef{schema: s, table: t, onDelete: strings.ReplaceAll(rule, "_", " ")})
		}
		r := &out[len(out)-1]
		r.childCols = append(r.childCols, col)
		r.keyCols = append(r.keyCols, keyCol)
	}
	return out, rows.Err()
}

func (t *rowTable) col(name string) column { return t.cols[t.byName[name]] }

// readOnly reports whether the database computes a column's value: a
// computed column, or a rowversion.
func (col column) readOnly() bool { return col.computed != "" || col.baseType == "timestamp" }

// sysType is the column's type as the system knows it, for converting
// to: an alias type is its base type.
func (col column) sysType() string { return colType(col.baseType, col.maxLen, col.prec, col.scale) }

var (
	numberLiteral = regexp.MustCompile(`^-?(\d+\.?\d*|\.\d+)([eE][-+]?\d+)?$`)
	wholeNumber   = regexp.MustCompile(`^-?\d+$`)
	numericTypes  = map[string]bool{"tinyint": true, "smallint": true, "int": true, "bigint": true, "decimal": true,
		"numeric": true, "money": true, "smallmoney": true, "float": true, "real": true, "bit": true}
	binaryTypes  = map[string]bool{"binary": true, "varbinary": true, "image": true}
	unicodeTypes = map[string]bool{"nchar": true, "nvarchar": true, "ntext": true, "xml": true}
	// textTypes take any text as it is, so trying a conversion finds
	// nothing wrong with a value.
	textTypes = map[string]bool{"char": true, "varchar": true, "text": true, "nchar": true, "nvarchar": true, "ntext": true}
	// gridTime is a time as the grid shows it.
	gridTime = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})(?: (\d{2}:\d{2})(:\d{2}(?:\.\d+)?)?)?$`)
)

// blobValue reads binary data as the grid shows it: \x and hex digits.
func blobValue(v string) ([]byte, bool) {
	if !strings.HasPrefix(v, `\x`) {
		return nil, false
	}
	b, err := hex.DecodeString(v[2:])
	return b, err == nil
}

// value is a value as SQL Server reads it whatever the session's
// language: datetime and smalldatetime read 2026-12-08 10:00 by the
// session's date format, but never 2026-12-08T10:00:00.
func value(v string, col column) string {
	if col.baseType != "datetime" && col.baseType != "smalldatetime" {
		return v
	}
	m := gridTime.FindStringSubmatch(v)
	if m == nil {
		return v
	}
	clock, secs := m[2], m[3]
	if clock == "" {
		clock = "00:00"
	}
	if secs == "" {
		secs = ":00"
	}
	return m[1] + "T" + clock + secs
}

// literal writes a value as SQL, for reading: numbers bare in a numeric
// column, binary data shown as \x… as 0x…, the rest quoted.
func literal(v *string, col column) string {
	if v == nil {
		return "NULL"
	}
	if numericTypes[col.baseType] && numberLiteral.MatchString(*v) {
		return *v
	}
	if b, ok := blobValue(*v); ok && binaryTypes[col.baseType] {
		return "0x" + strings.ToUpper(hex.EncodeToString(b))
	}
	s := "'" + strings.ReplaceAll(value(*v, col), "'", "''") + "'"
	if unicodeTypes[col.baseType] {
		s = "N" + s
	}
	return s
}

// arg is a value to bind: bytes for binary data shown as \x…; text for
// the rest, which SQL Server converts to the column's type, sent as
// varchar to a varchar column so its index is used.
func arg(v *string, col column) any {
	if v == nil {
		if binaryTypes[col.baseType] {
			// A NULL as text does not convert to binary.
			return []byte(nil)
		}
		return nil
	}
	if binaryTypes[col.baseType] {
		if b, ok := blobValue(*v); ok {
			return b
		}
	}
	s := value(*v, col)
	if col.baseType == "varchar" || col.baseType == "char" {
		if col.maxLen == -1 {
			return mssql.VarCharMax(s)
		}
		return mssql.VarChar(s)
	}
	return s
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

// identityGiven reports whether an insert gives the identity column a
// value, as putting a deleted row back does.
func (t *rowTable) identityGiven(ch driver.RowChange) bool {
	if ch.Kind != driver.RowInsert {
		return false
	}
	for _, col := range t.cols {
		if v, ok := ch.Values[col.name]; ok && v != nil && col.identity {
			return true
		}
	}
	return false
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
		parts = append(parts, q(k)+" = @p"+strconv.Itoa(len(*args)))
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
			names[i], vals[i] = q(col.name), literal(ch.Values[col.name], col)
		}
		s := "INSERT INTO " + t.name + " (" + strings.Join(names, ", ") + ")\nVALUES (" + strings.Join(vals, ", ") + ");"
		if t.identityGiven(ch) {
			s = "SET IDENTITY_INSERT " + t.name + " ON;\n" + s + "\nSET IDENTITY_INSERT " + t.name + " OFF;"
		}
		return s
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

// statement is a change as SQL to run, with its values bound. An insert
// answers with the new row's key, which it reads with OUTPUT into a table
// variable, as OUTPUT alone is refused on a table with triggers.
func (t *rowTable) statement(ch driver.RowChange) (string, []any) {
	q := dialect{}.QuoteIdent
	var args []any
	mark := func(v *string, col column) string {
		args = append(args, arg(v, col))
		return "@p" + strconv.Itoa(len(args))
	}
	switch ch.Kind {
	case driver.RowInsert:
		var decl, out []string
		for _, k := range t.key {
			decl = append(decl, q(k)+" "+t.col(k).sysType())
			out = append(out, "INSERTED."+q(k))
		}
		s := "SET NOCOUNT ON;\nDECLARE @rida_err int;\nDECLARE @rida_key TABLE (" + strings.Join(decl, ", ") + ");\n"
		if t.identityGiven(ch) {
			s += "SET IDENTITY_INSERT " + t.name + " ON;\n"
		}
		s += "INSERT INTO " + t.name
		cols := t.columnsOf(ch.Values)
		names, marks := make([]string, len(cols)), make([]string, len(cols))
		for i, col := range cols {
			names[i], marks[i] = q(col.name), mark(ch.Values[col.name], col)
		}
		if len(cols) > 0 {
			s += " (" + strings.Join(names, ", ") + ")"
		}
		s += " OUTPUT " + strings.Join(out, ", ") + " INTO @rida_key"
		if len(cols) > 0 {
			s += " VALUES (" + strings.Join(marks, ", ") + ")"
		} else {
			s += " DEFAULT VALUES"
		}
		// An error that ends only the INSERT lets the batch go on: then
		// no rows come back, and the error is the batch's.
		s += ";\nSET @rida_err = @@ERROR;\n"
		if t.identityGiven(ch) {
			s += "SET IDENTITY_INSERT " + t.name + " OFF;\n"
		}
		return s + "IF @rida_err = 0 SELECT * FROM @rida_key;", args
	case driver.RowUpdate:
		var sets []string
		for _, col := range t.columnsOf(ch.Values) {
			sets = append(sets, q(col.name)+" = "+mark(ch.Values[col.name], col))
		}
		return "UPDATE " + t.name + " SET " + strings.Join(sets, ", ") + " WHERE " + t.where(ch.Key, &args), args
	default:
		return "DELETE FROM " + t.name + " WHERE " + t.where(ch.Key, &args), args
	}
}

// shape finds what a change asks for that cannot be done at all: a missing
// key, an unknown or computed column, a NULL where none is allowed.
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
		_, isBlob := blobValue(deref(v))
		switch {
		case col.readOnly():
			add(name, name+" is computed by the database and cannot be set.")
		case col.identity && ch.Kind == driver.RowUpdate:
			add(name, name+" is numbered by the database and cannot be changed.")
		case v == nil && !col.nullable && !(col.identity && ch.Kind == driver.RowInsert):
			add(name, name+" cannot be NULL.")
		case v != nil && col.identity && !wholeNumber.MatchString(*v):
			add(name, name+" must be a whole number.")
		case v != nil && binaryTypes[col.baseType] && !isBlob:
			add(name, name+" holds binary data: write it as \\x and hex digits, such as \\x00ff.")
		}
	}
	if ch.Kind == driver.RowInsert {
		for _, col := range t.cols {
			if _, ok := ch.Values[col.name]; !ok && !col.nullable && col.dflt == "" && !col.readOnly() && !col.identity {
				add(col.name, col.name+" needs a value: it cannot be NULL and has no default.")
			}
		}
	}
	return out
}

func deref(v *string) string {
	if v == nil {
		return ""
	}
	return *v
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

// editSession makes an error end only its own statement, not the
// transaction, and makes the session wait at most wait for a row another
// session holds. restore puts both back.
func (c *msConn) editSession(ctx context.Context, wait time.Duration) (restore func(), err error) {
	var lockWait, options int64
	if err := c.queryRow(ctx, "SELECT @@LOCK_TIMEOUT, @@OPTIONS", nil, &lockWait, &options); err != nil {
		return nil, err
	}
	abort := options&16384 != 0
	if err := c.exec(ctx, fmt.Sprintf("SET LOCK_TIMEOUT %d; SET XACT_ABORT OFF", max(wait.Milliseconds(), 1))); err != nil {
		return nil, err
	}
	return func() {
		back := fmt.Sprintf("SET LOCK_TIMEOUT %d", lockWait)
		if abort {
			back += "; SET XACT_ABORT ON"
		}
		_ = c.exec(context.WithoutCancel(ctx), back)
	}, nil
}

// run runs a change on the session, and reads the key an insert gave its
// row.
func (c *msConn) run(ctx context.Context, t *rowTable, ch driver.RowChange) (map[string]string, error) {
	query, args := t.statement(ch)
	if ch.Kind != driver.RowInsert {
		_, err := c.conn.ExecContext(ctx, query, args...)
		return nil, c.fail(ctx, err)
	}
	if t.identityGiven(ch) {
		// An error that ends the batch leaves numbering by hand on, which
		// a session may have on for one table at a time.
		defer func() { _ = c.exec(context.WithoutCancel(ctx), "SET IDENTITY_INSERT "+t.name+" OFF") }()
	}
	rows, err := c.conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, c.fail(ctx, err)
	}
	defer rows.Close()
	key := map[string]string{}
	if rows.Next() {
		vals := make([]any, len(t.key))
		ptrs := make([]any, len(vals))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, c.fail(ctx, err)
		}
		for i, k := range t.key {
			if b := text(vals[i], t.col(k).baseType); b != nil {
				key[k] = string(b)
			}
		}
	}
	for rows.Next() {
	}
	if err := rows.Close(); err != nil {
		return nil, c.fail(ctx, err)
	}
	return key, c.fail(ctx, rows.Err())
}

// state is the transaction's state: 1 when it can go on, -1 when it can
// only be rolled back, 0 when there is none.
func (c *msConn) state(ctx context.Context) int {
	var n int
	if c.queryRow(context.WithoutCancel(ctx), "SELECT XACT_STATE()", nil, &n) != nil {
		return 0
	}
	return n
}

func (c *msConn) CheckRows(ctx context.Context, o driver.Object, changes []driver.RowChange) (driver.RowsPlan, error) {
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
func (c *msConn) checkRows(ctx context.Context, t *rowTable, changes []driver.RowChange, busyFails bool) (driver.RowsPlan, error) {
	p := driver.RowsPlan{Statements: []string{}, Problems: []driver.RowProblem{}, Triggers: t.firing(changes), Effects: []string{}}
	bad := map[int]bool{}
	for i, ch := range changes {
		p.Statements = append(p.Statements, t.preview(ch))
		for _, pr := range t.shape(i, ch) {
			p.Problems = append(p.Problems, pr)
			bad[i] = true
		}
	}
	// Values that do not convert to their column's type: SQL Server ends
	// the whole transaction on one, so they are found before trying.
	for i, ch := range changes {
		if bad[i] {
			continue
		}
		prs, err := c.badValues(ctx, t, i, ch)
		if err != nil {
			return p, err
		}
		for _, pr := range prs {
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
			cols := strings.Join(r.childCols, ", ")
			switch r.onDelete {
			case "CASCADE":
				p.Effects = append(p.Effects, fmt.Sprintf("Also deletes %s in %s (ON DELETE CASCADE)", rows, table))
			case "SET NULL":
				p.Effects = append(p.Effects, fmt.Sprintf("Sets %s to NULL in %s of %s (ON DELETE SET NULL)", cols, rows, table))
			case "SET DEFAULT":
				p.Effects = append(p.Effects, fmt.Sprintf("Sets %s to their default in %s of %s (ON DELETE SET DEFAULT)", cols, rows, table))
			default:
				bad[i] = true
				p.Problems = append(p.Problems, driver.RowProblem{Change: i, Message: fmt.Sprintf(
					"%s in %s still point at this row through %s. Delete or change them first.", rows, table, cols)})
			}
		}
	}
	// The rest the server finds itself: try each change in a transaction
	// that is rolled back.
	if err := c.exec(ctx, "BEGIN TRANSACTION"); err != nil {
		return p, err
	}
	defer c.exec(context.WithoutCancel(ctx), "IF @@TRANCOUNT > 0 ROLLBACK TRANSACTION")
	for i, ch := range changes {
		if bad[i] {
			continue
		}
		if err := c.exec(ctx, "SAVE TRANSACTION "+checkSavepoint); err != nil {
			return p, err
		}
		if _, err := c.run(ctx, t, ch); err != nil {
			if ctx.Err() != nil {
				return p, ctx.Err()
			}
			if busyFails && number(err) == 1222 {
				return p, &driver.RowError{Change: i, Err: driver.ErrTableBusy}
			}
			col, msg := c.explainRowError(ctx, t, ch, err)
			p.Problems = append(p.Problems, driver.RowProblem{Change: i, Column: col, Message: msg})
			if c.state(ctx) == 1 {
				if err := c.exec(ctx, "ROLLBACK TRANSACTION "+checkSavepoint); err != nil {
					return p, err
				}
				continue
			}
			// A deadlock, or an error that ended the transaction: try
			// the rest in a new one.
			if err := c.exec(ctx, "IF @@TRANCOUNT > 0 ROLLBACK TRANSACTION; BEGIN TRANSACTION"); err != nil {
				return p, err
			}
		}
	}
	sort.SliceStable(p.Problems, func(i, j int) bool { return p.Problems[i].Change < p.Problems[j].Change })
	return p, nil
}

// countRefs counts the rows of r's table that point at the row a delete
// removes.
func (c *msConn) countRefs(ctx context.Context, t *rowTable, r rowRef, ch driver.RowChange) (int64, error) {
	q := dialect{}.QuoteIdent
	var args []any
	var parts []string
	for j, child := range r.childCols {
		v, ok := ch.Key[r.keyCols[j]]
		if !ok {
			o := ch.Original[r.keyCols[j]]
			if o == nil {
				return 0, nil
			}
			v = *o
		}
		args = append(args, arg(&v, t.col(r.keyCols[j])))
		parts = append(parts, q(child)+" = @p"+strconv.Itoa(len(args)))
	}
	var n int64
	err := c.queryRow(ctx, "SELECT count_big(*) FROM "+q(r.schema)+"."+q(r.table)+" WHERE "+strings.Join(parts, " AND "), args, &n)
	return n, err
}

var (
	quotedRe     = regexp.MustCompile(`'([^']*)'`)
	columnRe     = regexp.MustCompile(`column '([^']+)'`)
	constraintRe = regexp.MustCompile(`(?:constraint|index) '([^']+)'`)
	conflictRe   = regexp.MustCompile(`conflicted with the (FOREIGN KEY|REFERENCE|CHECK) constraint "([^"]+)"`)
)

// conversions are the errors of a value that does not convert to its
// column's type, which do not say the column; overflows are those of a
// value out of the type's range.
var (
	conversions = map[int32]bool{241: true, 242: true, 245: true, 8114: true, 8169: true, 9413: true, 220: true, 232: true, 244: true, 248: true, 8115: true}
	overflows   = map[int32]bool{220: true, 232: true, 244: true, 248: true, 8115: true}
)

// explainRowError turns SQL Server's error for a failed change into a
// problem in words, with the column at fault when there is one.
func (c *msConn) explainRowError(ctx context.Context, t *rowTable, ch driver.RowChange, err error) (col, msg string) {
	var me mssql.Error
	if !errors.As(err, &me) {
		return "", err.Error()
	}
	s := me.Message
	typ := func(col string) string {
		if at, ok := t.byName[col]; ok {
			return " (" + t.cols[at].typ + ")"
		}
		return ""
	}
	n := me.Number
	switch {
	case n == 515: // Cannot insert the value NULL into column 'x'
		if m := columnRe.FindStringSubmatch(s); m != nil {
			return m[1], m[1] + " cannot be NULL."
		}
	case n == 2627 || n == 2601: // Violation of UNIQUE KEY constraint 'k'; with unique index 'k'
		if m := constraintRe.FindStringSubmatch(s); m != nil {
			cols := t.uniques[m[1]]
			switch {
			case len(cols) == 1:
				return cols[0], "Another row already has this " + cols[0] + "."
			case len(cols) > 1:
				return cols[0], "Another row already has these values in " + strings.Join(cols, ", ") + "."
			}
		}
		return "", "Another row already has these values."
	case n == 547:
		m := conflictRe.FindStringSubmatch(s)
		switch {
		case m == nil:
		case m[1] == "CHECK":
			k := t.checks[m[2]]
			if on, list := choices(k.definition); on != "" {
				return on, on + " must be one of " + strings.Join(list, ", ") + "."
			}
			return k.column, "Breaks the check " + m[2] + "."
		case m[1] == "FOREIGN KEY":
			if col, msg, ok := c.missingParent(ctx, t, ch); ok {
				return col, msg
			}
			return "", "Breaks a foreign key: a value points at a row that does not exist."
		default:
			return "", "Rows in other tables still point at this row. Delete or change them first."
		}
	case n == 2628: // String or binary data would be truncated in table 't', column 'c'.
		if m := columnRe.FindStringSubmatch(s); m != nil {
			return m[1], "Too long for " + m[1] + typ(m[1]) + "."
		}
	case n == 8152:
		return "", "A value is too long for its column."
	case conversions[n]:
		if col := c.badValue(ctx, t, ch); col != "" {
			if overflows[n] {
				return col, "Out of range for " + col + typ(col) + "."
			}
			return col, "Not a valid value for " + col + typ(col) + "."
		}
		return "", "A value does not fit its column: " + s
	case n == 1222:
		return "", "Another session is changing this row, so it could not be tried. Try again when it is done."
	case n == 1205:
		return "", "It deadlocked with another session. Try again."
	case n == 13609:
		return "", "Not valid JSON."
	}
	if m := quotedRe.FindStringSubmatch(s); m != nil {
		if _, ok := t.byName[m[1]]; ok {
			col = m[1]
		}
	}
	return col, "SQL Server refuses it: " + s
}

// converted are the values of a change that are tried as their column's
// type: those not NULL, in a column that does not take any text.
func converted(t *rowTable, ch driver.RowChange) []column {
	var out []column
	for _, col := range t.columnsOf(ch.Values) {
		if ch.Values[col.name] != nil && !textTypes[col.baseType] && !binaryTypes[col.baseType] && !col.readOnly() {
			out = append(out, col)
		}
	}
	return out
}

// badValues finds the values of a change that do not convert to their
// columns' types, trying them all in one query.
func (c *msConn) badValues(ctx context.Context, t *rowTable, i int, ch driver.RowChange) ([]driver.RowProblem, error) {
	cols := converted(t, ch)
	if len(cols) == 0 {
		return nil, nil
	}
	parts := make([]string, len(cols))
	args := make([]any, len(cols))
	oks := make([]any, len(cols))
	got := make([]int, len(cols))
	for j, col := range cols {
		parts[j] = fmt.Sprintf("CASE WHEN TRY_CONVERT(%s, @p%d) IS NULL THEN 0 ELSE 1 END", col.sysType(), j+1)
		args[j], oks[j] = arg(ch.Values[col.name], col), &got[j]
	}
	if err := c.queryRow(ctx, "SELECT "+strings.Join(parts, ", "), args, oks...); err != nil {
		return nil, err
	}
	var out []driver.RowProblem
	for j, col := range cols {
		if got[j] == 1 {
			continue
		}
		msg := "Not a valid value for " + col.name + " (" + col.typ + ")."
		if numericTypes[col.baseType] && numberLiteral.MatchString(*ch.Values[col.name]) {
			msg = "Out of range for " + col.name + " (" + col.typ + ")."
		}
		out = append(out, driver.RowProblem{Change: i, Column: col.name, Message: msg})
	}
	return out, nil
}

// badValue finds the first value of a change that does not convert to
// its column's type.
func (c *msConn) badValue(ctx context.Context, t *rowTable, ch driver.RowChange) string {
	prs, err := c.badValues(ctx, t, 0, ch)
	if err != nil || len(prs) == 0 {
		return ""
	}
	return prs[0].Column
}

// missingParent finds the foreign key whose new values point at no row.
func (c *msConn) missingParent(ctx context.Context, t *rowTable, ch driver.RowChange) (col, msg string, ok bool) {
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
			args = append(args, arg(v, t.col(child)))
			parts = append(parts, q(fk.RefColumns[j])+" = @p"+strconv.Itoa(len(args)))
			shown = append(shown, fmt.Sprintf("%s %s", fk.RefColumns[j], *v))
		}
		if skip {
			continue
		}
		var one int
		err := c.queryRow(ctx, "SELECT TOP (1) 1 FROM "+q(fk.RefSchema)+"."+q(fk.RefTable)+" WHERE "+strings.Join(parts, " AND "), args, &one)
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
// until the transaction ends when lock is true; nil when there is none.
func (c *msConn) readRow(ctx context.Context, t *rowTable, where string, args []any, lock bool) (map[string]*string, error) {
	q := "SELECT TOP (1) * FROM " + t.name
	if lock {
		q += " WITH (UPDLOCK, HOLDLOCK, ROWLOCK)"
	}
	st, err := c.query(ctx, q+" WHERE "+where, args, false, false)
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

func (c *msConn) ApplyRows(ctx context.Context, o driver.Object, changes []driver.RowChange, lockWait time.Duration) (driver.RowsResult, error) {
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
	if err := c.exec(ctx, "BEGIN TRANSACTION"); err != nil {
		return res, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = c.exec(context.WithoutCancel(ctx), "IF @@TRANCOUNT > 0 ROLLBACK TRANSACTION")
		}
	}()
	busy := func(i int, err error) error {
		if number(err) == 1222 {
			err = driver.ErrTableBusy
		}
		return &driver.RowError{Change: i, Err: err}
	}

	var undo []string
	applied := make([]driver.RowChange, len(changes))
	for i, ch := range changes {
		// The row must still be as it was read: in the columns an update
		// changes, or in every column for a delete. Reading it locks it
		// until the commit, so the change below finds it by its key.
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
		given, err := c.run(ctx, t, ch)
		if err != nil {
			return res, busy(i, err)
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
				}
				if v, ok := given[k]; ok {
					at[k] = v
				}
			}
			if len(at) < len(t.key) {
				if t.insteadOf {
					// A trigger made the row, and SQL Server does not say
					// which: there is nothing to read back.
					applied[i] = driver.RowChange{Kind: ch.Kind, Key: ch.Key, Values: ch.Values, Original: ch.Original}
					undo = append(undo, "-- "+strings.ReplaceAll(t.preview(ch), "\n", " ")+" (a trigger made the row; Rida cannot tell which)")
					continue
				}
				return res, &driver.RowError{Change: i, Err: driver.ErrRowChanged}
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
	if c.state(ctx) != 1 {
		return res, errors.New("the transaction ended on an error, so nothing was saved")
	}
	if err := c.exec(ctx, "COMMIT TRANSACTION"); err != nil {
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
// does not compute. An identity column keeps its number.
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
