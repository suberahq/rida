package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// rowTable is a MergeTree table whose rows can be changed one at a time.
// ClickHouse has no unique keys: a change finds its row by the primary
// key and the values it was read with, and is made only when they find
// one row.
type rowTable struct {
	name  string // database.table, quoted
	table string
	cols  []column
	index map[string]int
	key   []string // primary key columns
	// fixed are the columns ALTER UPDATE cannot change: the sorting and
	// partition keys.
	fixed map[string]string
	views []string // materialized views that receive inserted rows
}

func (c *chConn) rowTable(ctx context.Context, o driver.Object) (*rowTable, error) {
	if o.Kind != driver.KindTable {
		return nil, errors.New("only a table's rows can be changed")
	}
	rows, err := c.all(ctx, `SELECT engine, partition_key, arrayZip(dependencies_database, dependencies_table) FROM system.tables
		WHERE database = ? AND name = ? AND NOT is_temporary`, o.Schema, o.Name)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, driver.ErrNoColumns
	}
	if engine := str(rows[0][0]); !strings.HasSuffix(engine, "MergeTree") {
		return nil, fmt.Errorf("rows of a %s table cannot be changed one at a time; ClickHouse updates and deletes rows in MergeTree tables", engine)
	}
	cols, err := c.columns(ctx, o.Schema, o.Name)
	if err != nil {
		return nil, err
	}
	q := dialect{}.QuoteIdent
	t := &rowTable{name: q(o.Schema) + "." + q(o.Name), table: o.Name, cols: cols, index: map[string]int{}, fixed: map[string]string{}}
	partition := str(rows[0][1])
	for i, col := range cols {
		t.index[col.name] = i
		if col.primary {
			t.key = append(t.key, col.name)
		}
		switch {
		case col.sorting || col.primary:
			t.fixed[col.name] = "sorting key"
		case partition != "" && mentions(partition, "", col.name):
			t.fixed[col.name] = "partition key"
		}
	}
	for _, m := range dependency.FindAllStringSubmatch(str(rows[0][2]), -1) {
		t.views = append(t.views, unquoteTuple(m[2]))
	}
	return t, nil
}

func (t *rowTable) col(name string) (column, bool) {
	i, ok := t.index[name]
	if !ok {
		return column{}, false
	}
	return t.cols[i], true
}

// plainString is a type whose values are written as they are.
var plainString = regexp.MustCompile(`^(Nullable\()?(LowCardinality\()?(Nullable\()?(String|FixedString\(\d+\))\)*$`)

// value is v as SQL for a column of type typ: strings quoted, whole
// numbers bare, the rest converted from their text.
func value(v *string, typ string) string {
	switch {
	case v == nil:
		return "NULL"
	case plainString.MatchString(typ):
		return quote(*v)
	case wholeNumber.MatchString(*v) && strings.HasPrefix(castable(typ), "Int"), wholeNumber.MatchString(*v) && strings.HasPrefix(castable(typ), "UInt"):
		return *v
	}
	return "CAST(" + quote(*v) + ", " + quote(typ) + ")"
}

var wholeNumber = regexp.MustCompile(`^-?\d+$`)

// where finds a row by its key and the values it was read with.
func (t *rowTable) where(ch driver.RowChange) string {
	q := dialect{}.QuoteIdent
	var parts []string
	seen := map[string]bool{}
	add := func(name string, v *string) {
		col, ok := t.col(name)
		if !ok || seen[name] || col.computed() {
			return
		}
		seen[name] = true
		if v == nil {
			parts = append(parts, q(name)+" IS NULL")
			return
		}
		parts = append(parts, q(name)+" = "+value(v, col.typ))
	}
	for _, k := range t.key {
		if v, ok := ch.Key[k]; ok {
			add(k, &v)
		}
	}
	names := make([]string, 0, len(ch.Original))
	for name := range ch.Original {
		names = append(names, name)
	}
	sort.Slice(names, func(a, b int) bool { return t.index[names[a]] < t.index[names[b]] })
	for _, name := range names {
		add(name, ch.Original[name])
	}
	return strings.Join(parts, " AND ")
}

// changed lists the columns a change gives, in table order.
func (t *rowTable) changed(values map[string]*string) []column {
	var out []column
	for _, col := range t.cols {
		if _, ok := values[col.name]; ok {
			out = append(out, col)
		}
	}
	return out
}

// statement is a change as SQL, as it runs.
func (t *rowTable) statement(ch driver.RowChange) string {
	q := dialect{}.QuoteIdent
	switch ch.Kind {
	case driver.RowInsert:
		cols := t.changed(ch.Values)
		names, vals := make([]string, len(cols)), make([]string, len(cols))
		for i, col := range cols {
			names[i], vals[i] = q(col.name), value(ch.Values[col.name], col.typ)
		}
		return "INSERT INTO " + t.name + " (" + strings.Join(names, ", ") + ") VALUES (" + strings.Join(vals, ", ") + ")"
	case driver.RowUpdate:
		var sets []string
		for _, col := range t.changed(ch.Values) {
			sets = append(sets, q(col.name)+" = "+value(ch.Values[col.name], col.typ))
		}
		// The statement waits for its change, wherever it runs: ClickHouse
		// makes updates in the background otherwise.
		return "ALTER TABLE " + t.name + " UPDATE " + strings.Join(sets, ", ") + " WHERE " + t.where(ch) + " SETTINGS mutations_sync = 2"
	default:
		return "DELETE FROM " + t.name + " WHERE " + t.where(ch) + " SETTINGS lightweight_deletes_sync = 2"
	}
}

// shape finds what a change asks for that cannot be done at all.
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
		col, ok := t.col(name)
		switch {
		case !ok:
			add(name, "The table has no column "+name+".")
		case col.computed():
			add(name, name+" is computed by the database and cannot be set.")
		case ch.Kind == driver.RowUpdate && t.fixed[name] != "":
			add(name, name+" is in the table's "+t.fixed[name]+", which ClickHouse cannot change in a row. Delete the row and insert it again.")
		case ch.Values[name] == nil && !nullable(col.typ):
			add(name, name+" cannot be NULL.")
		}
	}
	return out
}

// badValues finds values that do not convert to their columns' types.
func (c *chConn) badValues(ctx context.Context, t *rowTable, i int, ch driver.RowChange) ([]driver.RowProblem, error) {
	var out []driver.RowProblem
	for _, col := range t.changed(ch.Values) {
		v := ch.Values[col.name]
		if v == nil || plainString.MatchString(col.typ) {
			continue
		}
		msg := "Not a valid value for " + col.name + " (" + col.typ + ")."
		if base := castable(col.typ); base != "" {
			rows, err := c.all(ctx, "SELECT accurateCastOrNull(?, ?) IS NULL", *v, base)
			if err != nil {
				return nil, err
			}
			if str(rows[0][0]) == "1" {
				if numberText.MatchString(*v) && !strings.Contains(base, "Date") {
					msg = "Out of range for " + col.name + " (" + col.typ + ")."
				}
				out = append(out, driver.RowProblem{Change: i, Column: col.name, Message: msg})
			}
			continue
		}
		if _, err := c.all(ctx, "SELECT ignore(CAST(?, ?))", *v, col.typ); err != nil {
			var e *Error
			if !errors.As(err, &e) {
				return nil, err
			}
			out = append(out, driver.RowProblem{Change: i, Column: col.name, Message: msg})
		}
	}
	return out, nil
}

// matches counts the rows a change's WHERE finds.
func (c *chConn) matches(ctx context.Context, t *rowTable, ch driver.RowChange) (int64, error) {
	rows, err := c.all(ctx, "SELECT count() FROM "+t.name+" WHERE "+t.where(ch))
	if err != nil {
		return 0, err
	}
	n, _ := strconv.ParseInt(str(rows[0][0]), 10, 64)
	return n, nil
}

func (c *chConn) CheckRows(ctx context.Context, o driver.Object, changes []driver.RowChange) (driver.RowsPlan, error) {
	t, err := c.rowTable(ctx, o)
	if err != nil {
		return driver.RowsPlan{}, err
	}
	if len(t.key) == 0 {
		return driver.RowsPlan{}, driver.ErrNoPrimaryKey
	}
	return c.checkRows(ctx, t, changes)
}

func (c *chConn) checkRows(ctx context.Context, t *rowTable, changes []driver.RowChange) (driver.RowsPlan, error) {
	p := driver.RowsPlan{Statements: []string{}, Problems: []driver.RowProblem{}, Triggers: []string{}, Effects: []string{}}
	inserts, others := false, false
	for i, ch := range changes {
		p.Statements = append(p.Statements, t.statement(ch)+";")
		prs := t.shape(i, ch)
		if len(prs) == 0 {
			bad, err := c.badValues(ctx, t, i, ch)
			if err != nil {
				return p, err
			}
			prs = bad
		}
		if len(prs) == 0 && ch.Kind != driver.RowInsert {
			n, err := c.matches(ctx, t, ch)
			if err != nil {
				return p, err
			}
			switch {
			case n == 0:
				prs = append(prs, driver.RowProblem{Change: i, Message: "The row was changed or deleted since it was read."})
			case n > 1:
				prs = append(prs, driver.RowProblem{Change: i, Message: fmt.Sprintf(
					"%d rows have this row's values. ClickHouse has no unique key, so Rida changes a row only when its values find it alone.", n)})
			}
		}
		p.Problems = append(p.Problems, prs...)
		if ch.Kind == driver.RowInsert {
			inserts = true
		} else {
			others = true
		}
	}
	if inserts {
		for _, v := range t.views {
			p.Triggers = append(p.Triggers, v+" (materialized view, on insert)")
		}
	}
	if others && len(t.views) > 0 {
		p.Effects = append(p.Effects, "Materialized views fed by "+t.table+" ("+strings.Join(t.views, ", ")+
			") see inserts only, not updates or deletes.")
	}
	if others {
		p.Effects = append(p.Effects, "ClickHouse rewrites the data parts that hold an updated row, which takes a moment on a large table.")
	}
	return p, nil
}

// insertable is a row's values an insert can put back: those ClickHouse
// does not compute.
func (t *rowTable) insertable(row map[string]*string) map[string]*string {
	out := map[string]*string{}
	for name, v := range row {
		if col, ok := t.col(name); ok && !col.computed() {
			out[name] = v
		}
	}
	return out
}

// undo is the statement that puts a row back after a change.
func (t *rowTable) undo(ch driver.RowChange, key map[string]string) string {
	switch ch.Kind {
	case driver.RowInsert:
		return t.statement(driver.RowChange{Kind: driver.RowDelete, Key: key, Original: t.insertable(ch.Values)}) + ";"
	case driver.RowUpdate:
		back, now := map[string]*string{}, map[string]*string{}
		for name, v := range ch.Values {
			back[name], now[name] = ch.Original[name], v
		}
		return t.statement(driver.RowChange{Kind: driver.RowUpdate, Key: key, Values: back, Original: now}) + ";"
	default:
		return t.statement(driver.RowChange{Kind: driver.RowInsert, Values: t.insertable(ch.Original)}) + ";"
	}
}

func (c *chConn) ApplyRows(ctx context.Context, o driver.Object, changes []driver.RowChange, lockWait time.Duration) (driver.RowsResult, error) {
	res := driver.RowsResult{Undo: []string{}}
	t, err := c.rowTable(ctx, o)
	if err != nil {
		return res, err
	}
	if len(t.key) == 0 {
		return res, driver.ErrNoPrimaryKey
	}
	p, err := c.checkRows(ctx, t, changes)
	res.Plan = p
	if err != nil {
		return res, err
	}
	if len(p.Problems) > 0 {
		return res, driver.ErrRowProblems
	}
	settings := url.Values{
		// Each change is done before the next, and before Apply returns.
		"mutations_sync":               {"2"},
		"lightweight_deletes_sync":     {"2"},
		"async_insert":                 {"0"},
		"lock_acquire_timeout":         {strconv.FormatInt(max(int64((lockWait+time.Second-1)/time.Second), 1), 10)},
		"input_format_null_as_default": {"0"},
	}
	var undo []string
	for i, ch := range changes {
		if ch.Kind != driver.RowInsert {
			// Another session may have changed the row since the check.
			n, err := c.matches(ctx, t, ch)
			if err == nil && n != 1 {
				err = driver.ErrRowChanged
			}
			if err != nil {
				return c.partly(res, undo, i, err)
			}
		}
		if _, err := c.allWith(ctx, t.statement(ch), settings); err != nil {
			if codeOf(err) == codeDeadlockAvoided {
				err = driver.ErrTableBusy
			}
			return c.partly(res, undo, i, err)
		}
		key := ch.Key
		if ch.Kind == driver.RowInsert {
			key = map[string]string{}
			for _, k := range t.key {
				if v := ch.Values[k]; v != nil {
					key[k] = *v
				}
			}
		}
		applied := driver.RowChange{Kind: ch.Kind, Key: key, Values: ch.Values, Original: ch.Original}
		if ch.Kind == driver.RowDelete {
			applied.Values = t.insertable(ch.Original)
		}
		res.Applied = append(res.Applied, applied)
		undo = append(undo, t.undo(ch, key))
	}
	slices.Reverse(undo)
	res.Undo = undo
	return res, nil
}

// partly ends a commit that failed at change i. ClickHouse has no
// transactions, so the changes before it stay made; the result keeps
// them and their undo.
func (c *chConn) partly(res driver.RowsResult, undo []string, i int, err error) (driver.RowsResult, error) {
	slices.Reverse(undo)
	res.Undo = undo
	return res, &driver.RowError{Change: i, Err: err, Saved: i}
}
