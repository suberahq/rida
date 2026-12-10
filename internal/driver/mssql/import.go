package mssql

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/suberahq/rida/internal/driver"
)

// batchSize is how many rows one statement writes: at most 1,000 rows
// and 2,100 parameters, SQL Server's limits, with some to spare.
func batchSize(cols int) int { return max(1, min(1000, 2000/max(cols, 1))) }

const importSavepoint = "rida_import"

// CheckImport checks the rows' values in a few queries, then tries the
// rows in a transaction that is rolled back, many to a statement, and one
// at a time only in a batch that fails.
func (c *msConn) CheckImport(ctx context.Context, o driver.Object, in driver.ImportRows) (driver.ImportCheck, error) {
	if c.InTransaction() {
		return driver.ImportCheck{}, driver.ErrInTransaction
	}
	t, err := c.rowTable(ctx, o)
	if err != nil {
		return driver.ImportCheck{}, err
	}
	restore, err := c.editSession(ctx, checkLockWait)
	if err != nil {
		return driver.ImportCheck{}, err
	}
	defer restore()
	p, _, err := c.checkImport(ctx, t, in)
	return p, err
}

// importColumns are the table's columns being imported, in order.
func (t *rowTable) importColumns(in driver.ImportRows) ([]column, error) {
	var cols []column
	seen := map[string]bool{}
	for _, name := range in.Columns {
		at, ok := t.byName[name]
		switch {
		case !ok:
			return nil, fmt.Errorf("the table has no column %s", name)
		case t.cols[at].readOnly():
			return nil, fmt.Errorf("%s is computed by the database and cannot be imported", name)
		case seen[name]:
			return nil, fmt.Errorf("%s is imported twice", name)
		}
		seen[name] = true
		cols = append(cols, t.cols[at])
	}
	if len(cols) == 0 {
		return nil, errors.New("no columns are imported")
	}
	for i, r := range in.Rows {
		if len(r) != len(cols) {
			return nil, fmt.Errorf("row %d has %d values for %d columns", i+1, len(r), len(cols))
		}
	}
	return cols, nil
}

// importMatch is the first key, the primary key and then unique indexes
// by name, whose columns are all imported.
func (t *rowTable) importMatch(imported map[string]bool) []string {
	keys := [][]string{t.key}
	var names []string
	for name := range t.uniques {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, n := range names {
		keys = append(keys, t.uniques[n])
	}
	for _, k := range keys {
		if len(k) > 0 && !slices.ContainsFunc(k, func(c string) bool { return !imported[c] }) {
			return k
		}
	}
	return nil
}

func importSets(cols []column, match []string) []column {
	var out []column
	for _, col := range cols {
		if !slices.Contains(match, col.name) {
			out = append(out, col)
		}
	}
	return out
}

func (c *msConn) checkImport(ctx context.Context, t *rowTable, in driver.ImportRows) (driver.ImportCheck, map[int]bool, error) {
	p := driver.ImportCheck{Problems: []driver.RowProblem{}, Missing: []string{}, Duplicates: map[int]int{},
		Existing: map[int]string{}, Triggers: []string{}, Preview: [][]*string{}}
	cols, err := t.importColumns(in)
	if err != nil {
		return p, nil, err
	}
	imported := map[string]bool{}
	identity := -1
	for j, col := range cols {
		imported[col.name] = true
		if col.identity {
			identity = j
		}
	}
	for _, col := range t.cols {
		if !imported[col.name] && !col.nullable && col.dflt == "" && !col.readOnly() && !col.identity {
			p.Missing = append(p.Missing, col.name)
		}
	}
	p.Match = t.importMatch(imported)

	changes := make([]driver.RowChange, len(in.Rows))
	bad := map[int]bool{}
	for i, r := range in.Rows {
		vals := make(map[string]*string, len(cols))
		for j, col := range cols {
			vals[col.name] = r[j]
		}
		changes[i] = driver.RowChange{Kind: driver.RowInsert, Values: vals}
		for _, prob := range t.shape(i, changes[i]) {
			if !imported[prob.Column] && slices.Contains(p.Missing, prob.Column) {
				continue
			}
			p.Problems = append(p.Problems, prob)
			bad[i] = true
		}
		// Numbering by hand is on for a whole statement, so an imported
		// identity column needs a number in every row.
		if identity >= 0 && r[identity] == nil && !bad[i] {
			p.Problems = append(p.Problems, driver.RowProblem{Change: i, Column: cols[identity].name,
				Message: cols[identity].name + " is numbered by the database: give every row a number, or leave the column out."})
			bad[i] = true
		}
	}
	sets := importSets(cols, p.Match)
	if len(changes) > 0 {
		probe := []driver.RowChange{changes[0]}
		if in.OnMatch == driver.ImportUpdate && p.Match != nil && len(sets) > 0 {
			probe = append(probe, driver.RowChange{Kind: driver.RowUpdate})
		}
		p.Triggers = t.firing(probe)
	}
	if len(p.Missing) > 0 {
		// Every row would fail for the same reason, said once.
		return p, bad, nil
	}
	// Values that do not convert end SQL Server's transaction, so they
	// are found first.
	if err := c.importBadValues(ctx, cols, in.Rows, bad, &p); err != nil {
		return p, nil, err
	}

	var write []int
	first := map[string]int{}
	for i, ch := range changes {
		if bad[i] {
			continue
		}
		if p.Match != nil {
			if k, ok := keyText(ch.Values, p.Match); ok {
				if j, seen := first[k]; seen {
					p.Duplicates[i] = j
					continue
				}
				first[k] = i
			}
		}
		write = append(write, i)
	}
	if p.Match != nil {
		if err := c.findExisting(ctx, t, p.Match, changes, write, p.Existing); err != nil {
			return p, nil, err
		}
	}

	var inserts, updates []int
	for _, i := range write {
		if _, ok := p.Existing[i]; !ok {
			inserts = append(inserts, i)
		} else if in.OnMatch == driver.ImportUpdate && len(sets) > 0 {
			updates = append(updates, i)
		}
	}
	add := func(i int, err error) {
		col, msg := c.explainRowError(ctx, t, changes[i], err)
		p.Problems = append(p.Problems, driver.RowProblem{Change: i, Column: col, Message: msg})
		bad[i] = true
	}
	if err := c.exec(ctx, "BEGIN TRANSACTION"); err != nil {
		return p, nil, err
	}
	err = c.tryImport(ctx, t, cols, sets, p.Match, in.Rows, inserts, updates, add)
	_ = c.exec(context.WithoutCancel(ctx), "IF @@TRANCOUNT > 0 ROLLBACK TRANSACTION")
	if err != nil {
		return p, nil, err
	}
	sort.SliceStable(p.Problems, func(a, b int) bool { return p.Problems[a].Change < p.Problems[b].Change })

	var good []int
	for _, i := range write {
		if !bad[i] {
			good = append(good, i)
		}
	}
	c.importPreview(ctx, cols, in.Rows, good, &p)
	return p, bad, nil
}

// importBadValues finds values that do not convert to their columns'
// types, many rows to a query.
func (c *msConn) importBadValues(ctx context.Context, cols []column, rows [][]*string, bad map[int]bool, p *driver.ImportCheck) error {
	var conv []int // columns to try
	for j, col := range cols {
		if !textTypes[col.baseType] && !binaryTypes[col.baseType] {
			conv = append(conv, j)
		}
	}
	if len(conv) == 0 {
		return nil
	}
	var todo []int
	for i := range rows {
		if !bad[i] {
			todo = append(todo, i)
		}
	}
	size := batchSize(len(conv))
	for at := 0; at < len(todo); at += size {
		batch := todo[at:min(at+size, len(todo))]
		var tuples, flags, anyBad []string
		var args []any
		for b, i := range batch {
			cells := []string{strconv.Itoa(b)}
			for _, j := range conv {
				args = append(args, arg(rows[i][j], cols[j]))
				cells = append(cells, "@p"+strconv.Itoa(len(args)))
			}
			tuples = append(tuples, "("+strings.Join(cells, ", ")+")")
		}
		names := []string{"n"}
		for k, j := range conv {
			x := fmt.Sprintf("x.c%d", k+1)
			names = append(names, fmt.Sprintf("c%d", k+1))
			test := fmt.Sprintf("%s IS NOT NULL AND TRY_CONVERT(%s, %s) IS NULL", x, cols[j].sysType(), x)
			flags = append(flags, "CASE WHEN "+test+" THEN 1 ELSE 0 END")
			anyBad = append(anyBad, "("+test+")")
		}
		q := "SELECT x.n, " + strings.Join(flags, ", ") + " FROM (VALUES " + strings.Join(tuples, ", ") + ") AS x(" +
			strings.Join(names, ", ") + ") WHERE " + strings.Join(anyBad, " OR ")
		st, err := c.query(ctx, q, args, false, false)
		if err != nil {
			return err
		}
		for st.Next() {
			row := st.Row()
			n, _ := strconv.Atoi(string(row[0]))
			if n < 0 || n >= len(batch) {
				continue
			}
			i := batch[n]
			for k, j := range conv {
				if string(row[k+1]) != "1" {
					continue
				}
				col := cols[j]
				msg := "Not a valid value for " + col.name + " (" + col.typ + ")."
				if numericTypes[col.baseType] && numberLiteral.MatchString(*rows[i][j]) {
					msg = "Out of range for " + col.name + " (" + col.typ + ")."
				}
				p.Problems = append(p.Problems, driver.RowProblem{Change: i, Column: col.name, Message: msg})
				bad[i] = true
			}
		}
		err = st.Err()
		st.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// tryImport writes the rows to insert, a batch at a time, and updates the
// matching rows, each under a savepoint; a batch that fails is tried a
// row at a time to find the rows at fault.
func (c *msConn) tryImport(ctx context.Context, t *rowTable, cols, sets []column, match []string, rows [][]*string,
	inserts, updates []int, add func(int, error)) error {
	attempt := func(q string, args []any) (failed error, err error) {
		if err := c.exec(ctx, "SAVE TRANSACTION "+importSavepoint); err != nil {
			return nil, err
		}
		if failed = c.runImport(ctx, t, q, args, nil); failed == nil {
			return nil, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if c.state(ctx) == 1 {
			return failed, c.exec(ctx, "ROLLBACK TRANSACTION "+importSavepoint)
		}
		// An error that ended the transaction: go on in a new one.
		return failed, c.exec(ctx, "IF @@TRANCOUNT > 0 ROLLBACK TRANSACTION; BEGIN TRANSACTION")
	}
	size := batchSize(len(cols))
	for at := 0; at < len(inserts); at += size {
		batch := inserts[at:min(at+size, len(inserts))]
		q, args := t.insertRows(cols, rows, batch, false)
		failed, err := attempt(q, args)
		if err != nil {
			return err
		}
		if failed == nil {
			continue
		}
		if len(batch) == 1 {
			add(batch[0], failed)
			continue
		}
		for _, i := range batch {
			q, args := t.insertRows(cols, rows, []int{i}, false)
			failed, err := attempt(q, args)
			if err != nil {
				return err
			}
			if failed != nil {
				add(i, failed)
			}
		}
	}
	for _, i := range updates {
		q, args := t.updateRow(cols, sets, match, rows[i])
		failed, err := attempt(q, args)
		if err != nil {
			return err
		}
		if failed != nil {
			add(i, failed)
		}
	}
	return nil
}

// insertRows is one INSERT of the given rows, numbering by hand when the
// identity column is imported. With keys, it returns the primary keys of
// the rows it added.
func (t *rowTable) insertRows(cols []column, rows [][]*string, which []int, keys bool) (string, []any) {
	q := dialect{}.QuoteIdent
	names := make([]string, len(cols))
	identity := false
	for j, col := range cols {
		names[j] = q(col.name)
		identity = identity || col.identity
	}
	var args []any
	tuples := make([]string, len(which))
	for b, i := range which {
		marks := make([]string, len(cols))
		for j, col := range cols {
			args = append(args, arg(rows[i][j], col))
			marks[j] = "@p" + strconv.Itoa(len(args))
		}
		tuples[b] = "(" + strings.Join(marks, ", ") + ")"
	}
	s := "SET NOCOUNT ON;\nDECLARE @rida_err int;\n"
	output := ""
	if keys && len(t.key) > 0 {
		var decl, out []string
		for _, k := range t.key {
			decl = append(decl, q(k)+" "+t.col(k).sysType())
			out = append(out, "INSERTED."+q(k))
		}
		s += "DECLARE @rida_key TABLE (" + strings.Join(decl, ", ") + ");\n"
		output = " OUTPUT " + strings.Join(out, ", ") + " INTO @rida_key"
	}
	if identity {
		s += "SET IDENTITY_INSERT " + t.name + " ON;\n"
	}
	s += "INSERT INTO " + t.name + " (" + strings.Join(names, ", ") + ")" + output + " VALUES " + strings.Join(tuples, ", ") +
		";\nSET @rida_err = @@ERROR;\n"
	if identity {
		s += "SET IDENTITY_INSERT " + t.name + " OFF;\n"
	}
	if output != "" {
		s += "IF @rida_err = 0 SELECT * FROM @rida_key;"
	}
	return s, args
}

// updateRow sets a matching row's imported columns.
func (t *rowTable) updateRow(cols, sets []column, match []string, row []*string) (string, []any) {
	q := dialect{}.QuoteIdent
	at := map[string]int{}
	for j, col := range cols {
		at[col.name] = j
	}
	var set []string
	var args []any
	for _, col := range sets {
		args = append(args, arg(row[at[col.name]], col))
		set = append(set, q(col.name)+" = @p"+strconv.Itoa(len(args)))
	}
	w := t.matchWhere(match, func(k string) *string { return row[at[k]] }, &args)
	return "UPDATE " + t.name + " SET " + strings.Join(set, ", ") + " WHERE " + w, args
}

// matchWhere finds a row by the match key's values.
func (t *rowTable) matchWhere(match []string, value func(string) *string, args *[]any) string {
	q := dialect{}.QuoteIdent
	var parts []string
	for _, k := range match {
		*args = append(*args, arg(value(k), t.col(k)))
		parts = append(parts, q(k)+" = @p"+strconv.Itoa(len(*args)))
	}
	return strings.Join(parts, " AND ")
}

// runImport runs an import statement, and reads the keys it returns into
// keys when not nil. An error that ends only the INSERT is the batch's.
func (c *msConn) runImport(ctx context.Context, t *rowTable, q string, args []any, keys *[]map[string]string) error {
	rows, err := c.conn.QueryContext(ctx, q, args...)
	if err != nil {
		return c.fail(ctx, err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(vals))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return c.fail(ctx, err)
		}
		if keys != nil {
			key := map[string]string{}
			for i, name := range cols {
				typ := ""
				if at, ok := t.byName[name]; ok {
					typ = t.cols[at].baseType
				}
				if b := text(vals[i], typ); b != nil {
					key[name] = string(b)
				}
			}
			*keys = append(*keys, key)
		}
	}
	for rows.NextResultSet() {
		for rows.Next() {
		}
	}
	if err := rows.Close(); err != nil {
		return c.fail(ctx, err)
	}
	return c.fail(ctx, rows.Err())
}

func keyText(vals map[string]*string, key []string) (string, bool) {
	parts := make([]string, len(key))
	for j, k := range key {
		v := vals[k]
		if v == nil {
			return "", false
		}
		parts[j] = *v
	}
	return strings.Join(parts, "\x00"), true
}

// findExisting finds rows whose match key is already in the table, with
// a label for the row there: its primary key, or else the key matched.
func (c *msConn) findExisting(ctx context.Context, t *rowTable, match []string, changes []driver.RowChange, rows []int, out map[int]string) error {
	var order []int
	for _, i := range rows {
		if _, ok := keyText(changes[i].Values, match); ok {
			order = append(order, i)
		}
	}
	label := t.key
	if len(label) == 0 {
		label = match
	}
	q := dialect{}.QuoteIdent
	var sel, on []string
	names := []string{"n"}
	for _, k := range label {
		sel = append(sel, "t."+q(k))
	}
	for j, k := range match {
		on = append(on, fmt.Sprintf("t.%s = x.c%d", q(k), j+1))
		names = append(names, fmt.Sprintf("c%d", j+1))
	}
	size := batchSize(len(match))
	for at := 0; at < len(order); at += size {
		batch := order[at:min(at+size, len(order))]
		var tuples []string
		var args []any
		for b, i := range batch {
			cells := []string{strconv.Itoa(b)}
			for _, k := range match {
				args = append(args, arg(changes[i].Values[k], t.col(k)))
				cells = append(cells, "@p"+strconv.Itoa(len(args)))
			}
			tuples = append(tuples, "("+strings.Join(cells, ", ")+")")
		}
		query := "SELECT x.n, " + strings.Join(sel, ", ") + " FROM (VALUES " + strings.Join(tuples, ", ") + ") AS x(" +
			strings.Join(names, ", ") + ") JOIN " + t.name + " AS t ON " + strings.Join(on, " AND ")
		st, err := c.query(ctx, query, args, false, false)
		if err != nil {
			return err
		}
		for st.Next() {
			row := st.Row()
			n, _ := strconv.Atoi(string(row[0]))
			if n < 0 || n >= len(batch) {
				continue
			}
			var words []string
			for j, k := range label {
				v := "NULL"
				if row[j+1] != nil {
					v = string(row[j+1])
				}
				words = append(words, k+" "+v)
			}
			out[batch[n]] = strings.Join(words, ", ")
		}
		err = st.Err()
		st.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// importPreview converts the first good rows to their columns' types and
// reads them back, as the table would store them.
func (c *msConn) importPreview(ctx context.Context, cols []column, rows [][]*string, good []int, p *driver.ImportCheck) {
	for _, i := range good[:min(5, len(good))] {
		var sel []string
		var args []any
		for j, col := range cols {
			args = append(args, arg(rows[i][j], col))
			sel = append(sel, fmt.Sprintf("CONVERT(%s, @p%d)", col.sysType(), len(args)))
		}
		st, err := c.query(ctx, "SELECT "+strings.Join(sel, ", "), args, false, false)
		if err != nil {
			return
		}
		if st.Next() {
			out := make([]*string, len(cols))
			for j, v := range st.Row() {
				if v != nil {
					s := string(v)
					out[j] = &s
				}
			}
			p.Preview = append(p.Preview, out)
		}
		st.Close()
	}
}

func (c *msConn) ApplyImport(ctx context.Context, o driver.Object, in driver.ImportRows, opts driver.ImportOptions) (driver.ImportResult, error) {
	res := driver.ImportResult{Undo: []string{}}
	if c.InTransaction() {
		return res, driver.ErrInTransaction
	}
	t, err := c.rowTable(ctx, o)
	if err != nil {
		return res, err
	}
	restore, err := c.editSession(ctx, opts.LockWait)
	if err != nil {
		return res, err
	}
	defer restore()
	check, bad, err := c.checkImport(ctx, t, in)
	res.Check = check
	if err != nil {
		return res, err
	}
	switch {
	case len(check.Missing) > 0:
		return res, driver.ErrImportMissing
	case in.OnMatch == driver.ImportStop && len(check.Existing) > 0:
		return res, driver.ErrImportMatches
	}
	cols, _ := t.importColumns(in)
	sets := importSets(cols, check.Match)
	var todo []int
	for i := range in.Rows {
		_, dup := check.Duplicates[i]
		_, exists := check.Existing[i]
		if !bad[i] && !dup && (!exists || in.OnMatch == driver.ImportUpdate && len(sets) > 0) {
			todo = append(todo, i)
		}
	}
	if len(todo) == 0 {
		return res, driver.ErrImportNothing
	}
	at := map[string]int{}
	for j, col := range cols {
		at[col.name] = j
	}
	// Added rows are undone by their primary key, which the INSERT
	// returns, or else by the match key.
	undoKey := t.key
	if len(undoKey) == 0 {
		undoKey = check.Match
	}
	ins, _ := t.insertRows(cols, in.Rows, todo[:1], false)
	res.Statement = strings.TrimSpace(strings.TrimPrefix(strings.Split(ins, ";\nSET @rida_err")[0], "SET NOCOUNT ON;\nDECLARE @rida_err int;\n"))
	if len(sets) > 0 && in.OnMatch == driver.ImportUpdate && len(check.Existing) > 0 {
		upd, _ := t.updateRow(cols, sets, check.Match, in.Rows[todo[0]])
		res.Statement += "; " + upd
	}

	var added, olds [][]*string
	var pAdded, pUpdated, pConflicts []int
	var pKeys, pOlds [][]*string
	committed := 0
	inTx := false
	fail := func(err error) (driver.ImportResult, error) {
		if inTx {
			_ = c.exec(context.WithoutCancel(ctx), "IF @@TRANCOUNT > 0 ROLLBACK TRANSACTION")
		}
		if number(err) == 1222 {
			err = driver.ErrTableBusy
		}
		res.Failed, res.FailedRows = err, todo[committed:]
		res.Undo = importUndo(t, undoKey, check.Match, sets, added, olds)
		return res, err
	}
	// keysOf turns the keys an INSERT returned, or the rows' own match
	// values, into undo keys.
	keysOf := func(rows []int, got []map[string]string) {
		if len(t.key) > 0 {
			for _, k := range got {
				key := make([]*string, len(undoKey))
				for j, name := range undoKey {
					if v, ok := k[name]; ok {
						key[j] = &v
					}
				}
				pKeys = append(pKeys, key)
			}
			return
		}
		for _, i := range rows {
			key := make([]*string, len(undoKey))
			for j, name := range undoKey {
				key[j] = in.Rows[i][at[name]]
			}
			pKeys = append(pKeys, key)
		}
	}
	duplicate := func(err error) bool { n := number(err); return n == 2627 || n == 2601 }
	size := batchSize(len(cols))
	for start := 0; start < len(todo); start += size {
		batch := todo[start:min(start+size, len(todo))]
		if !inTx {
			if err := c.exec(ctx, "BEGIN TRANSACTION"); err != nil {
				return fail(err)
			}
			inTx = true
		}
		var inserts, updates []int
		for _, i := range batch {
			if _, exists := check.Existing[i]; exists {
				updates = append(updates, i)
			} else {
				inserts = append(inserts, i)
			}
		}
		if len(inserts) > 0 {
			if err := c.exec(ctx, "SAVE TRANSACTION "+importSavepoint); err != nil {
				return fail(err)
			}
			var got []map[string]string
			q, args := t.insertRows(cols, in.Rows, inserts, true)
			err := c.runImport(ctx, t, q, args, &got)
			switch {
			case err == nil:
				pAdded = append(pAdded, inserts...)
				keysOf(inserts, got)
			case duplicate(err) && c.state(ctx) == 1:
				// A matching row came in since the check: find which, a
				// row at a time.
				if err := c.exec(ctx, "ROLLBACK TRANSACTION "+importSavepoint); err != nil {
					return fail(err)
				}
				for _, i := range inserts {
					if err := c.exec(ctx, "SAVE TRANSACTION "+importSavepoint); err != nil {
						return fail(err)
					}
					got = nil
					q, args := t.insertRows(cols, in.Rows, []int{i}, true)
					err := c.runImport(ctx, t, q, args, &got)
					if duplicate(err) && c.state(ctx) == 1 {
						pConflicts = append(pConflicts, i)
						if err := c.exec(ctx, "ROLLBACK TRANSACTION "+importSavepoint); err != nil {
							return fail(err)
						}
						continue
					}
					if err != nil {
						return fail(err)
					}
					pAdded = append(pAdded, i)
					keysOf([]int{i}, got)
				}
			default:
				return fail(err)
			}
		}
		for _, i := range updates {
			row := in.Rows[i]
			var wargs []any
			where := t.matchWhere(check.Match, func(k string) *string { return row[at[k]] }, &wargs)
			old, err := c.readRow(ctx, t, where, wargs, true)
			if err != nil {
				return fail(err)
			}
			if old == nil {
				pConflicts = append(pConflicts, i)
				continue
			}
			q, args := t.updateRow(cols, sets, check.Match, row)
			if err := c.exec(ctx, q, args...); err != nil {
				return fail(err)
			}
			pUpdated = append(pUpdated, i)
			var o []*string
			for _, k := range check.Match {
				o = append(o, row[at[k]])
			}
			for _, col := range sets {
				o = append(o, old[col.name])
			}
			pOlds = append(pOlds, o)
		}
		if !opts.OneTransaction || start+size >= len(todo) {
			if err := c.exec(ctx, "COMMIT TRANSACTION"); err != nil {
				inTx = false
				return fail(err)
			}
			inTx = false
			committed = start + len(batch)
			res.Added, res.Updated = append(res.Added, pAdded...), append(res.Updated, pUpdated...)
			res.Conflicts = append(res.Conflicts, pConflicts...)
			added, olds = append(added, pKeys...), append(olds, pOlds...)
			pAdded, pUpdated, pConflicts, pKeys, pOlds = nil, nil, nil, nil, nil
		}
	}
	res.Undo = importUndo(t, undoKey, check.Match, sets, added, olds)
	return res, nil
}

// importUndo deletes the added rows, a few hundred per statement, and
// puts the updated ones back as they were.
func importUndo(t *rowTable, key, match []string, sets []column, added, olds [][]*string) []string {
	out := []string{}
	if len(key) == 0 {
		return out
	}
	q := dialect{}.QuoteIdent
	for _, old := range olds {
		var set, where []string
		for j, col := range sets {
			set = append(set, q(col.name)+" = "+literal(old[len(match)+j], col))
		}
		for j, k := range match {
			where = append(where, q(k)+" = "+literal(old[j], t.col(k)))
		}
		out = append(out, "UPDATE "+t.name+" SET "+strings.Join(set, ", ")+" WHERE "+strings.Join(where, " AND ")+";")
	}
	for at := 0; at < len(added); at += 500 {
		var ors []string
		for _, k := range added[at:min(at+500, len(added))] {
			var parts []string
			for j, name := range key {
				parts = append(parts, q(name)+" = "+literal(k[j], t.col(name)))
			}
			ors = append(ors, "("+strings.Join(parts, " AND ")+")")
		}
		if len(key) == 1 {
			var vals []string
			for _, k := range added[at:min(at+500, len(added))] {
				vals = append(vals, literal(k[0], t.col(key[0])))
			}
			out = append(out, "DELETE FROM "+t.name+" WHERE "+q(key[0])+" IN (\n  "+strings.Join(vals, ",\n  ")+"\n);")
			continue
		}
		out = append(out, "DELETE FROM "+t.name+" WHERE\n  "+strings.Join(ors, "\n  OR ")+";")
	}
	return out
}

var _ driver.ImportConn = (*msConn)(nil)
