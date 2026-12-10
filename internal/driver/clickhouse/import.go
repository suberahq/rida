package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/suberahq/rida/internal/driver"
)

// importBatch is how many rows one INSERT writes. ClickHouse writes an
// INSERT of up to a million rows as one block, all or nothing.
const importBatch = 5000

// checkTable is the temporary copy of the table rows are tried in.
const checkTable = "rida_import_check"

// noUndo says why an import cannot be undone by a script.
const noUndo = "ClickHouse cannot tell the imported rows from the rest, so there is no undo script. " +
	"Each batch is written as one block: a batch that fails writes nothing, and the batches before it stay."

// importTarget is a table rows can be written to, with its columns.
type importTarget struct {
	name  string // database.table, quoted
	cols  []column
	index map[string]int
	views []string // materialized views that receive the rows
}

func (c *chConn) importTarget(ctx context.Context, o driver.Object) (*importTarget, error) {
	rows, err := c.all(ctx, `SELECT engine, arrayZip(dependencies_database, dependencies_table) FROM system.tables
		WHERE database = ? AND name = ? AND NOT is_temporary`, o.Schema, o.Name)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, driver.ErrNoColumns
	}
	switch engine := str(rows[0][0]); {
	case o.Schema == "system" || o.Schema == "INFORMATION_SCHEMA" || o.Schema == "information_schema":
		return nil, errors.New("system tables cannot be imported into")
	case engine == "View" || engine == "Dictionary" || engine == "LiveView" || engine == "WindowView":
		return nil, fmt.Errorf("a %s cannot be imported into; import into the table it reads", engine)
	}
	cols, err := c.columns(ctx, o.Schema, o.Name)
	if err != nil {
		return nil, err
	}
	t := &importTarget{name: dialect{}.QuoteIdent(o.Schema) + "." + dialect{}.QuoteIdent(o.Name), cols: cols, index: map[string]int{}}
	for i, col := range cols {
		t.index[col.name] = i
	}
	for _, m := range dependency.FindAllStringSubmatch(str(rows[0][1]), -1) {
		t.views = append(t.views, fmt.Sprintf("%s.%s (materialized view)", unquoteTuple(m[1]), unquoteTuple(m[2])))
	}
	return t, nil
}

// dependency reads one ('database','table') pair of arrayZip's answer.
var dependency = regexp.MustCompile(`\('((?:[^'\\]|\\.)*)','((?:[^'\\]|\\.)*)'\)`)

func unquoteTuple(s string) string {
	return strings.NewReplacer(`\'`, `'`, `\\`, `\`).Replace(s)
}

// computed reports whether ClickHouse works out a column itself.
func (col column) computed() bool {
	return col.defaultKind == "MATERIALIZED" || col.defaultKind == "ALIAS"
}

// importColumns are the table's columns being imported, in order.
func (t *importTarget) importColumns(in driver.ImportRows) ([]column, error) {
	var cols []column
	seen := map[string]bool{}
	for _, name := range in.Columns {
		at, ok := t.index[name]
		switch {
		case !ok:
			return nil, fmt.Errorf("the table has no column %s", name)
		case t.cols[at].computed():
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

// CheckImport checks the rows' values with the server's own conversions,
// then writes them into a temporary copy of the table, which keeps its
// constraints and defaults, and drops it.
func (c *chConn) CheckImport(ctx context.Context, o driver.Object, in driver.ImportRows) (driver.ImportCheck, error) {
	t, err := c.importTarget(ctx, o)
	if err != nil {
		return driver.ImportCheck{}, err
	}
	p, _, err := c.checkImport(ctx, t, in)
	return p, err
}

func (c *chConn) checkImport(ctx context.Context, t *importTarget, in driver.ImportRows) (driver.ImportCheck, map[int]bool, error) {
	p := driver.ImportCheck{Problems: []driver.RowProblem{}, Missing: []string{}, Match: []string{}, Duplicates: map[int]int{},
		Existing: map[int]string{}, Triggers: []string{}, Preview: [][]*string{}, NoUndo: noUndo}
	cols, err := t.importColumns(in)
	if err != nil {
		return p, nil, err
	}
	p.Triggers = append(p.Triggers, t.views...)
	// Every column has a default in ClickHouse, so none is missing; a
	// NULL in a column that cannot hold one would be stored as the
	// default without a word, so it is a problem.
	bad := map[int]bool{}
	for i, r := range in.Rows {
		for j, col := range cols {
			if r[j] == nil && !nullable(col.typ) {
				p.Problems = append(p.Problems, driver.RowProblem{Change: i, Column: col.name, Message: col.name + " cannot be NULL."})
				bad[i] = true
			}
		}
	}
	if err := c.importBadValues(ctx, cols, in.Rows, bad, &p); err != nil {
		return p, nil, err
	}
	var good []int
	for i := range in.Rows {
		if !bad[i] {
			good = append(good, i)
		}
	}
	// The rest the server finds itself: constraints, and values of
	// types the conversions do not cover, such as arrays and enums.
	if err := c.exec(ctx, "DROP TEMPORARY TABLE IF EXISTS "+checkTable); err != nil {
		return p, nil, err
	}
	if err := c.exec(ctx, "CREATE TEMPORARY TABLE "+checkTable+" AS "+t.name); err != nil {
		return p, nil, err
	}
	defer func() { _ = c.exec(context.WithoutCancel(ctx), "DROP TEMPORARY TABLE IF EXISTS "+checkTable) }()
	// A batch that fails wrote nothing: its halves are tried, down to
	// the rows at fault.
	var try func(batch []int) error
	try = func(batch []int) error {
		err := c.insertRows(ctx, checkTable, cols, in.Rows, batch)
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case err == nil:
			return nil
		case codeOf(err) == 0:
			return err
		case len(batch) == 1:
			col, msg := importError(err, cols)
			p.Problems = append(p.Problems, driver.RowProblem{Change: batch[0], Column: col, Message: msg})
			bad[batch[0]] = true
			return nil
		}
		half := len(batch) / 2
		if err := try(batch[:half]); err != nil {
			return err
		}
		return try(batch[half:])
	}
	for at := 0; at < len(good); at += importBatch {
		if err := try(good[at:min(at+importBatch, len(good))]); err != nil {
			return p, nil, err
		}
	}
	sort.SliceStable(p.Problems, func(a, b int) bool { return p.Problems[a].Change < p.Problems[b].Change })
	names := make([]string, len(cols))
	for j, col := range cols {
		names[j] = dialect{}.QuoteIdent(col.name)
	}
	if rows, err := c.all(ctx, "SELECT "+strings.Join(names, ", ")+" FROM "+checkTable+" LIMIT 5"); err == nil {
		p.Preview = append(p.Preview, rows...)
	}
	return p, bad, nil
}

// castable is the type accurateCastOrNull can try a value against, or ""
// for types it cannot: strings take anything, and arrays, maps, tuples
// and enums are left to the trial insert.
func castable(typ string) string {
	t := typ
	for _, wrap := range []string{"Nullable(", "LowCardinality("} {
		if strings.HasPrefix(t, wrap) && strings.HasSuffix(t, ")") {
			t = t[len(wrap) : len(t)-1]
		}
	}
	for _, p := range []string{"Int", "UInt", "Float", "BFloat", "Decimal", "Date", "UUID", "IPv4", "IPv6", "Bool"} {
		if strings.HasPrefix(t, p) {
			return t
		}
	}
	return ""
}

// importBadValues finds values that do not convert to their columns'
// types, many rows to a query.
func (c *chConn) importBadValues(ctx context.Context, cols []column, rows [][]*string, bad map[int]bool, p *driver.ImportCheck) error {
	var conv []int
	for j, col := range cols {
		if castable(col.typ) != "" {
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
	const size = 1000
	for at := 0; at < len(todo); at += size {
		batch := todo[at:min(at+size, len(todo))]
		var tuples, flags, anyBad []string
		structure := []string{"n UInt32"}
		for k := range conv {
			structure = append(structure, fmt.Sprintf("c%d Nullable(String)", k+1))
		}
		for b, i := range batch {
			cells := []string{fmt.Sprint(b)}
			for _, j := range conv {
				lit, _ := literal(rows[i][j])
				cells = append(cells, lit)
			}
			tuples = append(tuples, "("+strings.Join(cells, ", ")+")")
		}
		for k, j := range conv {
			x := fmt.Sprintf("c%d", k+1)
			test := fmt.Sprintf("%s IS NOT NULL AND accurateCastOrNull(%s, %s) IS NULL", x, x, quote(castable(cols[j].typ)))
			flags = append(flags, "toUInt8("+test+")")
			anyBad = append(anyBad, "("+test+")")
		}
		q := "SELECT n, " + strings.Join(flags, ", ") + " FROM values(" + quote(strings.Join(structure, ", ")) + ", " +
			strings.Join(tuples, ", ") + ") WHERE " + strings.Join(anyBad, " OR ")
		found, err := c.all(ctx, q)
		if err != nil {
			return err
		}
		for _, row := range found {
			var n int
			if _, err := fmt.Sscan(str(row[0]), &n); err != nil || n < 0 || n >= len(batch) {
				continue
			}
			i := batch[n]
			for k, j := range conv {
				if str(row[k+1]) != "1" {
					continue
				}
				col := cols[j]
				msg := "Not a valid value for " + col.name + " (" + col.typ + ")."
				if numberText.MatchString(*rows[i][j]) && !strings.Contains(castable(col.typ), "Date") {
					msg = "Out of range for " + col.name + " (" + col.typ + ")."
				}
				p.Problems = append(p.Problems, driver.RowProblem{Change: i, Column: col.name, Message: msg})
				bad[i] = true
			}
		}
	}
	return nil
}

var numberText = regexp.MustCompile(`^-?(\d+\.?\d*|\.\d+)([eE][-+]?\d+)?$`)

// insertRows writes rows as tab-separated text, which ClickHouse reads by
// each column's type, as a file would be.
func (c *chConn) insertRows(ctx context.Context, table string, cols []column, rows [][]*string, which []int) error {
	names := make([]string, len(cols))
	for j, col := range cols {
		names[j] = dialect{}.QuoteIdent(col.name)
	}
	var b strings.Builder
	b.WriteString("INSERT INTO " + table + " (" + strings.Join(names, ", ") + ") FORMAT TabSeparated\n")
	for _, i := range which {
		for j, v := range rows[i] {
			if j > 0 {
				b.WriteByte('\t')
			}
			if v == nil {
				b.WriteString(`\N`)
				continue
			}
			b.WriteString(tsvEscape.Replace(*v))
		}
		b.WriteByte('\n')
	}
	settings := url.Values{
		// NULL is checked before, so one that gets here is an error, not
		// the default.
		"input_format_null_as_default":  {"0"},
		"input_format_parallel_parsing": {"0"},
		// The INSERT returns once the rows are written, not queued.
		"async_insert":                    {"0"},
		"wait_for_async_insert":           {"1"},
		"input_format_allow_errors_num":   {"0"},
		"input_format_allow_errors_ratio": {"0"},
	}
	resp, err := c.post(ctx, request{query: b.String(), id: newID(), settings: settings, session: true})
	if err != nil {
		return c.fail(err)
	}
	_, err = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return err
}

// exec runs a statement in the session that returns no rows.
func (c *chConn) exec(ctx context.Context, query string) error {
	st, err := c.query(ctx, query, nil, false)
	if err != nil {
		return err
	}
	for st.Next() {
	}
	err = st.Err()
	st.Close()
	return err
}

var tsvEscape = strings.NewReplacer(`\`, `\\`, "\t", `\t`, "\n", `\n`, "\r", `\r`)

var (
	errorColumn      = regexp.MustCompile(`(?m)^Column \d+,\s+name: (.+?),\s+type: (.+?),.*$`)
	constraintBroken = regexp.MustCompile("^Constraint `([^`]+)` .* is violated at row \\d+\\. Expression: \\((.*)\\)\\. Column values: ([^ ]+) =")
)

// importError says in words why the server refused a row.
func importError(err error, cols []column) (col, msg string) {
	var e *Error
	if !errors.As(err, &e) {
		return "", err.Error()
	}
	if m := constraintBroken.FindStringSubmatch(e.Message); m != nil {
		return m[3], fmt.Sprintf("Breaks the check %s: %s.", m[1], m[2])
	}
	text := e.Message
	// The column the server stopped at is the last one it describes
	// before the error.
	if at := strings.Index(text, "ERROR"); at >= 0 {
		if ms := errorColumn.FindAllStringSubmatch(text[:at], -1); len(ms) > 0 {
			m := ms[len(ms)-1]
			return m[1], "Not a valid value for " + m[1] + " (" + m[2] + ")."
		}
	}
	for _, c := range cols {
		if strings.Contains(text, "column "+c.name) || strings.Contains(text, "`"+c.name+"`") {
			col = c.name
			break
		}
	}
	if i := strings.Index(text, ": While executing"); i > 0 {
		text = text[:i]
	}
	if i := strings.Index(text, ": (at row"); i > 0 {
		text = text[:i]
	}
	return col, strings.TrimSpace(text) + "."
}

func (c *chConn) ApplyImport(ctx context.Context, o driver.Object, in driver.ImportRows, opts driver.ImportOptions) (driver.ImportResult, error) {
	res := driver.ImportResult{Undo: []string{}}
	t, err := c.importTarget(ctx, o)
	if err != nil {
		return res, err
	}
	check, bad, err := c.checkImport(ctx, t, in)
	res.Check = check
	if err != nil {
		return res, err
	}
	cols, _ := t.importColumns(in)
	var todo []int
	for i := range in.Rows {
		if !bad[i] {
			todo = append(todo, i)
		}
	}
	if len(todo) == 0 {
		return res, driver.ErrImportNothing
	}
	names := make([]string, len(cols))
	for j, col := range cols {
		names[j] = dialect{}.QuoteIdent(col.name)
	}
	res.Statement = "INSERT INTO " + t.name + " (" + strings.Join(names, ", ") + ") FORMAT TabSeparated"
	for at := 0; at < len(todo); at += importBatch {
		batch := todo[at:min(at+importBatch, len(todo))]
		if err := c.insertRows(ctx, t.name, cols, in.Rows, batch); err != nil {
			if ctx.Err() != nil {
				err = ctx.Err()
			}
			res.Failed, res.FailedRows = err, todo[at:]
			return res, err
		}
		res.Added = append(res.Added, batch...)
	}
	return res, nil
}

var _ driver.ImportConn = (*chConn)(nil)
