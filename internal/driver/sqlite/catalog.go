package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/suberahq/rida/internal/driver"
)

// dialect writes SQL the way SQLite reads it.
type dialect struct{}

// QuoteIdent quotes a name in double quotes, doubling any inside.
func (dialect) QuoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func (dialect) Placeholder(n int) string { return "?" + strconv.Itoa(n) }

func (dialect) Cast(placeholder, typ string) string {
	return "CAST(" + placeholder + " AS " + typ + ")"
}

// SelectRows reads a table's rows. Values are always bound.
func (d dialect) SelectRows(sel driver.Select) (string, []any, error) {
	var b strings.Builder
	var args []any
	b.WriteString("SELECT ")
	if len(sel.Columns) == 0 {
		b.WriteString("*")
	}
	for i, col := range sel.Columns {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(d.QuoteIdent(col))
	}
	b.WriteString(" FROM ")
	if sel.Schema != "" && sel.Schema != Main {
		b.WriteString(d.QuoteIdent(sel.Schema) + ".")
	}
	b.WriteString(d.QuoteIdent(sel.Name))

	var groups [][]string
	for i, f := range sel.Filters {
		if f.Column == "" {
			return "", nil, fmt.Errorf("%w: no column", driver.ErrBadFilter)
		}
		col := d.QuoteIdent(f.Column)
		param := func(v any) string {
			args = append(args, v)
			return "?" + strconv.Itoa(len(args))
		}
		var cond string
		switch f.Op {
		case driver.OpEq, driver.OpNe, driver.OpLt, driver.OpLe, driver.OpGt, driver.OpGe:
			// A value that reads as a number is bound as one, so it
			// compares with numbers as a number; SQLite's column affinity
			// turns it back into text for text columns.
			cond = col + " " + string(f.Op) + " " + param(number(f.Value))
		case driver.OpContains:
			// instr rather than LIKE, so % and _ in the value are literal.
			cond = "instr(lower(CAST(" + col + " AS TEXT)), lower(" + param(f.Value) + ")) > 0"
		case driver.OpIsNull:
			cond = col + " IS NULL"
		case driver.OpNotNull:
			cond = col + " IS NOT NULL"
		case driver.OpInLast:
			mod, err := modifier(f.Value)
			if err != nil {
				return "", nil, err
			}
			cond = "datetime(" + col + ") > datetime('now', " + param(mod) + ")"
		default:
			return "", nil, fmt.Errorf("%w: unknown operator %q", driver.ErrBadFilter, f.Op)
		}
		if i == 0 || f.Or {
			groups = append(groups, nil)
		}
		groups[len(groups)-1] = append(groups[len(groups)-1], cond)
	}
	for i, g := range groups {
		if i == 0 {
			b.WriteString(" WHERE ")
		} else {
			b.WriteString(" OR ")
		}
		if len(groups) > 1 && len(g) > 1 {
			b.WriteString("(" + strings.Join(g, " AND ") + ")")
		} else {
			b.WriteString(strings.Join(g, " AND "))
		}
	}

	var order []string
	sorted := map[string]bool{}
	for _, k := range sel.Sort {
		if k.Column == "" {
			return "", nil, fmt.Errorf("%w: sort without a column", driver.ErrBadFilter)
		}
		if sorted[k.Column] {
			continue
		}
		sorted[k.Column] = true
		o := d.QuoteIdent(k.Column)
		if k.Desc {
			o += " DESC"
		}
		order = append(order, o)
	}
	for _, col := range sel.OrderBy {
		if !sorted[col] {
			sorted[col] = true
			order = append(order, d.QuoteIdent(col))
		}
	}
	if len(order) > 0 {
		b.WriteString(" ORDER BY " + strings.Join(order, ", "))
	}
	b.WriteString(" LIMIT " + strconv.Itoa(sel.Limit))
	return b.String(), args, nil
}

// number is v as an integer or a real when it reads as one, else v.
func number(v string) any {
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil && strings.ContainsAny(v, ".eE") {
		return f
	}
	return v
}

// modifier turns "7 days" into SQLite's "-7 days".
func modifier(interval string) (string, error) {
	f := strings.Fields(strings.ToLower(interval))
	if len(f) != 2 {
		return "", fmt.Errorf("%w: interval %q", driver.ErrBadFilter, interval)
	}
	n, err := strconv.Atoi(f[0])
	if err != nil || n < 0 {
		return "", fmt.Errorf("%w: interval %q", driver.ErrBadFilter, interval)
	}
	unit := strings.TrimSuffix(f[1], "s")
	switch unit {
	case "second", "minute", "hour", "day", "month", "year":
	case "week":
		n, unit = n*7, "day"
	default:
		return "", fmt.Errorf("%w: interval unit %q", driver.ErrBadFilter, f[1])
	}
	return fmt.Sprintf("-%d %ss", n, unit), nil
}

// Objects lists the tables and views, leaving out SQLite's own.
func (c *sqliteConn) Objects(ctx context.Context) ([]driver.Object, error) {
	rows, err := c.conn.QueryContext(ctx,
		`SELECT type, name FROM sqlite_schema
		 WHERE type IN ('table', 'view') AND name NOT LIKE 'sqlite\_%' ESCAPE '\'
		 ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []driver.Object
	for rows.Next() {
		var typ, name string
		if err := rows.Scan(&typ, &name); err != nil {
			return nil, err
		}
		o := driver.Object{Schema: Main, Name: name, Kind: driver.KindTable, RowEstimate: -1, Ref: name}
		if typ == "view" {
			o.Kind = driver.KindView
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	est := c.estimates(ctx)
	for i := range out {
		if n, ok := est[out[i].Name]; ok && out[i].Kind == driver.KindTable {
			out[i].RowEstimate = n
		}
	}
	return out, nil
}

// estimates are the row counts ANALYZE recorded, by table; empty when it
// never ran.
func (c *sqliteConn) estimates(ctx context.Context) map[string]int64 {
	out := map[string]int64{}
	rows, err := c.conn.QueryContext(ctx, "SELECT tbl, stat FROM sqlite_stat1 WHERE idx IS NULL OR idx = tbl")
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var tbl, stat string
		if rows.Scan(&tbl, &stat) == nil {
			if n, err := strconv.ParseInt(strings.Fields(stat + " ")[0], 10, 64); err == nil {
				out[tbl] = n
			}
		}
	}
	// An index's first number is the table's rows too.
	rows2, err := c.conn.QueryContext(ctx, "SELECT tbl, stat FROM sqlite_stat1")
	if err != nil {
		return out
	}
	defer rows2.Close()
	for rows2.Next() {
		var tbl, stat string
		if rows2.Scan(&tbl, &stat) == nil {
			if _, ok := out[tbl]; ok {
				continue
			}
			if n, err := strconv.ParseInt(strings.Fields(stat + " ")[0], 10, 64); err == nil {
				out[tbl] = n
			}
		}
	}
	return out
}

// kind says whether name is a table or a view, or ErrNoColumns.
func (c *sqliteConn) kind(ctx context.Context, name string) (string, error) {
	var typ string
	err := c.conn.QueryRowContext(ctx, "SELECT type FROM sqlite_schema WHERE name = ?1 AND type IN ('table', 'view')", name).Scan(&typ)
	if errors.Is(err, sql.ErrNoRows) {
		return "", driver.ErrNoColumns
	}
	return typ, err
}

// Columns describes a table's or view's columns in order.
func (c *sqliteConn) Columns(ctx context.Context, o driver.Object) ([]driver.TableColumn, error) {
	if _, err := c.kind(ctx, o.Name); err != nil {
		return nil, err
	}
	cols, err := c.columnInfo(ctx, o.Name)
	if err != nil {
		return nil, err
	}
	fks, err := c.foreignKeys(ctx, o.Name)
	if err != nil {
		return nil, err
	}
	out := make([]driver.TableColumn, len(cols))
	for i, col := range cols {
		out[i] = driver.TableColumn{Name: col.name, Type: col.typ, NotNull: col.notNull, PrimaryKey: col.pk > 0}
		for _, fk := range fks {
			if len(fk.Columns) == 1 && fk.Columns[0] == col.name && out[i].References == nil {
				out[i].References = &driver.ColumnRef{Schema: Main, Table: fk.RefTable, Column: fk.RefColumns[0]}
			}
		}
	}
	return out, nil
}

type columnInfo struct {
	name    string
	typ     string
	notNull bool
	dflt    sql.NullString
	// pk is the column's place in the primary key, from 1; 0 when not in it.
	pk int
	// hidden is 2 or 3 for a generated column.
	hidden int
}

func (c *sqliteConn) columnInfo(ctx context.Context, table string) ([]columnInfo, error) {
	rows, err := c.conn.QueryContext(ctx, "SELECT name, type, \"notnull\", dflt_value, pk, hidden FROM pragma_table_xinfo(?1)", table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []columnInfo
	for rows.Next() {
		var ci columnInfo
		if err := rows.Scan(&ci.name, &ci.typ, &ci.notNull, &ci.dflt, &ci.pk, &ci.hidden); err != nil {
			return nil, err
		}
		if ci.hidden == 1 {
			continue // a virtual table's hidden column
		}
		ci.typ = strings.ToLower(ci.typ)
		out = append(out, ci)
	}
	return out, rows.Err()
}

// foreignKeys are table's foreign keys, by name, then the order SQLite
// lists them. SQLite's keys have no names, so each is named after its
// table and columns.
func (c *sqliteConn) foreignKeys(ctx context.Context, table string) ([]driver.ForeignKey, error) {
	rows, err := c.conn.QueryContext(ctx, `SELECT id, "table", "from", "to" FROM pragma_foreign_key_list(?1) ORDER BY id, seq`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []driver.ForeignKey
	last := -1
	for rows.Next() {
		var id int
		var ref, from string
		var to sql.NullString
		if err := rows.Scan(&id, &ref, &from, &to); err != nil {
			return nil, err
		}
		if id != last {
			out = append(out, driver.ForeignKey{Table: table, RefSchema: Main, RefTable: ref})
			last = id
		}
		fk := &out[len(out)-1]
		fk.Columns = append(fk.Columns, from)
		fk.RefColumns = append(fk.RefColumns, to.String)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		fk := &out[i]
		// A key without its columns points at the primary key.
		if fk.RefColumns[0] == "" {
			pk, err := c.primaryKey(ctx, fk.RefTable)
			if err == nil && len(pk) == len(fk.Columns) {
				fk.RefColumns = pk
			}
		}
		fk.Name = fmt.Sprintf("%s_%s_fkey", table, strings.Join(fk.Columns, "_"))
	}
	return out, nil
}

func (c *sqliteConn) primaryKey(ctx context.Context, table string) ([]string, error) {
	cols, err := c.columnInfo(ctx, table)
	if err != nil {
		return nil, err
	}
	var pk []columnInfo
	for _, col := range cols {
		if col.pk > 0 {
			pk = append(pk, col)
		}
	}
	sort.Slice(pk, func(i, j int) bool { return pk[i].pk < pk[j].pk })
	names := make([]string, len(pk))
	for i, col := range pk {
		names[i] = col.name
	}
	return names, nil
}

// tables are the user's tables, by name.
func (c *sqliteConn) tables(ctx context.Context) ([]string, error) {
	rows, err := c.conn.QueryContext(ctx,
		`SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// References lists the foreign keys pointing at o.
func (c *sqliteConn) References(ctx context.Context, o driver.Object) ([]driver.Reference, error) {
	names, err := c.tables(ctx)
	if err != nil {
		return nil, err
	}
	var out []driver.Reference
	for _, t := range names {
		fks, err := c.foreignKeys(ctx, t)
		if err != nil {
			return nil, err
		}
		for _, fk := range fks {
			if strings.EqualFold(fk.RefTable, o.Name) {
				out = append(out, driver.Reference{Schema: Main, Table: t, Name: fk.Name, Columns: fk.Columns, RefColumns: fk.RefColumns})
			}
		}
	}
	return out, nil
}

// Schema describes every table: columns, indexes, sizes when SQLite can
// say, the SQL that made it, and the foreign keys between them.
func (c *sqliteConn) Schema(ctx context.Context, schema string) (driver.SchemaInfo, error) {
	info := driver.SchemaInfo{Name: Main}
	names, err := c.tables(ctx)
	if err != nil {
		return info, err
	}
	est := c.estimates(ctx)
	sizes := c.sizes(ctx)
	for _, t := range names {
		cols, err := c.Columns(ctx, driver.Object{Schema: Main, Name: t})
		if err != nil {
			return info, err
		}
		ti := driver.TableInfo{
			Object:  driver.Object{Schema: Main, Name: t, Kind: driver.KindTable, RowEstimate: -1, Ref: t},
			Columns: cols,
		}
		if n, ok := est[t]; ok {
			ti.Object.RowEstimate = n
			ti.Stats.LiveRows = n
		}
		idx, ddl, err := c.indexes(ctx, t)
		if err != nil {
			return info, err
		}
		ti.Indexes = idx
		ti.Size.DataBytes = sizes[t]
		for i := range ti.Indexes {
			ti.Indexes[i].SizeBytes = sizes[ti.Indexes[i].Name]
			ti.Size.IndexBytes += ti.Indexes[i].SizeBytes
		}
		ti.Size.TotalBytes = ti.Size.DataBytes + ti.Size.IndexBytes
		var create sql.NullString
		if err := c.conn.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE type = 'table' AND name = ?1", t).Scan(&create); err != nil {
			return info, err
		}
		ti.DDL = strings.Join(append([]string{create.String + ";"}, ddl...), "\n")
		info.Tables = append(info.Tables, ti)
		fks, err := c.foreignKeys(ctx, t)
		if err != nil {
			return info, err
		}
		info.ForeignKeys = append(info.ForeignKeys, fks...)
	}
	return info, nil
}

// sizes are the bytes each table and index takes, from the dbstat table
// when SQLite has it; empty otherwise.
func (c *sqliteConn) sizes(ctx context.Context) map[string]int64 {
	out := map[string]int64{}
	rows, err := c.conn.QueryContext(ctx, "SELECT name, sum(pgsize) FROM dbstat GROUP BY name")
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var n int64
		if rows.Scan(&name, &n) == nil {
			out[name] = n
		}
	}
	return out
}

// indexes are table's indexes, and the SQL of those made with CREATE
// INDEX.
func (c *sqliteConn) indexes(ctx context.Context, table string) ([]driver.IndexInfo, []string, error) {
	rows, err := c.conn.QueryContext(ctx, `SELECT name, "unique", origin FROM pragma_index_list(?1) ORDER BY name`, table)
	if err != nil {
		return nil, nil, err
	}
	type idx struct {
		name   string
		unique bool
		origin string
	}
	var list []idx
	for rows.Next() {
		var i idx
		if err := rows.Scan(&i.name, &i.unique, &i.origin); err != nil {
			rows.Close()
			return nil, nil, err
		}
		list = append(list, i)
	}
	rows.Close()
	var out []driver.IndexInfo
	var ddl []string
	for _, i := range list {
		ii := driver.IndexInfo{Name: i.name, Unique: i.unique, Primary: i.origin == "pk", Scans: -1}
		crows, err := c.conn.QueryContext(ctx, "SELECT name FROM pragma_index_info(?1) ORDER BY seqno", i.name)
		if err != nil {
			return nil, nil, err
		}
		for crows.Next() {
			var n sql.NullString
			if err := crows.Scan(&n); err != nil {
				crows.Close()
				return nil, nil, err
			}
			if n.Valid {
				ii.Columns = append(ii.Columns, n.String)
			} else {
				ii.Columns = append(ii.Columns, "(expression)")
			}
		}
		crows.Close()
		out = append(out, ii)
		var s sql.NullString
		_ = c.conn.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE type = 'index' AND name = ?1", i.name).Scan(&s)
		if s.Valid {
			ddl = append(ddl, s.String+";")
		}
	}
	// A rowid table's INTEGER PRIMARY KEY has no index of its own; show
	// the key all the same.
	if !hasPrimary(out) {
		if pk, err := c.primaryKey(ctx, table); err == nil && len(pk) > 0 {
			out = append([]driver.IndexInfo{{Name: table + "_pkey", Columns: pk, Primary: true, Unique: true, Scans: -1}}, out...)
		}
	}
	return out, ddl, nil
}

func hasPrimary(list []driver.IndexInfo) bool {
	for _, i := range list {
		if i.Primary {
			return true
		}
	}
	return false
}

// Structure describes a table for the structure page, read-only.
func (c *sqliteConn) Structure(ctx context.Context, o driver.Object) (driver.TableStructure, error) {
	kind, err := c.kind(ctx, o.Name)
	if err != nil {
		return driver.TableStructure{}, err
	}
	cols, err := c.columnInfo(ctx, o.Name)
	if err != nil {
		return driver.TableStructure{}, err
	}
	fks, err := c.foreignKeys(ctx, o.Name)
	if err != nil {
		return driver.TableStructure{}, err
	}
	idx, _, err := c.indexes(ctx, o.Name)
	if err != nil {
		return driver.TableStructure{}, err
	}
	st := driver.TableStructure{RowEstimate: -1, Constraints: []driver.StructConstraint{}, Triggers: []driver.StructTrigger{}, Views: []string{}}
	if n, ok := c.estimates(ctx)[o.Name]; ok {
		st.RowEstimate = n
	}
	var ts tableSchema
	if kind == "table" {
		if ts, err = c.tableSchema(ctx, o.Name); err != nil {
			return driver.TableStructure{}, err
		}
		for _, v := range ts.views {
			st.Views = append(st.Views, v.name)
		}
		for _, t := range ts.triggers {
			st.Triggers = append(st.Triggers, driver.StructTrigger{Name: t.name, Definition: t.sql, Enabled: true})
		}
		kinds := map[string]string{"PRIMARY": "primary key", "UNIQUE": "unique", "CHECK": "check", "FOREIGN": "foreign key"}
		for _, part := range ts.def.parts {
			if part.column == "" {
				k := driver.StructConstraint{Definition: part.raw, Validated: true}
				toks := part.tokens
				if toks[0].is("CONSTRAINT") && len(toks) > 2 {
					k.Name = toks[1].name()
					k.Definition = part.raw[toks[2].start-toks[0].start:]
					toks = toks[2:]
				}
				k.Kind = kinds[strings.ToUpper(toks[0].text)]
				st.Constraints = append(st.Constraints, k)
				continue
			}
			for _, cl := range part.clauses {
				if cl.kind == "CHECK" {
					st.Constraints = append(st.Constraints, driver.StructConstraint{Name: part.column, Kind: "check", Definition: cl.raw, Validated: true})
				}
			}
		}
	}
	for _, col := range cols {
		sc := driver.StructColumn{Name: col.name, Type: col.typ, NotNull: col.notNull, Default: col.dflt.String, Views: []string{}}
		for _, v := range ts.views {
			if mentions(v.toks, col.name) {
				sc.Views = append(sc.Views, v.name)
			}
		}
		if col.hidden >= 2 {
			sc.Generated = "generated"
		}
		if col.pk > 0 {
			sc.Keys = append(sc.Keys, "pk")
		}
		for _, fk := range fks {
			for i, from := range fk.Columns {
				if from == col.name {
					sc.Keys = append(sc.Keys, "fk → "+fk.RefTable+"."+fk.RefColumns[i])
				}
			}
		}
		for _, i := range idx {
			if i.Unique && !i.Primary && len(i.Columns) == 1 && i.Columns[0] == col.name {
				sc.Keys = append(sc.Keys, "unique")
			}
		}
		st.Columns = append(st.Columns, sc)
	}
	for _, i := range idx {
		st.Indexes = append(st.Indexes, driver.StructIndex{Name: i.Name, Definition: "(" + strings.Join(i.Columns, ", ") + ")", Unique: i.Unique, Primary: i.Primary, Valid: true})
	}
	return st, nil
}
