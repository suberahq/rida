package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// system are the server's own databases, left out of every list.
const system = "'system', 'INFORMATION_SCHEMA', 'information_schema'"

// str is a cell's text, "" for NULL.
func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// num is a cell as a number, -1 for NULL or text.
func num(p *string) int64 {
	if p == nil {
		return -1
	}
	n, err := strconv.ParseInt(*p, 10, 64)
	if err != nil {
		return -1
	}
	return n
}

// kindOf is the kind of object a table engine makes.
func kindOf(engine string) driver.ObjectKind {
	switch engine {
	case "View", "LiveView", "WindowView":
		return driver.KindView
	case "MaterializedView":
		return driver.KindMaterializedView
	}
	return driver.KindTable
}

// Objects lists the tables and views of every database the user can see,
// and the user-defined functions, in the connection's database.
func (c *chConn) Objects(ctx context.Context) ([]driver.Object, error) {
	rows, err := c.all(ctx, `SELECT database, name, engine, total_rows FROM system.tables
		WHERE database NOT IN (`+system+`) AND NOT is_temporary ORDER BY database, name`)
	if err != nil {
		return nil, err
	}
	var out []driver.Object
	for _, r := range rows {
		o := driver.Object{Schema: str(r[0]), Name: str(r[1]), Kind: kindOf(str(r[2])), RowEstimate: -1, Ref: str(r[0]) + "." + str(r[1])}
		if o.Kind == driver.KindTable {
			o.RowEstimate = num(r[3])
		}
		out = append(out, o)
	}
	funcs, err := c.functions(ctx)
	if err != nil {
		return nil, err
	}
	for _, f := range funcs {
		out = append(out, driver.Object{Schema: c.database, Name: f.name, Kind: driver.KindFunction, RowEstimate: -1,
			Language: "sql", Signature: strings.Join(f.args, ", "), Ref: "function:" + f.name})
	}
	slices.SortFunc(out, func(a, b driver.Object) int {
		if a.Schema != b.Schema {
			return strings.Compare(a.Schema, b.Schema)
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

// function is a user-defined function: a lambda with a name.
type function struct {
	name, source string
	args         []string
}

// lambda finds a function's arguments: "AS (a, b) ->", or "AS a ->" for
// one, as the server writes it back.
var lambda = regexp.MustCompile(`(?is)\bAS\s*(?:\(([^)]*)\)|([A-Za-z_][A-Za-z0-9_]*))\s*->`)

// functions are the user's SQL functions.
func (c *chConn) functions(ctx context.Context) ([]function, error) {
	rows, err := c.all(ctx, "SELECT name, create_query FROM system.functions WHERE origin = 'SQLUserDefined' ORDER BY name")
	if err != nil {
		return nil, err
	}
	var out []function
	for _, r := range rows {
		f := function{name: str(r[0]), source: str(r[1])}
		if m := lambda.FindStringSubmatch(f.source); m != nil {
			for _, a := range strings.Split(m[1]+m[2], ",") {
				if a = strings.TrimSpace(a); a != "" {
					f.args = append(f.args, a)
				}
			}
		}
		out = append(out, f)
	}
	return out, nil
}

func (c *chConn) function(ctx context.Context, name string) (function, error) {
	funcs, err := c.functions(ctx)
	if err != nil {
		return function{}, err
	}
	for _, f := range funcs {
		if f.name == name {
			return f, nil
		}
	}
	return function{}, fmt.Errorf("there is no function %s", name)
}

// Definition is a function's CREATE statement.
func (c *chConn) Definition(ctx context.Context, o driver.Object) (string, error) {
	if o.Kind != driver.KindFunction {
		return "", driver.ErrNoDefinition
	}
	f, err := c.function(ctx, o.Name)
	if err != nil {
		return "", err
	}
	return f.source, nil
}

// column is a column as system.columns describes it.
type column struct {
	name, typ, defaultKind, defaultExpr, comment string
	primary, sorting                             bool
}

func (c *chConn) columns(ctx context.Context, schema, table string) ([]column, error) {
	rows, err := c.all(ctx, `SELECT name, type, default_kind, default_expression, comment, is_in_primary_key, is_in_sorting_key
		FROM system.columns WHERE database = ? AND table = ? ORDER BY position`, schema, table)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, driver.ErrNoColumns
	}
	out := make([]column, len(rows))
	for i, r := range rows {
		out[i] = column{name: str(r[0]), typ: str(r[1]), defaultKind: str(r[2]), defaultExpr: str(r[3]), comment: str(r[4]),
			primary: str(r[5]) == "1", sorting: str(r[6]) == "1"}
	}
	return out, nil
}

// nullable reports whether a column type takes NULL.
func nullable(typ string) bool { return strings.Contains(typ, "Nullable(") }

// Columns describes a table's or view's columns in order. ClickHouse has
// no foreign keys.
func (c *chConn) Columns(ctx context.Context, o driver.Object) ([]driver.TableColumn, error) {
	cols, err := c.columns(ctx, o.Schema, o.Name)
	if err != nil {
		return nil, err
	}
	out := make([]driver.TableColumn, len(cols))
	for i, col := range cols {
		out[i] = driver.TableColumn{Name: col.name, Type: col.typ, NotNull: !nullable(col.typ), PrimaryKey: col.primary}
	}
	return out, nil
}

// References is empty: ClickHouse has no foreign keys.
func (c *chConn) References(context.Context, driver.Object) ([]driver.Reference, error) {
	return []driver.Reference{}, nil
}

// table is a table as system.tables describes it.
type table struct {
	name, engine, sortingKey, primaryKey, ddl, asSelect string
	rows, bytes                                         int64
	dependents                                          []string
}

// tables are the tables and views of schema, or one of them.
func (c *chConn) tables(ctx context.Context, schema, name string) ([]table, error) {
	q := `SELECT name, engine, sorting_key, primary_key, %s, as_select, total_rows, total_bytes,
			arrayStringConcat(arrayMap((d, t) -> concat(d, '.', t), dependencies_database, dependencies_table), '\n')
		FROM system.tables WHERE database = ?`
	args := []any{schema}
	if name != "" {
		q += " AND name = ?"
		args = append(args, name)
	}
	q += " ORDER BY name"
	rows, err := c.all(ctx, fmt.Sprintf(q, "formatQuery(create_table_query)"), args...)
	if err != nil {
		// formatQuery came in ClickHouse 24; the statement is one line
		// before.
		rows, err = c.all(ctx, fmt.Sprintf(q, "create_table_query"), args...)
	}
	if err != nil {
		return nil, err
	}
	out := make([]table, len(rows))
	for i, r := range rows {
		out[i] = table{name: str(r[0]), engine: str(r[1]), sortingKey: str(r[2]), primaryKey: str(r[3]), ddl: str(r[4]),
			asSelect: str(r[5]), rows: num(r[6]), bytes: num(r[7])}
		if d := str(r[8]); d != "" {
			out[i].dependents = strings.Split(d, "\n")
		}
	}
	return out, nil
}

// keyColumns splits a key expression, such as "customer_id, at", into its
// parts.
func keyColumns(key string) []string {
	var out []string
	depth, start := 0, 0
	for i, ch := range key {
		switch ch {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(key[start:i]))
				start = i + 1
			}
		}
	}
	if s := strings.TrimSpace(key[start:]); s != "" {
		out = append(out, s)
	}
	return out
}

// skipIndex is a data-skipping index.
type skipIndex struct {
	name, typ, expr string
	granularity     int64
	bytes           int64
}

func (c *chConn) skipIndexes(ctx context.Context, schema, name string) (map[string][]skipIndex, error) {
	q := `SELECT table, name, type_full, expr, granularity, data_compressed_bytes FROM system.data_skipping_indices WHERE database = ?`
	args := []any{schema}
	if name != "" {
		q += " AND table = ?"
		args = append(args, name)
	}
	out := map[string][]skipIndex{}
	rows, err := c.all(ctx, q+" ORDER BY table, name", args...)
	var se *Error
	if errors.As(err, &se) {
		// A user may read a table without being allowed this list, or
		// the server may be too old for it: the indexes are left out.
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		t := str(r[0])
		out[t] = append(out[t], skipIndex{name: str(r[1]), typ: str(r[2]), expr: str(r[3]), granularity: num(r[4]), bytes: num(r[5])})
	}
	return out, nil
}

// Schema describes every table of a database: columns, the sorting key
// and data-skipping indexes, sizes and the statement that makes it.
func (c *chConn) Schema(ctx context.Context, schema string) (driver.SchemaInfo, error) {
	info := driver.SchemaInfo{Name: schema, ForeignKeys: []driver.ForeignKey{}}
	tables, err := c.tables(ctx, schema, "")
	if err != nil {
		return info, err
	}
	idx, err := c.skipIndexes(ctx, schema, "")
	if err != nil {
		return info, err
	}
	for _, t := range tables {
		if kindOf(t.engine) != driver.KindTable {
			continue
		}
		cols, err := c.Columns(ctx, driver.Object{Schema: schema, Name: t.name})
		if err != nil && !errors.Is(err, driver.ErrNoColumns) {
			return info, err
		}
		ti := driver.TableInfo{
			Object:  driver.Object{Schema: schema, Name: t.name, Kind: driver.KindTable, RowEstimate: t.rows, Ref: schema + "." + t.name},
			Columns: cols,
			DDL:     t.ddl + ";",
		}
		ti.Stats.LiveRows = max(t.rows, 0)
		ti.Size.TotalBytes, ti.Size.DataBytes = max(t.bytes, 0), max(t.bytes, 0)
		if t.primaryKey != "" {
			ti.Indexes = append(ti.Indexes, driver.IndexInfo{Name: "primary key", Columns: keyColumns(t.primaryKey), Primary: true, Scans: -1})
		}
		for _, i := range idx[t.name] {
			ti.Indexes = append(ti.Indexes, driver.IndexInfo{Name: i.name, Columns: []string{i.expr}, SizeBytes: max(i.bytes, 0), Scans: -1})
		}
		info.Tables = append(info.Tables, ti)
	}
	return info, nil
}

// CountRows counts each select's rows up to max+1, each with a short time
// limit; a count that runs out or fails is -1.
func (c *chConn) CountRows(ctx context.Context, sels []driver.Select, max int64) ([]int64, error) {
	out := make([]int64, len(sels))
	settings := url.Values{"max_execution_time": {strconv.Itoa(int(countTimeout / time.Second))}}
	for i, sel := range sels {
		sel.OrderBy, sel.Sort, sel.Columns = nil, nil, nil
		sel.Limit = int(max) + 1
		inner, args, err := dialect{}.SelectRows(sel)
		if err != nil {
			return nil, err
		}
		cctx, cancel := context.WithTimeout(ctx, countTimeout+time.Second)
		rows, err := c.allWith(cctx, "SELECT count() FROM ("+inner+")", settings, args...)
		cancel()
		out[i] = -1
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if c.IsClosed() {
				return nil, err
			}
			continue
		}
		if len(rows) == 1 {
			out[i] = num(rows[0][0])
		}
	}
	return out, nil
}

// enumValues are the names of an Enum8 or Enum16 type.
var enumValue = regexp.MustCompile(`'((?:[^'\\]|\\.)*)'\s*=\s*-?\d+`)

func enumValues(typ string) []string {
	t := strings.TrimPrefix(strings.TrimPrefix(typ, "Nullable("), "LowCardinality(")
	if !strings.HasPrefix(t, "Enum8(") && !strings.HasPrefix(t, "Enum16(") {
		return nil
	}
	var out []string
	for _, m := range enumValue.FindAllStringSubmatch(t, -1) {
		out = append(out, string(unescape([]byte(m[1]))))
	}
	return out
}

// reads reports whether a view's SELECT reads the table schema.name. The
// server writes the tables a view reads with their database.
func reads(sel, schema, name string) bool {
	q := func(s string) string { return "`?" + regexp.QuoteMeta(s) + "`?" }
	return regexp.MustCompile("(?i)(^|[^A-Za-z0-9_.`])" + q(schema) + `\.` + q(name) + "($|[^A-Za-z0-9_])").MatchString(sel)
}

// mentions reports whether a SELECT names name, alone or after schema.
func mentions(sel, schema, name string) bool {
	re := regexp.MustCompile("(?i)(^|[^A-Za-z0-9_.`])(`?" + regexp.QuoteMeta(schema) + "`?\\.)?`?" + regexp.QuoteMeta(name) + "`?($|[^A-Za-z0-9_])")
	return re.MatchString(sel)
}

// Structure describes a table for the structure page. Materialized views
// that read the table show as its triggers: each runs on every insert.
func (c *chConn) Structure(ctx context.Context, o driver.Object) (driver.TableStructure, error) {
	cols, err := c.columns(ctx, o.Schema, o.Name)
	if err != nil {
		return driver.TableStructure{}, err
	}
	ts, err := c.tables(ctx, o.Schema, o.Name)
	if err != nil {
		return driver.TableStructure{}, err
	}
	if len(ts) == 0 {
		return driver.TableStructure{}, fmt.Errorf("there is no table %s.%s", o.Schema, o.Name)
	}
	t := ts[0]
	idx, err := c.skipIndexes(ctx, o.Schema, o.Name)
	if err != nil {
		return driver.TableStructure{}, err
	}
	st := driver.TableStructure{RowEstimate: t.rows, Constraints: []driver.StructConstraint{}, Triggers: []driver.StructTrigger{}, Views: []string{}}

	// Views and materialized views that read the table.
	vrows, err := c.all(ctx, `SELECT database, name, engine, as_select FROM system.tables
		WHERE engine IN ('View', 'MaterializedView', 'LiveView', 'WindowView') AND database NOT IN (`+system+`) ORDER BY database, name`)
	if err != nil {
		return st, err
	}
	viewSQL := map[string]string{}
	for _, r := range vrows {
		vs, vn, engine, sel := str(r[0]), str(r[1]), str(r[2]), str(r[3])
		if !reads(sel, o.Schema, o.Name) || (vs == o.Schema && vn == o.Name) {
			continue
		}
		name := vn
		if vs != o.Schema {
			name = vs + "." + vn
		}
		st.Views = append(st.Views, name)
		viewSQL[name] = sel
		if engine == "MaterializedView" {
			st.Triggers = append(st.Triggers, driver.StructTrigger{Name: name, Enabled: true,
				Definition: "AFTER INSERT, as a materialized view: " + sel})
		}
	}

	for _, col := range cols {
		sc := driver.StructColumn{Name: col.name, Type: col.typ, NotNull: !nullable(col.typ), Views: []string{}, Choices: enumValues(col.typ)}
		switch col.defaultKind {
		case "DEFAULT":
			sc.Default = col.defaultExpr
		case "MATERIALIZED", "ALIAS", "EPHEMERAL":
			sc.Generated = strings.ToLower(col.defaultKind) + " " + col.defaultExpr
		}
		if col.primary {
			sc.Keys = append(sc.Keys, "pk")
		} else if col.sorting {
			sc.Keys = append(sc.Keys, "order by")
		}
		for _, v := range st.Views {
			if mentions(viewSQL[v], "", col.name) {
				sc.Views = append(sc.Views, v)
			}
		}
		st.Columns = append(st.Columns, sc)
	}

	if t.sortingKey != "" {
		def := "ORDER BY (" + t.sortingKey + ")"
		if t.primaryKey != "" && t.primaryKey != t.sortingKey {
			def += ", PRIMARY KEY (" + t.primaryKey + ")"
		}
		st.Indexes = append(st.Indexes, driver.StructIndex{Name: "primary key", Definition: def, Primary: true, Valid: true})
	}
	for _, i := range idx[o.Name] {
		st.Indexes = append(st.Indexes, driver.StructIndex{Name: i.name, Valid: true, SizeBytes: max(i.bytes, 0),
			Definition: fmt.Sprintf("%s TYPE %s GRANULARITY %d", i.expr, i.typ, i.granularity)})
	}
	// Constraints are only in the statement that made the table, one to a
	// line once formatted.
	for _, line := range strings.Split(t.ddl, "\n") {
		line = strings.TrimSuffix(strings.TrimSpace(line), ",")
		f := strings.Fields(line)
		if len(f) >= 4 && strings.EqualFold(f[0], "CONSTRAINT") {
			kind := strings.ToLower(f[2])
			st.Constraints = append(st.Constraints, driver.StructConstraint{Name: strings.Trim(f[1], "`"), Kind: kind,
				Definition: strings.Join(f[2:], " "), Validated: kind == "check"})
		}
	}
	return st, nil
}

// Changing structure and rows is not built for ClickHouse; the
// capabilities say so, and these refuse.

func (c *chConn) PlanStructure(context.Context, driver.Object, []driver.ColumnChange) (driver.StructurePlan, error) {
	return driver.StructurePlan{}, errors.ErrUnsupported
}

func (c *chConn) ApplyStructure(context.Context, driver.Object, []driver.ColumnChange, time.Duration) (driver.StructurePlan, error) {
	return driver.StructurePlan{}, errors.ErrUnsupported
}

func (c *chConn) CheckRows(context.Context, driver.Object, []driver.RowChange) (driver.RowsPlan, error) {
	return driver.RowsPlan{}, errors.ErrUnsupported
}

func (c *chConn) ApplyRows(context.Context, driver.Object, []driver.RowChange, time.Duration) (driver.RowsResult, error) {
	return driver.RowsResult{}, errors.ErrUnsupported
}
