package postgres

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/suberahq/rida/internal/driver"
)

// The schema viewer reads a whole schema in five queries, whatever its size:
// tables with sizes and statistics, columns, constraints, indexes, and
// foreign keys. Partitions are folded into their partitioned table.

const schemaTablesSQL = `
SELECT c.oid::text, c.relname, c.relkind::text, c.reltuples::float8,
       CASE WHEN c.relkind = 'p'
            THEN (SELECT coalesce(sum(pg_catalog.pg_total_relation_size(t.relid)), 0) FROM pg_catalog.pg_partition_tree(c.oid) t)
            ELSE pg_catalog.pg_total_relation_size(c.oid) END::int8,
       CASE WHEN c.relkind = 'p'
            THEN (SELECT coalesce(sum(pg_catalog.pg_indexes_size(t.relid)), 0) FROM pg_catalog.pg_partition_tree(c.oid) t)
            ELSE pg_catalog.pg_indexes_size(c.oid) END::int8,
       CASE WHEN c.relkind = 'p'
            THEN (SELECT coalesce(sum(pg_catalog.pg_total_relation_size(tc.reltoastrelid)), 0)
                  FROM pg_catalog.pg_partition_tree(c.oid) t JOIN pg_catalog.pg_class tc ON tc.oid = t.relid
                  WHERE tc.reltoastrelid <> 0)
            WHEN c.reltoastrelid <> 0 THEN pg_catalog.pg_total_relation_size(c.reltoastrelid)
            ELSE 0 END::int8,
       coalesce(s.n_live_tup, 0), coalesce(s.n_dead_tup, 0),
       coalesce(to_char(greatest(s.last_vacuum, s.last_autovacuum) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), ''),
       coalesce(pg_catalog.pg_get_partkeydef(c.oid), ''),
       quote_ident(n.nspname) || '.' || quote_ident(c.relname)
FROM pg_catalog.pg_class c
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
LEFT JOIN pg_catalog.pg_stat_all_tables s ON s.relid = c.oid
WHERE n.nspname = $1 AND c.relkind IN ('r', 'p') AND NOT c.relispartition
ORDER BY c.relname`

// schemaRelFilter limits a query on relation c to the schema's tables.
const schemaRelFilter = `
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = $1 AND c.relkind IN ('r', 'p') AND NOT c.relispartition`

// schemaColumnsSQL is columnsSQL for every table at once, with what DDL
// needs besides: the full type, default, identity and generated expression.
const schemaColumnsSQL = `
SELECT a.attrelid::text, a.attname, quote_ident(a.attname),
       CASE WHEN t.typcategory = 'A' OR a.atttypmod <> -1
            THEN pg_catalog.format_type(a.atttypid, a.atttypmod) ELSE t.typname END,
       pg_catalog.format_type(a.atttypid, a.atttypmod),
       a.attnotnull, a.attidentity::text, a.attgenerated::text,
       coalesce(pg_catalog.pg_get_expr(d.adbin, d.adrelid), ''),
       EXISTS (SELECT 1 FROM pg_catalog.pg_constraint p
               WHERE p.conrelid = a.attrelid AND p.contype = 'p' AND a.attnum = ANY (p.conkey)),
       fk.nspname, fk.relname, fk.attname
FROM pg_catalog.pg_attribute a
JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
JOIN pg_catalog.pg_type t ON t.oid = a.atttypid
LEFT JOIN pg_catalog.pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
LEFT JOIN LATERAL (
  SELECT rn.nspname, rc.relname, ra.attname
  FROM pg_catalog.pg_constraint fc
  CROSS JOIN LATERAL unnest(fc.conkey, fc.confkey) AS k(col, refcol)
  JOIN pg_catalog.pg_class rc ON rc.oid = fc.confrelid
  JOIN pg_catalog.pg_namespace rn ON rn.oid = rc.relnamespace
  JOIN pg_catalog.pg_attribute ra ON ra.attrelid = fc.confrelid AND ra.attnum = k.refcol
  WHERE fc.conrelid = a.attrelid AND fc.contype = 'f' AND k.col = a.attnum
  ORDER BY fc.conname
  LIMIT 1
) fk ON true` + schemaRelFilter + `
  AND a.attnum > 0 AND NOT a.attisdropped
ORDER BY a.attrelid, a.attnum`

// schemaConstraintsSQL lists the constraints DDL spells out: primary key,
// unique, foreign key, check and exclusion, in that order.
const schemaConstraintsSQL = `
SELECT con.conrelid::text, quote_ident(con.conname), pg_catalog.pg_get_constraintdef(con.oid, true)
FROM pg_catalog.pg_constraint con
JOIN pg_catalog.pg_class c ON c.oid = con.conrelid` + schemaRelFilter + `
  AND con.contype IN ('p', 'u', 'f', 'c', 'x') AND con.conislocal
ORDER BY con.conrelid, array_position(ARRAY['p', 'u', 'f', 'c', 'x'], con.contype::text), con.conname`

// schemaIndexesSQL lists indexes with their key columns or expressions. An
// index that backs a constraint is created by that constraint, so DDL leaves
// it out.
const schemaIndexesSQL = `
SELECT i.indrelid::text, ic.relname, i.indisprimary, i.indisunique,
       ARRAY(SELECT pg_catalog.pg_get_indexdef(i.indexrelid, k, true) FROM generate_series(1, i.indnkeyatts) AS k),
       CASE WHEN ic.relkind = 'I'
            THEN (SELECT coalesce(sum(pg_catalog.pg_relation_size(t.relid)), 0) FROM pg_catalog.pg_partition_tree(ic.oid) t)
            ELSE pg_catalog.pg_relation_size(ic.oid) END::int8,
       pg_catalog.pg_get_indexdef(i.indexrelid),
       EXISTS (SELECT 1 FROM pg_catalog.pg_constraint k WHERE k.conindid = i.indexrelid AND k.conrelid = i.indrelid),
       coalesce(pg_catalog.pg_stat_get_numscans(i.indexrelid), 0)
FROM pg_catalog.pg_index i
JOIN pg_catalog.pg_class ic ON ic.oid = i.indexrelid
JOIN pg_catalog.pg_class c ON c.oid = i.indrelid` + schemaRelFilter + `
ORDER BY i.indrelid, NOT i.indisprimary, ic.relname`

const schemaForeignKeysSQL = `
SELECT c.relname, con.conname,
       ARRAY(SELECT a.attname::text FROM unnest(con.conkey) WITH ORDINALITY AS k(attnum, i)
             JOIN pg_catalog.pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = k.attnum ORDER BY k.i),
       rn.nspname, rc.relname,
       ARRAY(SELECT a.attname::text FROM unnest(con.confkey) WITH ORDINALITY AS k(attnum, i)
             JOIN pg_catalog.pg_attribute a ON a.attrelid = con.confrelid AND a.attnum = k.attnum ORDER BY k.i)
FROM pg_catalog.pg_constraint con
JOIN pg_catalog.pg_class c ON c.oid = con.conrelid
JOIN pg_catalog.pg_class rc ON rc.oid = con.confrelid
JOIN pg_catalog.pg_namespace rn ON rn.oid = rc.relnamespace` + schemaRelFilter + `
  AND con.contype = 'f' AND con.conparentid = 0
ORDER BY c.relname, con.conname`

// ddlColumn is what DDL needs to know about a column. Names are quoted as
// the server's quote_ident does: only where needed.
type ddlColumn struct {
	quoted, fullType, identity, generated, def string
	notNull                                    bool
}

type ddlIndex struct {
	def             string
	backsConstraint bool
}

// tableParts collects one table's rows from the queries, keyed by oid.
type tableParts struct {
	info        *driver.TableInfo
	partKey     string
	qualified   string // quoted schema.table
	columns     []ddlColumn
	constraints []string // "CONSTRAINT name def"
	indexes     []ddlIndex
}

func (c *pgConn) Schema(ctx context.Context, schema string) (driver.SchemaInfo, error) {
	out := driver.SchemaInfo{Name: schema, Tables: []driver.TableInfo{}, ForeignKeys: []driver.ForeignKey{}}
	var order []string
	parts := map[string]*tableParts{}

	if err := c.each(ctx, schemaTablesSQL, schema, func(rows pgx.Rows) error {
		var (
			oid, name, relkind string
			reltuples          float64
			p                  = &tableParts{info: &driver.TableInfo{Columns: []driver.TableColumn{}, Indexes: []driver.IndexInfo{}}}
			t                  = p.info
		)
		if err := rows.Scan(&oid, &name, &relkind, &reltuples, &t.Size.TotalBytes, &t.Size.IndexBytes, &t.Size.ToastBytes,
			&t.Stats.LiveRows, &t.Stats.DeadRows, &t.Stats.LastVacuum, &p.partKey, &p.qualified); err != nil {
			return err
		}
		t.Object = driver.Object{Schema: schema, Name: name, Kind: objectKind(relkind), RowEstimate: -1, Ref: oid}
		if reltuples >= 0 {
			t.Object.RowEstimate = int64(reltuples)
		}
		t.Size.DataBytes = max(0, t.Size.TotalBytes-t.Size.IndexBytes-t.Size.ToastBytes)
		parts[oid] = p
		order = append(order, oid)
		return nil
	}); err != nil {
		return out, err
	}
	if len(order) == 0 {
		return out, nil
	}

	if err := c.each(ctx, schemaColumnsSQL, schema, func(rows pgx.Rows) error {
		var (
			oid                         string
			col                         driver.TableColumn
			d                           ddlColumn
			refSchema, refTable, refCol *string
		)
		if err := rows.Scan(&oid, &col.Name, &d.quoted, &col.Type, &d.fullType, &col.NotNull, &d.identity, &d.generated, &d.def,
			&col.PrimaryKey, &refSchema, &refTable, &refCol); err != nil {
			return err
		}
		if refTable != nil {
			col.References = &driver.ColumnRef{Schema: *refSchema, Table: *refTable, Column: *refCol}
		}
		if p := parts[oid]; p != nil {
			d.notNull = col.NotNull
			p.info.Columns = append(p.info.Columns, col)
			p.columns = append(p.columns, d)
		}
		return nil
	}); err != nil {
		return out, err
	}

	if err := c.each(ctx, schemaConstraintsSQL, schema, func(rows pgx.Rows) error {
		var oid, name, def string
		if err := rows.Scan(&oid, &name, &def); err != nil {
			return err
		}
		if p := parts[oid]; p != nil {
			p.constraints = append(p.constraints, "CONSTRAINT "+name+" "+def)
		}
		return nil
	}); err != nil {
		return out, err
	}

	if err := c.each(ctx, schemaIndexesSQL, schema, func(rows pgx.Rows) error {
		var (
			oid string
			ix  driver.IndexInfo
			d   ddlIndex
		)
		if err := rows.Scan(&oid, &ix.Name, &ix.Primary, &ix.Unique, &ix.Columns, &ix.SizeBytes, &d.def, &d.backsConstraint, &ix.Scans); err != nil {
			return err
		}
		if p := parts[oid]; p != nil {
			p.info.Indexes = append(p.info.Indexes, ix)
			p.indexes = append(p.indexes, d)
		}
		return nil
	}); err != nil {
		return out, err
	}

	if err := c.each(ctx, schemaForeignKeysSQL, schema, func(rows pgx.Rows) error {
		var fk driver.ForeignKey
		if err := rows.Scan(&fk.Table, &fk.Name, &fk.Columns, &fk.RefSchema, &fk.RefTable, &fk.RefColumns); err != nil {
			return err
		}
		out.ForeignKeys = append(out.ForeignKeys, fk)
		return nil
	}); err != nil {
		return out, err
	}

	for _, oid := range order {
		p := parts[oid]
		p.info.DDL = tableDDL(p)
		out.Tables = append(out.Tables, *p.info)
	}
	return out, nil
}

// each runs a query with the schema name and calls f for every row.
func (c *pgConn) each(ctx context.Context, sql, schema string, f func(pgx.Rows) error) error {
	rows, err := c.conn.Query(ctx, sql, schema)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := f(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// tableDDL writes CREATE TABLE for a table, then CREATE INDEX for indexes
// that no constraint creates. PostgreSQL has no function for a table's DDL,
// so this is assembled from the catalog; constraint and index definitions
// are the server's own.
func tableDDL(p *tableParts) string {
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE TABLE %s (", p.qualified)
	lines := make([]string, 0, len(p.columns)+len(p.constraints))
	for _, col := range p.columns {
		line := col.quoted + " " + col.fullType
		switch {
		case col.identity == "a":
			line += " GENERATED ALWAYS AS IDENTITY"
		case col.identity == "d":
			line += " GENERATED BY DEFAULT AS IDENTITY"
		case col.generated == "s":
			line += " GENERATED ALWAYS AS (" + col.def + ") STORED"
		case col.generated == "v":
			line += " GENERATED ALWAYS AS (" + col.def + ") VIRTUAL"
		case col.def != "":
			line += " DEFAULT " + col.def
		}
		if col.notNull {
			line += " NOT NULL"
		}
		lines = append(lines, line)
	}
	lines = append(lines, p.constraints...)
	for i, line := range lines {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString("\n    ")
		b.WriteString(line)
	}
	b.WriteString("\n)")
	if p.partKey != "" {
		b.WriteString(" PARTITION BY ")
		b.WriteString(p.partKey)
	}
	b.WriteString(";\n")
	for _, ix := range p.indexes {
		if !ix.backsConstraint {
			b.WriteString(ix.def)
			b.WriteString(";\n")
		}
	}
	return b.String()
}
