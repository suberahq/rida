package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// system are the server's own databases, left out of every list.
const system = "'mysql', 'information_schema', 'performance_schema', 'sys'"

// Objects lists the tables, views, functions and procedures of every
// database the user can see.
func (c *mysqlConn) Objects(ctx context.Context) ([]driver.Object, error) {
	rows, err := c.queryRows(ctx, `SELECT TABLE_SCHEMA, TABLE_NAME, TABLE_TYPE, TABLE_ROWS
		FROM information_schema.TABLES
		WHERE TABLE_SCHEMA NOT IN (`+system+`) AND TABLE_TYPE IN ('BASE TABLE', 'VIEW', 'SYSTEM VERSIONED')`)
	if err != nil {
		return nil, err
	}
	var out []driver.Object
	for rows.Next() {
		var schema, name, typ string
		var est sql.NullInt64
		if err := rows.Scan(&schema, &name, &typ, &est); err != nil {
			rows.Close()
			return nil, err
		}
		o := driver.Object{Schema: schema, Name: name, Kind: driver.KindTable, RowEstimate: -1, Ref: schema + "." + name}
		if typ == "VIEW" {
			o.Kind = driver.KindView
		} else if est.Valid {
			o.RowEstimate = est.Int64
		}
		out = append(out, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Routines, with their input types as the signature.
	sigs := map[string][]string{}
	prows, err := c.queryRows(ctx, `SELECT SPECIFIC_SCHEMA, SPECIFIC_NAME, DTD_IDENTIFIER FROM information_schema.PARAMETERS
		WHERE SPECIFIC_SCHEMA NOT IN (`+system+`) AND ORDINAL_POSITION > 0 AND PARAMETER_MODE IN ('IN', 'INOUT')
		ORDER BY SPECIFIC_SCHEMA, SPECIFIC_NAME, ORDINAL_POSITION`)
	if err == nil {
		for prows.Next() {
			var schema, name, typ string
			if prows.Scan(&schema, &name, &typ) == nil {
				sigs[schema+"."+name] = append(sigs[schema+"."+name], typ)
			}
		}
		prows.Close()
	}
	rrows, err := c.queryRows(ctx, `SELECT ROUTINE_SCHEMA, ROUTINE_NAME, ROUTINE_TYPE FROM information_schema.ROUTINES
		WHERE ROUTINE_SCHEMA NOT IN (`+system+`)`)
	if err != nil {
		return nil, err
	}
	for rrows.Next() {
		var schema, name, typ string
		if err := rrows.Scan(&schema, &name, &typ); err != nil {
			rrows.Close()
			return nil, err
		}
		o := driver.Object{Schema: schema, Name: name, Kind: driver.KindFunction, RowEstimate: -1, Language: "sql",
			Signature: strings.Join(sigs[schema+"."+name], ", "), Ref: schema + "." + name}
		if typ == "PROCEDURE" {
			o.Kind = driver.KindProcedure
		}
		out = append(out, o)
	}
	rrows.Close()
	if err := rrows.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b driver.Object) int {
		if a.Schema != b.Schema {
			return strings.Compare(a.Schema, b.Schema)
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

// Definition is a routine's CREATE statement.
func (c *mysqlConn) Definition(ctx context.Context, o driver.Object) (string, error) {
	if !o.Kind.IsRoutine() {
		return "", driver.ErrNoDefinition
	}
	kind := "FUNCTION"
	if o.Kind == driver.KindProcedure {
		kind = "PROCEDURE"
	}
	rows, err := c.queryRows(ctx, "SHOW CREATE "+kind+" "+dialect{}.table(o.Schema, o.Name))
	if err != nil {
		return "", err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return "", err
	}
	if !rows.Next() {
		return "", driver.ErrNoDefinition
	}
	vals := make([]sql.NullString, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return "", err
	}
	for i, col := range cols {
		if strings.HasPrefix(col, "Create ") {
			if !vals[i].Valid {
				return "", fmt.Errorf("you may not read the source of %s", o.Name)
			}
			return vals[i].String, nil
		}
	}
	return "", driver.ErrNoDefinition
}

// column is a column as information_schema describes it.
type column struct {
	name, typ, dataType string
	nullable            bool
	key                 string
	dflt                sql.NullString
	extra               string
	generation          string
}

func (c *mysqlConn) columns(ctx context.Context, schema, table string) ([]column, error) {
	rows, err := c.queryRows(ctx, `SELECT COLUMN_NAME, COLUMN_TYPE, DATA_TYPE, IS_NULLABLE, COLUMN_KEY, COLUMN_DEFAULT, EXTRA,
			COALESCE(GENERATION_EXPRESSION, '')
		FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? ORDER BY ORDINAL_POSITION`, schema, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []column
	for rows.Next() {
		var col column
		var nullable string
		if err := rows.Scan(&col.name, &col.typ, &col.dataType, &nullable, &col.key, &col.dflt, &col.extra, &col.generation); err != nil {
			return nil, err
		}
		col.nullable = nullable == "YES"
		out = append(out, col)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, driver.ErrNoColumns
	}
	return out, nil
}

// Columns describes a table's or view's columns in order.
func (c *mysqlConn) Columns(ctx context.Context, o driver.Object) ([]driver.TableColumn, error) {
	cols, err := c.columns(ctx, o.Schema, o.Name)
	if err != nil {
		return nil, err
	}
	fks, err := c.foreignKeys(ctx, o.Schema, o.Name)
	if err != nil {
		return nil, err
	}
	out := make([]driver.TableColumn, len(cols))
	for i, col := range cols {
		out[i] = driver.TableColumn{Name: col.name, Type: col.typ, NotNull: !col.nullable, PrimaryKey: col.key == "PRI"}
		for _, fk := range fks {
			if len(fk.Columns) == 1 && fk.Columns[0] == col.name && out[i].References == nil {
				out[i].References = &driver.ColumnRef{Schema: fk.RefSchema, Table: fk.RefTable, Column: fk.RefColumns[0]}
			}
		}
	}
	return out, nil
}

// foreignKeys are the keys on schema.table, or on every table of schema
// when table is empty, by table and name.
func (c *mysqlConn) foreignKeys(ctx context.Context, schema, table string) ([]driver.ForeignKey, error) {
	q := `SELECT TABLE_NAME, CONSTRAINT_NAME, COLUMN_NAME, REFERENCED_TABLE_SCHEMA, REFERENCED_TABLE_NAME, REFERENCED_COLUMN_NAME
		FROM information_schema.KEY_COLUMN_USAGE
		WHERE TABLE_SCHEMA = ? AND REFERENCED_TABLE_NAME IS NOT NULL`
	args := []any{schema}
	if table != "" {
		q += " AND TABLE_NAME = ?"
		args = append(args, table)
	}
	rows, err := c.queryRows(ctx, q+" ORDER BY TABLE_NAME, CONSTRAINT_NAME, ORDINAL_POSITION", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []driver.ForeignKey
	for rows.Next() {
		var t, name, col, rs, rt, rc string
		if err := rows.Scan(&t, &name, &col, &rs, &rt, &rc); err != nil {
			return nil, err
		}
		if n := len(out); n == 0 || out[n-1].Table != t || out[n-1].Name != name {
			out = append(out, driver.ForeignKey{Name: name, Table: t, RefSchema: rs, RefTable: rt})
		}
		fk := &out[len(out)-1]
		fk.Columns = append(fk.Columns, col)
		fk.RefColumns = append(fk.RefColumns, rc)
	}
	return out, rows.Err()
}

// References lists the foreign keys, in any database, pointing at o.
func (c *mysqlConn) References(ctx context.Context, o driver.Object) ([]driver.Reference, error) {
	rows, err := c.queryRows(ctx, `SELECT TABLE_SCHEMA, TABLE_NAME, CONSTRAINT_NAME, COLUMN_NAME, REFERENCED_COLUMN_NAME
		FROM information_schema.KEY_COLUMN_USAGE
		WHERE REFERENCED_TABLE_SCHEMA = ? AND REFERENCED_TABLE_NAME = ?
		ORDER BY TABLE_SCHEMA, TABLE_NAME, CONSTRAINT_NAME, ORDINAL_POSITION`, o.Schema, o.Name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []driver.Reference
	for rows.Next() {
		var s, t, name, col, rc string
		if err := rows.Scan(&s, &t, &name, &col, &rc); err != nil {
			return nil, err
		}
		if n := len(out); n == 0 || out[n-1].Schema != s || out[n-1].Table != t || out[n-1].Name != name {
			out = append(out, driver.Reference{Schema: s, Table: t, Name: name})
		}
		r := &out[len(out)-1]
		r.Columns = append(r.Columns, col)
		r.RefColumns = append(r.RefColumns, rc)
	}
	return out, rows.Err()
}

// index is an index as information_schema.STATISTICS lists it.
type index struct {
	name    string
	unique  bool
	columns []string
}

// indexes are the indexes of every table of schema, by table.
func (c *mysqlConn) indexes(ctx context.Context, schema, table string) (map[string][]index, error) {
	q := `SELECT TABLE_NAME, INDEX_NAME, NON_UNIQUE, COALESCE(COLUMN_NAME, CONCAT('(', EXPRESSION, ')'), '(expression)')
		FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = ?`
	args := []any{schema}
	if table != "" {
		q += " AND TABLE_NAME = ?"
		args = append(args, table)
	}
	rows, err := c.queryRows(ctx, q+" ORDER BY TABLE_NAME, INDEX_NAME = 'PRIMARY' DESC, INDEX_NAME, SEQ_IN_INDEX", args...)
	if err != nil && c.mariadb {
		// MariaDB has no EXPRESSION column.
		rows, err = c.queryRows(ctx, strings.Replace(q, "CONCAT('(', EXPRESSION, ')'), ", "", 1)+
			" ORDER BY TABLE_NAME, INDEX_NAME = 'PRIMARY' DESC, INDEX_NAME, SEQ_IN_INDEX", args...)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]index{}
	for rows.Next() {
		var t, name, col string
		var nonUnique int
		if err := rows.Scan(&t, &name, &nonUnique, &col); err != nil {
			return nil, err
		}
		list := out[t]
		if n := len(list); n == 0 || list[n-1].name != name {
			list = append(list, index{name: name, unique: nonUnique == 0})
		}
		list[len(list)-1].columns = append(list[len(list)-1].columns, col)
		out[t] = list
	}
	return out, rows.Err()
}

// indexSizes are the bytes each index takes, by table and index, when the
// user may read InnoDB's statistics; empty otherwise.
func (c *mysqlConn) indexSizes(ctx context.Context, schema string) map[string]int64 {
	out := map[string]int64{}
	rows, err := c.queryRows(ctx, `SELECT table_name, index_name, stat_value * @@innodb_page_size
		FROM mysql.innodb_index_stats WHERE database_name = ? AND stat_name = 'size'`, schema)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var t, i string
		var n int64
		if rows.Scan(&t, &i, &n) == nil {
			out[t+"."+i] = n
		}
	}
	return out
}

// Schema describes every table of a database: columns, indexes, sizes,
// the statement that makes it, and the foreign keys between them.
func (c *mysqlConn) Schema(ctx context.Context, schema string) (driver.SchemaInfo, error) {
	info := driver.SchemaInfo{Name: schema}
	type tbl struct {
		name            string
		rows, data, idx sql.NullInt64
	}
	rows, err := c.queryRows(ctx, `SELECT TABLE_NAME, TABLE_ROWS, DATA_LENGTH, INDEX_LENGTH FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = ? AND TABLE_TYPE IN ('BASE TABLE', 'SYSTEM VERSIONED') ORDER BY TABLE_NAME`, schema)
	if err != nil {
		return info, err
	}
	var tables []tbl
	for rows.Next() {
		var t tbl
		if err := rows.Scan(&t.name, &t.rows, &t.data, &t.idx); err != nil {
			rows.Close()
			return info, err
		}
		tables = append(tables, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return info, err
	}
	idx, err := c.indexes(ctx, schema, "")
	if err != nil {
		return info, err
	}
	sizes := c.indexSizes(ctx, schema)
	for _, t := range tables {
		cols, err := c.Columns(ctx, driver.Object{Schema: schema, Name: t.name})
		if err != nil {
			return info, err
		}
		ti := driver.TableInfo{
			Object:  driver.Object{Schema: schema, Name: t.name, Kind: driver.KindTable, RowEstimate: -1, Ref: schema + "." + t.name},
			Columns: cols,
		}
		if t.rows.Valid {
			ti.Object.RowEstimate, ti.Stats.LiveRows = t.rows.Int64, t.rows.Int64
		}
		ti.Size.DataBytes, ti.Size.IndexBytes = t.data.Int64, t.idx.Int64
		ti.Size.TotalBytes = ti.Size.DataBytes + ti.Size.IndexBytes
		for _, i := range idx[t.name] {
			ii := driver.IndexInfo{Name: i.name, Columns: i.columns, Primary: i.name == "PRIMARY", Unique: i.unique, Scans: -1}
			ii.SizeBytes = sizes[t.name+"."+i.name]
			ti.Indexes = append(ti.Indexes, ii)
		}
		if ddl, err := c.showCreate(ctx, schema, t.name); err == nil {
			ti.DDL = ddl + ";"
		}
		info.Tables = append(info.Tables, ti)
	}
	fks, err := c.foreignKeys(ctx, schema, "")
	if err != nil {
		return info, err
	}
	info.ForeignKeys = fks
	return info, nil
}

// showCreate is the statement that makes a table, as the server writes it.
func (c *mysqlConn) showCreate(ctx context.Context, schema, table string) (string, error) {
	var name, ddl string
	err := c.queryRow(ctx, "SHOW CREATE TABLE "+dialect{}.table(schema, table), nil, &name, &ddl)
	return ddl, err
}

// CountRows counts each select's rows up to max+1, each with a short time
// limit; a count that runs out or fails is -1.
func (c *mysqlConn) CountRows(ctx context.Context, sels []driver.Select, max int64) ([]int64, error) {
	out := make([]int64, len(sels))
	for i, sel := range sels {
		sel.OrderBy, sel.Sort, sel.Columns = nil, nil, nil
		sel.Limit = int(max) + 1
		inner, args, err := dialect{}.SelectRows(sel)
		if err != nil {
			return nil, err
		}
		cctx, cancel := context.WithTimeout(ctx, countTimeout)
		var n int64
		err = c.queryRow(cctx, "SELECT count(*) FROM ("+inner+") AS counted", args, &n)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if c.IsClosed() {
				return nil, err
			}
			n = -1
		}
		out[i] = n
	}
	return out, nil
}

// defaultSQL is a column's default as SQL, from information_schema: MySQL
// keeps a literal unquoted and marks an expression DEFAULT_GENERATED;
// MariaDB keeps both as SQL already.
func (c *mysqlConn) defaultSQL(col column) string {
	if !col.dflt.Valid {
		return ""
	}
	d := col.dflt.String
	if c.mariadb {
		if d == "NULL" {
			return ""
		}
		return d
	}
	if strings.Contains(col.extra, "DEFAULT_GENERATED") {
		if strings.HasPrefix(strings.ToUpper(d), "CURRENT_TIMESTAMP") {
			return d
		}
		return "(" + d + ")"
	}
	switch col.dataType {
	case "tinyint", "smallint", "mediumint", "int", "bigint", "decimal", "float", "double", "bit", "year":
		return d
	}
	return "'" + strings.ReplaceAll(d, "'", "''") + "'"
}

// enumValues are the values of an enum or set column, from its type.
func enumValues(typ string) []string {
	open := strings.IndexByte(typ, '(')
	if open < 0 || !(strings.HasPrefix(typ, "enum(") || strings.HasPrefix(typ, "set(")) {
		return nil
	}
	var out []string
	s := typ[open+1 : len(typ)-1]
	for len(s) > 0 && s[0] == '\'' {
		var b strings.Builder
		i := 1
		for i < len(s) {
			if s[i] == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					b.WriteByte('\'')
					i += 2
					continue
				}
				break
			}
			if s[i] == '\\' && i+1 < len(s) {
				i++
			}
			b.WriteByte(s[i])
			i++
		}
		out = append(out, b.String())
		s = strings.TrimPrefix(s[min(i+1, len(s)):], ",")
	}
	return out
}

// Structure describes a table for the structure page.
func (c *mysqlConn) Structure(ctx context.Context, o driver.Object) (driver.TableStructure, error) {
	cols, err := c.columns(ctx, o.Schema, o.Name)
	if err != nil {
		return driver.TableStructure{}, err
	}
	fks, err := c.foreignKeys(ctx, o.Schema, o.Name)
	if err != nil {
		return driver.TableStructure{}, err
	}
	idx, err := c.indexes(ctx, o.Schema, o.Name)
	if err != nil {
		return driver.TableStructure{}, err
	}
	st := driver.TableStructure{RowEstimate: -1, Constraints: []driver.StructConstraint{}, Triggers: []driver.StructTrigger{}, Views: []string{}}
	var est sql.NullInt64
	if c.queryRow(ctx, "SELECT TABLE_ROWS FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?", []any{o.Schema, o.Name}, &est) == nil && est.Valid {
		st.RowEstimate = est.Int64
	}
	sizes := c.indexSizes(ctx, o.Schema)

	// The views that read the table, and the columns each reads.
	views := map[string]bool{}
	vrows, err := c.queryRows(ctx, `SELECT VIEW_SCHEMA, VIEW_NAME FROM information_schema.VIEW_TABLE_USAGE
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? ORDER BY VIEW_SCHEMA, VIEW_NAME`, o.Schema, o.Name)
	if err == nil {
		for vrows.Next() {
			var vs, vn string
			if vrows.Scan(&vs, &vn) == nil {
				name := vn
				if vs != o.Schema {
					name = vs + "." + vn
				}
				if !views[name] {
					views[name] = true
					st.Views = append(st.Views, name)
				}
			}
		}
		vrows.Close()
	}
	viewSQL := map[string]string{}
	for _, v := range st.Views {
		vs, vn := o.Schema, v
		if a, b, ok := strings.Cut(v, "."); ok {
			vs, vn = a, b
		}
		var def sql.NullString
		if c.queryRow(ctx, "SELECT VIEW_DEFINITION FROM information_schema.VIEWS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?", []any{vs, vn}, &def) == nil {
			viewSQL[v] = strings.ToLower(def.String)
		}
	}

	for _, col := range cols {
		sc := driver.StructColumn{Name: col.name, Type: col.typ, NotNull: !col.nullable, Default: c.defaultSQL(col),
			Views: []string{}, Choices: enumValues(col.typ)}
		if strings.Contains(col.extra, "auto_increment") {
			sc.Identity, sc.Default = "auto increment", ""
		}
		if col.generation != "" {
			sc.Generated = col.generation
		}
		if col.key == "PRI" {
			sc.Keys = append(sc.Keys, "pk")
		}
		for _, fk := range fks {
			for i, from := range fk.Columns {
				if from == col.name {
					sc.Keys = append(sc.Keys, "fk → "+fk.RefTable+"."+fk.RefColumns[i])
				}
			}
		}
		for _, i := range idx[o.Name] {
			if i.unique && i.name != "PRIMARY" && len(i.columns) == 1 && i.columns[0] == col.name {
				sc.Keys = append(sc.Keys, "unique")
			}
		}
		for _, v := range st.Views {
			if strings.Contains(viewSQL[v], "`"+strings.ToLower(col.name)+"`") {
				sc.Views = append(sc.Views, v)
			}
		}
		st.Columns = append(st.Columns, sc)
	}
	for _, i := range idx[o.Name] {
		st.Indexes = append(st.Indexes, driver.StructIndex{Name: i.name, Definition: "(" + strings.Join(i.columns, ", ") + ")",
			Primary: i.name == "PRIMARY", Unique: i.unique, Valid: true, SizeBytes: sizes[o.Name+"."+i.name]})
	}

	// Constraints: keys, foreign keys and checks.
	for _, i := range idx[o.Name] {
		if i.name == "PRIMARY" {
			st.Constraints = append(st.Constraints, driver.StructConstraint{Name: "PRIMARY", Kind: "primary key", Definition: "PRIMARY KEY (" + strings.Join(i.columns, ", ") + ")", Validated: true})
		} else if i.unique {
			st.Constraints = append(st.Constraints, driver.StructConstraint{Name: i.name, Kind: "unique", Definition: "UNIQUE (" + strings.Join(i.columns, ", ") + ")", Validated: true})
		}
	}
	for _, fk := range fks {
		st.Constraints = append(st.Constraints, driver.StructConstraint{Name: fk.Name, Kind: "foreign key", Validated: true,
			Definition: fmt.Sprintf("FOREIGN KEY (%s) REFERENCES %s (%s)", strings.Join(fk.Columns, ", "), fk.RefTable, strings.Join(fk.RefColumns, ", "))})
	}
	crows, err := c.queryRows(ctx, `SELECT tc.CONSTRAINT_NAME, cc.CHECK_CLAUSE
		FROM information_schema.TABLE_CONSTRAINTS tc
		JOIN information_schema.CHECK_CONSTRAINTS cc ON cc.CONSTRAINT_SCHEMA = tc.CONSTRAINT_SCHEMA AND cc.CONSTRAINT_NAME = tc.CONSTRAINT_NAME
		WHERE tc.TABLE_SCHEMA = ? AND tc.TABLE_NAME = ? AND tc.CONSTRAINT_TYPE = 'CHECK' ORDER BY tc.CONSTRAINT_NAME`, o.Schema, o.Name)
	if err == nil {
		for crows.Next() {
			var name, clause string
			if crows.Scan(&name, &clause) == nil {
				st.Constraints = append(st.Constraints, driver.StructConstraint{Name: name, Kind: "check", Definition: "CHECK (" + clause + ")", Validated: true})
			}
		}
		crows.Close()
	}

	trows, err := c.queryRows(ctx, `SELECT TRIGGER_NAME, ACTION_TIMING, EVENT_MANIPULATION, ACTION_STATEMENT
		FROM information_schema.TRIGGERS WHERE EVENT_OBJECT_SCHEMA = ? AND EVENT_OBJECT_TABLE = ? ORDER BY ACTION_ORDER`, o.Schema, o.Name)
	if err == nil {
		for trows.Next() {
			var name, timing, event, body string
			if trows.Scan(&name, &timing, &event, &body) == nil {
				st.Triggers = append(st.Triggers, driver.StructTrigger{Name: name, Enabled: true,
					Definition: fmt.Sprintf("%s %s FOR EACH ROW %s", timing, event, body)})
			}
		}
		trows.Close()
	}
	return st, nil
}

// Changing structure and rows is not built for MySQL yet; the
// capabilities say so, and these refuse.

func (c *mysqlConn) PlanStructure(context.Context, driver.Object, []driver.ColumnChange) (driver.StructurePlan, error) {
	return driver.StructurePlan{}, errors.ErrUnsupported
}

func (c *mysqlConn) ApplyStructure(context.Context, driver.Object, []driver.ColumnChange, time.Duration) (driver.StructurePlan, error) {
	return driver.StructurePlan{}, errors.ErrUnsupported
}

func (c *mysqlConn) CheckRows(context.Context, driver.Object, []driver.RowChange) (driver.RowsPlan, error) {
	return driver.RowsPlan{}, errors.ErrUnsupported
}

func (c *mysqlConn) ApplyRows(context.Context, driver.Object, []driver.RowChange, time.Duration) (driver.RowsResult, error) {
	return driver.RowsResult{}, errors.ErrUnsupported
}
