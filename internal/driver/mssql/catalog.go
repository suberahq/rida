package mssql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// objectTypes are the kinds Objects lists, by sys.objects' type.
var objectTypes = map[string]driver.ObjectKind{
	"U": driver.KindTable, "V": driver.KindView,
	"FN": driver.KindFunction, "IF": driver.KindFunction, "TF": driver.KindFunction, "FS": driver.KindFunction, "FT": driver.KindFunction,
	"P": driver.KindProcedure, "PC": driver.KindProcedure,
}

// Objects lists the tables, views, functions and procedures of the
// database's schemas, leaving out what ships with the server.
func (c *msConn) Objects(ctx context.Context) ([]driver.Object, error) {
	sigs := map[string][]string{}
	prows, err := c.queryRows(ctx, `SELECT SCHEMA_NAME(o.schema_id), o.name, TYPE_NAME(p.user_type_id), p.max_length, p.precision, p.scale
		FROM sys.parameters p JOIN sys.objects o ON o.object_id = p.object_id
		WHERE o.is_ms_shipped = 0 AND p.parameter_id > 0 AND p.is_output = 0
		ORDER BY o.object_id, p.parameter_id`)
	if err == nil {
		for prows.Next() {
			var s, n, t string
			var ml int16
			var prec, scale uint8
			if prows.Scan(&s, &n, &t, &ml, &prec, &scale) == nil {
				sigs[s+"."+n] = append(sigs[s+"."+n], colType(t, ml, prec, scale))
			}
		}
		prows.Close()
	}
	rows, err := c.queryRows(ctx, `SELECT SCHEMA_NAME(o.schema_id), o.name, RTRIM(o.type),
			ISNULL((SELECT SUM(p.rows) FROM sys.partitions p WHERE p.object_id = o.object_id AND p.index_id IN (0, 1)), -1)
		FROM sys.objects o
		WHERE o.is_ms_shipped = 0 AND o.type IN ('U', 'V', 'FN', 'IF', 'TF', 'FS', 'FT', 'P', 'PC')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []driver.Object
	for rows.Next() {
		var schema, name, typ string
		var est int64
		if err := rows.Scan(&schema, &name, &typ, &est); err != nil {
			return nil, err
		}
		o := driver.Object{Schema: schema, Name: name, Kind: objectTypes[typ], RowEstimate: -1, Ref: schema + "." + name}
		switch {
		case o.Kind == driver.KindTable:
			o.RowEstimate = est
		case o.Kind.IsRoutine():
			o.Signature = strings.Join(sigs[schema+"."+name], ", ")
			o.Language = "sql"
			if typ == "FS" || typ == "FT" || typ == "PC" {
				o.Language = "clr"
			}
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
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

// Definition is a routine's source, as it was created.
func (c *msConn) Definition(ctx context.Context, o driver.Object) (string, error) {
	if !o.Kind.IsRoutine() {
		return "", driver.ErrNoDefinition
	}
	var def sql.NullString
	var encrypted sql.NullInt64
	err := c.queryRow(ctx, `SELECT OBJECT_DEFINITION(OBJECT_ID(@p1)), OBJECTPROPERTY(OBJECT_ID(@p1), 'IsEncrypted')`,
		[]any{dialect{}.table(o.Schema, o.Name)}, &def, &encrypted)
	if err != nil {
		return "", err
	}
	switch {
	case def.Valid:
		return strings.TrimSpace(def.String), nil
	case encrypted.Int64 == 1:
		return "", fmt.Errorf("%s was created WITH ENCRYPTION, so its source cannot be read", o.Name)
	case encrypted.Valid:
		// A CLR routine: its code is an assembly, not SQL.
		return "", driver.ErrNoDefinition
	}
	return "", fmt.Errorf("you may not read the source of %s; it needs VIEW DEFINITION", o.Name)
}

// colType writes a type as SQL Server does: nvarchar(255), decimal(12,2),
// varbinary(max).
func colType(name string, maxLen int16, prec, scale uint8) string {
	switch name {
	case "char", "varchar", "binary", "varbinary":
		if maxLen == -1 {
			return name + "(max)"
		}
		return fmt.Sprintf("%s(%d)", name, maxLen)
	case "nchar", "nvarchar":
		if maxLen == -1 {
			return name + "(max)"
		}
		return fmt.Sprintf("%s(%d)", name, maxLen/2)
	case "decimal", "numeric":
		return fmt.Sprintf("%s(%d,%d)", name, prec, scale)
	case "datetime2", "time", "datetimeoffset":
		if scale != 7 {
			return fmt.Sprintf("%s(%d)", name, scale)
		}
	}
	return name
}

// column is a column as sys.columns describes it.
type column struct {
	id                     int
	name, typ, baseType    string
	nullable, identity, pk bool
	computed, persisted    string // the expression, and PERSISTED
	dflt, dfltName         string
	seed, increment        int64
	maxLen                 int16
	prec, scale            uint8
}

func (c *msConn) columns(ctx context.Context, schema, table string) ([]column, error) {
	rows, err := c.queryRows(ctx, `SELECT c.column_id, c.name, TYPE_NAME(c.user_type_id), TYPE_NAME(c.system_type_id), c.max_length, c.precision, c.scale,
			c.is_nullable, c.is_identity, ISNULL(cc.definition, ''), ISNULL(cc.is_persisted, 0), ISNULL(dc.definition, ''), ISNULL(dc.name, ''),
			ISNULL(CAST(ic.seed_value AS bigint), 0), ISNULL(CAST(ic.increment_value AS bigint), 0),
			CAST(CASE WHEN EXISTS (SELECT 1 FROM sys.indexes i JOIN sys.index_columns x ON x.object_id = i.object_id AND x.index_id = i.index_id
				WHERE i.object_id = c.object_id AND i.is_primary_key = 1 AND x.column_id = c.column_id) THEN 1 ELSE 0 END AS bit)
		FROM sys.columns c
		LEFT JOIN sys.computed_columns cc ON cc.object_id = c.object_id AND cc.column_id = c.column_id
		LEFT JOIN sys.default_constraints dc ON dc.object_id = c.default_object_id
		LEFT JOIN sys.identity_columns ic ON ic.object_id = c.object_id AND ic.column_id = c.column_id
		WHERE c.object_id = OBJECT_ID(@p1)
		ORDER BY c.column_id`, dialect{}.table(schema, table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []column
	for rows.Next() {
		var col column
		var persisted bool
		if err := rows.Scan(&col.id, &col.name, &col.typ, &col.baseType, &col.maxLen, &col.prec, &col.scale, &col.nullable, &col.identity,
			&col.computed, &persisted, &col.dflt, &col.dfltName, &col.seed, &col.increment, &col.pk); err != nil {
			return nil, err
		}
		if persisted {
			col.persisted = " PERSISTED"
		}
		col.typ = colType(col.typ, col.maxLen, col.prec, col.scale)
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
func (c *msConn) Columns(ctx context.Context, o driver.Object) ([]driver.TableColumn, error) {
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
		out[i] = driver.TableColumn{Name: col.name, Type: col.typ, NotNull: !col.nullable, PrimaryKey: col.pk}
		for _, fk := range fks {
			if len(fk.Columns) == 1 && fk.Columns[0] == col.name && out[i].References == nil {
				out[i].References = &driver.ColumnRef{Schema: fk.RefSchema, Table: fk.RefTable, Column: fk.RefColumns[0]}
			}
		}
	}
	return out, nil
}

// fk is a foreign key with what deleting and updating do.
type fk struct {
	driver.ForeignKey
	onDelete, onUpdate string
}

// foreignKeys are the keys on schema.table, or on every table of schema
// when table is empty, by table and name.
func (c *msConn) foreignKeys(ctx context.Context, schema, table string) ([]driver.ForeignKey, error) {
	keys, err := c.fks(ctx, schema, table)
	out := make([]driver.ForeignKey, len(keys))
	for i, k := range keys {
		out[i] = k.ForeignKey
	}
	return out, err
}

func (c *msConn) fks(ctx context.Context, schema, table string) ([]fk, error) {
	q := `SELECT OBJECT_NAME(f.parent_object_id), f.name, pc.name, OBJECT_SCHEMA_NAME(f.referenced_object_id), OBJECT_NAME(f.referenced_object_id),
			rc.name, f.delete_referential_action_desc, f.update_referential_action_desc
		FROM sys.foreign_keys f
		JOIN sys.foreign_key_columns k ON k.constraint_object_id = f.object_id
		JOIN sys.columns pc ON pc.object_id = k.parent_object_id AND pc.column_id = k.parent_column_id
		JOIN sys.columns rc ON rc.object_id = k.referenced_object_id AND rc.column_id = k.referenced_column_id
		WHERE f.schema_id = SCHEMA_ID(@p1)`
	args := []any{schema}
	if table != "" {
		q += " AND f.parent_object_id = OBJECT_ID(@p2)"
		args = append(args, dialect{}.table(schema, table))
	}
	rows, err := c.queryRows(ctx, q+" ORDER BY 1, f.name, k.constraint_column_id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []fk
	for rows.Next() {
		var t, name, col, rs, rt, rcol, del, upd string
		if err := rows.Scan(&t, &name, &col, &rs, &rt, &rcol, &del, &upd); err != nil {
			return nil, err
		}
		if n := len(out); n == 0 || out[n-1].Table != t || out[n-1].Name != name {
			out = append(out, fk{ForeignKey: driver.ForeignKey{Name: name, Table: t, RefSchema: rs, RefTable: rt},
				onDelete: strings.ReplaceAll(del, "_", " "), onUpdate: strings.ReplaceAll(upd, "_", " ")})
		}
		k := &out[len(out)-1]
		k.Columns = append(k.Columns, col)
		k.RefColumns = append(k.RefColumns, rcol)
	}
	return out, rows.Err()
}

// References lists the foreign keys, in any schema, pointing at o.
func (c *msConn) References(ctx context.Context, o driver.Object) ([]driver.Reference, error) {
	rows, err := c.queryRows(ctx, `SELECT OBJECT_SCHEMA_NAME(f.parent_object_id), OBJECT_NAME(f.parent_object_id), f.name, pc.name, rc.name
		FROM sys.foreign_keys f
		JOIN sys.foreign_key_columns k ON k.constraint_object_id = f.object_id
		JOIN sys.columns pc ON pc.object_id = k.parent_object_id AND pc.column_id = k.parent_column_id
		JOIN sys.columns rc ON rc.object_id = k.referenced_object_id AND rc.column_id = k.referenced_column_id
		WHERE f.referenced_object_id = OBJECT_ID(@p1)
		ORDER BY 1, 2, f.name, k.constraint_column_id`, dialect{}.table(o.Schema, o.Name))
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

// index is an index as sys.indexes describes it.
type index struct {
	id                         int
	name, kind, filter         string
	primary, unique, uniqueKey bool
	keys, included             []string // keys with DESC where descending
}

// definition writes an index's columns as CREATE INDEX takes them.
func (i index) definition() string {
	s := "(" + strings.Join(i.keys, ", ") + ")"
	if len(i.included) > 0 {
		s += " INCLUDE (" + strings.Join(i.included, ", ") + ")"
	}
	if i.filter != "" {
		s += " WHERE " + i.filter
	}
	return s
}

// indexes are the indexes of every table of schema, or of one, by table.
func (c *msConn) indexes(ctx context.Context, schema, table string) (map[string][]index, error) {
	q := `SELECT o.name, i.index_id, ISNULL(i.name, ''), i.type_desc, i.is_primary_key, i.is_unique, i.is_unique_constraint,
			ISNULL(i.filter_definition, ''), c.name, x.is_descending_key, x.is_included_column
		FROM sys.indexes i
		JOIN sys.objects o ON o.object_id = i.object_id
		JOIN sys.index_columns x ON x.object_id = i.object_id AND x.index_id = i.index_id
		JOIN sys.columns c ON c.object_id = x.object_id AND c.column_id = x.column_id
		WHERE o.schema_id = SCHEMA_ID(@p1) AND o.type = 'U' AND i.type > 0 AND i.is_hypothetical = 0`
	args := []any{schema}
	if table != "" {
		q += " AND i.object_id = OBJECT_ID(@p2)"
		args = append(args, dialect{}.table(schema, table))
	}
	rows, err := c.queryRows(ctx, q+" ORDER BY o.name, i.is_primary_key DESC, i.name, x.is_included_column, x.key_ordinal, x.index_column_id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]index{}
	for rows.Next() {
		var t, name, kind, filter, col string
		var id int
		var primary, unique, uniqueKey, desc, included bool
		if err := rows.Scan(&t, &id, &name, &kind, &primary, &unique, &uniqueKey, &filter, &col, &desc, &included); err != nil {
			return nil, err
		}
		list := out[t]
		if n := len(list); n == 0 || list[n-1].id != id {
			list = append(list, index{id: id, name: name, kind: strings.ToLower(strings.ReplaceAll(kind, "_", " ")),
				primary: primary, unique: unique, uniqueKey: uniqueKey, filter: filter})
		}
		i := &list[len(list)-1]
		if included {
			i.included = append(i.included, col)
		} else if desc {
			i.keys = append(i.keys, col+" DESC")
		} else {
			i.keys = append(i.keys, col)
		}
		out[t] = list
	}
	return out, rows.Err()
}

// sizes are a schema's tables' disk use: data, LOB data and each index,
// by table and index id.
type sizes struct {
	data, lob map[string]int64
	index     map[string]map[int]int64
	rows      map[string]int64
}

func (c *msConn) sizes(ctx context.Context, schema string) sizes {
	s := sizes{data: map[string]int64{}, lob: map[string]int64{}, index: map[string]map[int]int64{}, rows: map[string]int64{}}
	rows, err := c.queryRows(ctx, `SELECT o.name, p.index_id, a.type, SUM(a.total_pages) * 8192
		FROM sys.objects o
		JOIN sys.partitions p ON p.object_id = o.object_id
		JOIN sys.allocation_units a ON a.container_id = p.partition_id
		WHERE o.schema_id = SCHEMA_ID(@p1) AND o.type = 'U'
		GROUP BY o.name, p.index_id, a.type`, schema)
	if err == nil {
		for rows.Next() {
			var t string
			var id, typ int
			var n int64
			if rows.Scan(&t, &id, &typ, &n) != nil {
				continue
			}
			switch {
			case id <= 1 && typ == 2:
				s.lob[t] += n
			case id <= 1:
				s.data[t] += n
			default:
				if s.index[t] == nil {
					s.index[t] = map[int]int64{}
				}
				s.index[t][id] += n
			}
		}
		rows.Close()
	}
	rows, err = c.queryRows(ctx, `SELECT o.name, SUM(p.rows) FROM sys.objects o JOIN sys.partitions p ON p.object_id = o.object_id
		WHERE o.schema_id = SCHEMA_ID(@p1) AND o.type = 'U' AND p.index_id IN (0, 1) GROUP BY o.name`, schema)
	if err == nil {
		for rows.Next() {
			var t string
			var n int64
			if rows.Scan(&t, &n) == nil {
				s.rows[t] = n
			}
		}
		rows.Close()
	}
	return s
}

// scans are the reads of each index since the server started, by table
// and index id, when the user may see the server's state.
func (c *msConn) scans(ctx context.Context, schema string) map[string]map[int]int64 {
	out := map[string]map[int]int64{}
	rows, err := c.queryRows(ctx, `SELECT OBJECT_NAME(u.object_id), u.index_id, u.user_seeks + u.user_scans + u.user_lookups
		FROM sys.dm_db_index_usage_stats u
		WHERE u.database_id = DB_ID() AND OBJECT_SCHEMA_NAME(u.object_id) = @p1`, schema)
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var t string
		var id int
		var n int64
		if rows.Scan(&t, &id, &n) == nil {
			if out[t] == nil {
				out[t] = map[int]int64{}
			}
			out[t][id] = n
		}
	}
	return out
}

// Schema describes every table of a schema: columns, indexes, sizes, the
// statements that make it, and the foreign keys between them.
func (c *msConn) Schema(ctx context.Context, schema string) (driver.SchemaInfo, error) {
	info := driver.SchemaInfo{Name: schema}
	rows, err := c.queryRows(ctx, `SELECT name FROM sys.tables WHERE schema_id = SCHEMA_ID(@p1) AND is_ms_shipped = 0 ORDER BY name`, schema)
	if err != nil {
		return info, err
	}
	var tables []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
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
	keys, err := c.fks(ctx, schema, "")
	if err != nil {
		return info, err
	}
	sz := c.sizes(ctx, schema)
	used := c.scans(ctx, schema)
	for _, t := range tables {
		cols, err := c.columns(ctx, schema, t)
		if err != nil {
			return info, err
		}
		ti := driver.TableInfo{
			Object: driver.Object{Schema: schema, Name: t, Kind: driver.KindTable, RowEstimate: sz.rows[t], Ref: schema + "." + t},
		}
		ti.Stats.LiveRows = sz.rows[t]
		for _, col := range cols {
			ti.Columns = append(ti.Columns, driver.TableColumn{Name: col.name, Type: col.typ, NotNull: !col.nullable, PrimaryKey: col.pk})
		}
		ti.Size.DataBytes, ti.Size.ToastBytes = sz.data[t], sz.lob[t]
		for _, i := range idx[t] {
			ii := driver.IndexInfo{Name: i.name, Columns: i.keys, Primary: i.primary, Unique: i.unique, Scans: -1}
			if i.id > 1 {
				ii.SizeBytes = sz.index[t][i.id]
			} else {
				// A clustered index is the table itself.
				ii.SizeBytes = sz.data[t]
			}
			ti.Size.IndexBytes += sz.index[t][i.id]
			if used != nil {
				ii.Scans = used[t][i.id]
			}
			ti.Indexes = append(ti.Indexes, ii)
		}
		ti.Size.TotalBytes = ti.Size.DataBytes + ti.Size.ToastBytes + ti.Size.IndexBytes
		var own []fk
		for _, k := range keys {
			if k.Table == t {
				own = append(own, k)
			}
		}
		checks, _ := c.checks(ctx, schema, t)
		ti.DDL = ddl(schema, t, cols, idx[t], own, checks)
		info.Tables = append(info.Tables, ti)
	}
	for _, k := range keys {
		info.ForeignKeys = append(info.ForeignKeys, k.ForeignKey)
	}
	return info, nil
}

// check is a check constraint.
type check struct {
	name, definition string
	column           string // the column of a column-level check
	enabled          bool
}

func (c *msConn) checks(ctx context.Context, schema, table string) ([]check, error) {
	rows, err := c.queryRows(ctx, `SELECT k.name, k.definition, ISNULL(COL_NAME(k.parent_object_id, k.parent_column_id), ''), k.is_disabled
		FROM sys.check_constraints k WHERE k.parent_object_id = OBJECT_ID(@p1) ORDER BY k.name`, dialect{}.table(schema, table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []check
	for rows.Next() {
		var k check
		var disabled bool
		if err := rows.Scan(&k.name, &k.definition, &k.column, &disabled); err != nil {
			return nil, err
		}
		k.enabled = !disabled
		out = append(out, k)
	}
	return out, rows.Err()
}

// ddl writes the statements that make a table as it is: CREATE TABLE
// with its keys and checks, then its other indexes.
func ddl(schema, table string, cols []column, idx []index, keys []fk, checks []check) string {
	d := dialect{}
	var lines []string
	for _, col := range cols {
		var l string
		if col.computed != "" {
			l = d.QuoteIdent(col.name) + " AS " + col.computed + col.persisted
		} else {
			l = d.QuoteIdent(col.name) + " " + col.typ
			if col.identity {
				l += fmt.Sprintf(" IDENTITY(%d,%d)", col.seed, col.increment)
			}
			if col.nullable {
				l += " NULL"
			} else {
				l += " NOT NULL"
			}
			if col.dflt != "" {
				l += " CONSTRAINT " + d.QuoteIdent(col.dfltName) + " DEFAULT " + col.dflt
			}
		}
		lines = append(lines, "  "+l)
	}
	for _, i := range idx {
		switch {
		case i.primary:
			lines = append(lines, "  CONSTRAINT "+d.QuoteIdent(i.name)+" PRIMARY KEY "+strings.ToUpper(i.kind)+" ("+strings.Join(i.keys, ", ")+")")
		case i.uniqueKey:
			lines = append(lines, "  CONSTRAINT "+d.QuoteIdent(i.name)+" UNIQUE "+strings.ToUpper(i.kind)+" ("+strings.Join(i.keys, ", ")+")")
		}
	}
	for _, k := range keys {
		l := fmt.Sprintf("  CONSTRAINT %s FOREIGN KEY (%s) REFERENCES %s (%s)", d.QuoteIdent(k.Name), strings.Join(k.Columns, ", "),
			d.table(k.RefSchema, k.RefTable), strings.Join(k.RefColumns, ", "))
		if k.onDelete != "NO ACTION" {
			l += " ON DELETE " + k.onDelete
		}
		if k.onUpdate != "NO ACTION" {
			l += " ON UPDATE " + k.onUpdate
		}
		lines = append(lines, l)
	}
	for _, k := range checks {
		lines = append(lines, "  CONSTRAINT "+d.QuoteIdent(k.name)+" CHECK "+k.definition)
	}
	out := "CREATE TABLE " + d.table(schema, table) + " (\n" + strings.Join(lines, ",\n") + "\n);"
	for _, i := range idx {
		if i.primary || i.uniqueKey {
			continue
		}
		u := ""
		if i.unique {
			u = "UNIQUE "
		}
		out += fmt.Sprintf("\nCREATE %s%s INDEX %s ON %s %s;", u, strings.ToUpper(i.kind), d.QuoteIdent(i.name), d.table(schema, table), i.definition())
	}
	return out
}

// CountRows counts each select's rows up to max+1, each with a short time
// limit; a count that runs out or fails is -1. Cancelling a count does
// not end a transaction, so counts run inside one too.
func (c *msConn) CountRows(ctx context.Context, sels []driver.Select, max int64) ([]int64, error) {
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
		err = c.queryRow(cctx, "SELECT COUNT_BIG(*) FROM ("+inner+") AS counted", args, &n)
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

// choiceRe finds [col] = 'value' in a check, as SQL Server keeps
// col IN ('a', 'b').
var choiceRe = regexp.MustCompile(`\[([^\]]+)\]\s*=\s*N?'((?:[^']|'')*)'`)

// choices are the values a check allows a column, when it is a list of
// them: ([status]='paid' OR [status]='pending'); nil otherwise.
func choices(definition string) (string, []string) {
	ms := choiceRe.FindAllStringSubmatch(definition, -1)
	if len(ms) == 0 {
		return "", nil
	}
	rest := strings.TrimSpace(strings.NewReplacer("(", "", ")", "", "OR", "").Replace(choiceRe.ReplaceAllString(definition, "")))
	if rest != "" {
		return "", nil
	}
	col := ms[0][1]
	var out []string
	for _, m := range ms {
		if m[1] != col {
			return "", nil
		}
		out = append(out, strings.ReplaceAll(m[2], "''", "'"))
	}
	slices.Reverse(out) // SQL Server keeps them last first
	return col, out
}

// Structure describes a table for the structure editor.
func (c *msConn) Structure(ctx context.Context, o driver.Object) (driver.TableStructure, error) {
	cols, err := c.columns(ctx, o.Schema, o.Name)
	if err != nil {
		return driver.TableStructure{}, err
	}
	keys, err := c.fks(ctx, o.Schema, o.Name)
	if err != nil {
		return driver.TableStructure{}, err
	}
	idxs, err := c.indexes(ctx, o.Schema, o.Name)
	if err != nil {
		return driver.TableStructure{}, err
	}
	idx := idxs[o.Name]
	checks, err := c.checks(ctx, o.Schema, o.Name)
	if err != nil {
		return driver.TableStructure{}, err
	}
	st := driver.TableStructure{RowEstimate: -1, Constraints: []driver.StructConstraint{}, Triggers: []driver.StructTrigger{}, Views: []string{}}
	sz := c.sizes(ctx, o.Schema)
	if n, ok := sz.rows[o.Name]; ok {
		st.RowEstimate = n
	}

	// The views that read the table, and the columns each reads.
	viewCols := map[string]map[string]bool{}
	vrows, err := c.queryRows(ctx, `SELECT DISTINCT OBJECT_SCHEMA_NAME(d.referencing_id), OBJECT_NAME(d.referencing_id)
		FROM sys.sql_expression_dependencies d JOIN sys.views v ON v.object_id = d.referencing_id
		WHERE d.referenced_id = OBJECT_ID(@p1) ORDER BY 1, 2`, dialect{}.table(o.Schema, o.Name))
	if err == nil {
		for vrows.Next() {
			var vs, vn string
			if vrows.Scan(&vs, &vn) == nil {
				name := vn
				if vs != o.Schema {
					name = vs + "." + vn
				}
				st.Views = append(st.Views, name)
				viewCols[name] = map[string]bool{}
			}
		}
		vrows.Close()
	}
	for _, v := range st.Views {
		vs, vn := o.Schema, v
		if a, b, ok := strings.Cut(v, "."); ok {
			vs, vn = a, b
		}
		rows, err := c.queryRows(ctx, `SELECT ISNULL(referenced_minor_name, '') FROM sys.dm_sql_referenced_entities(@p1, 'OBJECT')
			WHERE referenced_id = OBJECT_ID(@p2)`, dialect{}.table(vs, vn), dialect{}.table(o.Schema, o.Name))
		if err != nil {
			continue
		}
		for rows.Next() {
			var col string
			if rows.Scan(&col) == nil && col != "" {
				viewCols[v][col] = true
			}
		}
		rows.Close()
	}

	for _, col := range cols {
		sc := driver.StructColumn{Name: col.name, Type: col.typ, NotNull: !col.nullable, Default: col.dflt, Views: []string{}, Checks: []string{}}
		if col.identity {
			sc.Identity = fmt.Sprintf("identity(%d,%d)", col.seed, col.increment)
		}
		if col.computed != "" {
			sc.Generated = col.computed + strings.ToLower(col.persisted)
			sc.Type = col.baseType
		}
		if col.pk {
			sc.Keys = append(sc.Keys, "pk")
		}
		for _, k := range keys {
			for i, from := range k.Columns {
				if from == col.name {
					sc.Keys = append(sc.Keys, "fk → "+k.RefTable+"."+k.RefColumns[i])
				}
			}
		}
		for _, i := range idx {
			if i.unique && !i.primary && len(i.keys) == 1 && i.keys[0] == col.name {
				sc.Keys = append(sc.Keys, "unique")
			}
		}
		for _, k := range checks {
			if k.column == col.name || strings.Contains(k.definition, "["+col.name+"]") {
				sc.Checks = append(sc.Checks, k.name)
				if !slices.Contains(sc.Keys, "check") {
					sc.Keys = append(sc.Keys, "check")
				}
				if on, list := choices(k.definition); on == col.name && sc.Choices == nil {
					sc.Choices = list
				}
			}
		}
		for _, v := range st.Views {
			if viewCols[v][col.name] {
				sc.Views = append(sc.Views, v)
			}
		}
		st.Columns = append(st.Columns, sc)
	}
	for _, i := range idx {
		size := sz.index[o.Name][i.id]
		if i.id <= 1 {
			size = sz.data[o.Name]
		}
		def := i.definition()
		if i.kind != "nonclustered" {
			def = strings.ToUpper(i.kind) + " " + def
		}
		st.Indexes = append(st.Indexes, driver.StructIndex{Name: i.name, Definition: def, Primary: i.primary, Unique: i.unique, Valid: true, SizeBytes: size})
		switch {
		case i.primary:
			st.Constraints = append(st.Constraints, driver.StructConstraint{Name: i.name, Kind: "primary key",
				Definition: "PRIMARY KEY (" + strings.Join(i.keys, ", ") + ")", Validated: true})
		case i.uniqueKey:
			st.Constraints = append(st.Constraints, driver.StructConstraint{Name: i.name, Kind: "unique",
				Definition: "UNIQUE (" + strings.Join(i.keys, ", ") + ")", Validated: true})
		}
	}
	for _, k := range keys {
		def := fmt.Sprintf("FOREIGN KEY (%s) REFERENCES %s (%s)", strings.Join(k.Columns, ", "), k.RefTable, strings.Join(k.RefColumns, ", "))
		if k.onDelete != "NO ACTION" {
			def += " ON DELETE " + k.onDelete
		}
		st.Constraints = append(st.Constraints, driver.StructConstraint{Name: k.Name, Kind: "foreign key", Definition: def, Validated: true})
	}
	for _, k := range checks {
		st.Constraints = append(st.Constraints, driver.StructConstraint{Name: k.name, Kind: "check", Definition: "CHECK " + k.definition, Validated: k.enabled})
	}
	trows, err := c.queryRows(ctx, `SELECT t.name, ISNULL(OBJECT_DEFINITION(t.object_id), ''), t.is_disabled
		FROM sys.triggers t WHERE t.parent_id = OBJECT_ID(@p1) ORDER BY t.name`, dialect{}.table(o.Schema, o.Name))
	if err == nil {
		for trows.Next() {
			var name, def string
			var disabled bool
			if trows.Scan(&name, &def, &disabled) == nil {
				st.Triggers = append(st.Triggers, driver.StructTrigger{Name: name, Definition: strings.TrimSpace(def), Enabled: !disabled})
			}
		}
		trows.Close()
	}
	return st, nil
}

// Changing structure and rows is not built for SQL Server yet; the
// capabilities say so, and these refuse.

func (c *msConn) PlanStructure(context.Context, driver.Object, []driver.ColumnChange) (driver.StructurePlan, error) {
	return driver.StructurePlan{}, errors.ErrUnsupported
}

func (c *msConn) ApplyStructure(context.Context, driver.Object, []driver.ColumnChange, time.Duration) (driver.StructurePlan, error) {
	return driver.StructurePlan{}, errors.ErrUnsupported
}

func (c *msConn) CheckRows(context.Context, driver.Object, []driver.RowChange) (driver.RowsPlan, error) {
	return driver.RowsPlan{}, errors.ErrUnsupported
}

func (c *msConn) ApplyRows(context.Context, driver.Object, []driver.RowChange, time.Duration) (driver.RowsResult, error) {
	return driver.RowsResult{}, errors.ErrUnsupported
}
