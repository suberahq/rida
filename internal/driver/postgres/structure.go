package postgres

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/suberahq/rida/internal/driver"
)

const structColumnsSQL = `
SELECT a.attname, pg_catalog.format_type(a.atttypid, a.atttypmod),
       coalesce(pg_catalog.pg_get_expr(d.adbin, d.adrelid), ''), a.attnotnull,
       CASE a.attidentity WHEN 'a' THEN 'always' WHEN 'd' THEN 'by default' ELSE '' END,
       a.attgenerated <> ''
FROM pg_catalog.pg_attribute a
LEFT JOIN pg_catalog.pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
WHERE a.attrelid = $1 AND a.attnum > 0 AND NOT a.attisdropped
ORDER BY a.attnum`

// structKeysSQL lists each column's part in the table's keys and checks.
// NOT NULL constraints (contype 'n', from PostgreSQL 18) show as the
// column's NOT NULL instead.
const structKeysSQL = `
SELECT a.attname, c.contype,
       coalesce(c.confrelid::pg_catalog.regclass::text, ''), coalesce(fa.attname, '')
FROM pg_catalog.pg_constraint c
CROSS JOIN LATERAL unnest(c.conkey) WITH ORDINALITY AS k(attnum, n)
JOIN pg_catalog.pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.attnum
LEFT JOIN pg_catalog.pg_attribute fa ON fa.attrelid = c.confrelid AND fa.attnum = c.confkey[k.n]
WHERE c.conrelid = $1 AND c.contype IN ('p', 'f', 'u', 'c', 'x')
ORDER BY c.contype = 'p' DESC, c.contype, c.conname`

const structIndexesSQL = `
SELECT ic.relname, pg_catalog.pg_get_indexdef(i.indexrelid), i.indisprimary, i.indisunique, i.indisvalid,
       pg_catalog.pg_relation_size(i.indexrelid)
FROM pg_catalog.pg_index i
JOIN pg_catalog.pg_class ic ON ic.oid = i.indexrelid
WHERE i.indrelid = $1
ORDER BY i.indisprimary DESC, ic.relname`

const structConstraintsSQL = `
SELECT conname,
       CASE contype WHEN 'p' THEN 'primary key' WHEN 'f' THEN 'foreign key' WHEN 'u' THEN 'unique'
                    WHEN 'c' THEN 'check' ELSE 'exclusion' END,
       pg_catalog.pg_get_constraintdef(oid), convalidated
FROM pg_catalog.pg_constraint
WHERE conrelid = $1 AND contype IN ('p', 'f', 'u', 'c', 'x')
ORDER BY contype = 'p' DESC, contype, conname`

const structTriggersSQL = `
SELECT tgname, pg_catalog.pg_get_triggerdef(oid), tgenabled <> 'D'
FROM pg_catalog.pg_trigger
WHERE tgrelid = $1 AND NOT tgisinternal
ORDER BY tgname`

// structViewsSQL lists the views that read the table, with each column they
// read; a column of 0 means the whole row.
const structViewsSQL = `
SELECT DISTINCT v.oid::pg_catalog.regclass::text, coalesce(a.attname, '')
FROM pg_catalog.pg_depend d
JOIN pg_catalog.pg_rewrite r ON r.oid = d.objid
JOIN pg_catalog.pg_class v ON v.oid = r.ev_class
LEFT JOIN pg_catalog.pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
WHERE d.classid = 'pg_catalog.pg_rewrite'::pg_catalog.regclass
  AND d.refclassid = 'pg_catalog.pg_class'::pg_catalog.regclass
  AND d.refobjid = $1 AND v.oid <> $1
ORDER BY 1, 2`

func tableOID(o driver.Object) (uint32, error) {
	if o.Kind != driver.KindTable {
		return 0, fmt.Errorf("postgres: only tables have a structure to edit, not a %s", o.Kind)
	}
	oid, err := strconv.ParseUint(o.Ref, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("postgres: bad table reference %q", o.Ref)
	}
	return uint32(oid), nil
}

func (c *pgConn) Structure(ctx context.Context, o driver.Object) (driver.TableStructure, error) {
	oid, err := tableOID(o)
	if err != nil {
		return driver.TableStructure{}, err
	}
	s := driver.TableStructure{
		Columns: []driver.StructColumn{}, Indexes: []driver.StructIndex{},
		Constraints: []driver.StructConstraint{}, Triggers: []driver.StructTrigger{}, Views: []string{},
	}
	byName := map[string]int{}
	rows, err := c.conn.Query(ctx, structColumnsSQL, oid)
	if err != nil {
		return s, err
	}
	for rows.Next() {
		col := driver.StructColumn{Keys: []string{}, Views: []string{}, Choices: []string{}, Checks: []string{}}
		var generated bool
		if err := rows.Scan(&col.Name, &col.Type, &col.Default, &col.NotNull, &col.Identity, &generated); err != nil {
			rows.Close()
			return s, err
		}
		if generated {
			col.Generated, col.Default = col.Default, ""
		}
		byName[col.Name] = len(s.Columns)
		s.Columns = append(s.Columns, col)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return s, err
	}

	rows, err = c.conn.Query(ctx, structKeysSQL, oid)
	if err != nil {
		return s, err
	}
	for rows.Next() {
		var col, kind, refTable, refCol string
		if err := rows.Scan(&col, &kind, &refTable, &refCol); err != nil {
			rows.Close()
			return s, err
		}
		i, ok := byName[col]
		if !ok {
			continue
		}
		key := map[string]string{"p": "pk", "u": "unique", "c": "check", "x": "exclusion"}[kind]
		if kind == "f" {
			key = "fk → " + refTable + "." + refCol
		}
		if !slices.Contains(s.Columns[i].Keys, key) {
			s.Columns[i].Keys = append(s.Columns[i].Keys, key)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return s, err
	}

	if err := c.columnChoices(ctx, oid, &s, byName); err != nil {
		return s, err
	}

	rows, err = c.conn.Query(ctx, structIndexesSQL, oid)
	if err != nil {
		return s, err
	}
	for rows.Next() {
		var ix driver.StructIndex
		if err := rows.Scan(&ix.Name, &ix.Definition, &ix.Primary, &ix.Unique, &ix.Valid, &ix.SizeBytes); err != nil {
			rows.Close()
			return s, err
		}
		s.Indexes = append(s.Indexes, ix)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return s, err
	}

	rows, err = c.conn.Query(ctx, structConstraintsSQL, oid)
	if err != nil {
		return s, err
	}
	for rows.Next() {
		var k driver.StructConstraint
		if err := rows.Scan(&k.Name, &k.Kind, &k.Definition, &k.Validated); err != nil {
			rows.Close()
			return s, err
		}
		s.Constraints = append(s.Constraints, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return s, err
	}

	rows, err = c.conn.Query(ctx, structTriggersSQL, oid)
	if err != nil {
		return s, err
	}
	for rows.Next() {
		var t driver.StructTrigger
		if err := rows.Scan(&t.Name, &t.Definition, &t.Enabled); err != nil {
			rows.Close()
			return s, err
		}
		s.Triggers = append(s.Triggers, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return s, err
	}

	rows, err = c.conn.Query(ctx, structViewsSQL, oid)
	if err != nil {
		return s, err
	}
	for rows.Next() {
		var view, col string
		if err := rows.Scan(&view, &col); err != nil {
			rows.Close()
			return s, err
		}
		if !slices.Contains(s.Views, view) {
			s.Views = append(s.Views, view)
		}
		if i, ok := byName[col]; ok && !slices.Contains(s.Columns[i].Views, view) {
			s.Columns[i].Views = append(s.Columns[i].Views, view)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return s, err
	}

	var reltuples float64
	if err := c.conn.QueryRow(ctx, "SELECT reltuples FROM pg_catalog.pg_class WHERE oid = $1", oid).Scan(&reltuples); err != nil {
		return s, err
	}
	s.RowEstimate = int64(reltuples)
	return s, nil
}

// pgType is a type as the server reads it.
type pgType struct {
	oid    uint32
	typmod int32
	// name is the server's own spelling, as format_type writes it.
	name string
}

// resolveType asks the server what typ means. typ has passed
// driver.ValidTypeName, so it cannot end the cast it is put in.
func (c *pgConn) resolveType(ctx context.Context, typ string) (pgType, error) {
	if !driver.ValidTypeName(typ) {
		return pgType{}, fmt.Errorf("%q is not a type Rida can write", typ)
	}
	rows, err := c.conn.Query(ctx, "SELECT NULL::"+typ, pgx.QueryExecModeSimpleProtocol)
	if err != nil {
		return pgType{}, err
	}
	fd := rows.FieldDescriptions()
	rows.Close()
	if err := rows.Err(); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42704" {
			return pgType{}, fmt.Errorf("PostgreSQL has no type %q", typ)
		}
		return pgType{}, err
	}
	if len(fd) != 1 {
		return pgType{}, fmt.Errorf("%q is not a type", typ)
	}
	t := pgType{oid: fd[0].DataTypeOID, typmod: fd[0].TypeModifier}
	err = c.conn.QueryRow(ctx, "SELECT pg_catalog.format_type($1, $2)", t.oid, t.typmod).Scan(&t.name)
	return t, err
}

// castFor says how a column of type from becomes type to: whether the table
// is rewritten, and whether ALTER TYPE needs a USING clause because no
// automatic cast exists.
func (c *pgConn) castFor(ctx context.Context, from, to pgType) (rewrite, using bool, err error) {
	if from.oid == to.oid {
		return typmodRewrites(from, to), false, nil
	}
	var context, method string
	err = c.conn.QueryRow(ctx,
		"SELECT castcontext::text, castmethod::text FROM pg_catalog.pg_cast WHERE castsource = $1 AND casttarget = $2",
		from.oid, to.oid).Scan(&context, &method)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, true, nil
	}
	if err != nil {
		return false, false, err
	}
	// A binary-coercible cast keeps the stored bytes, unless the new type's
	// length or precision must be checked against every value.
	rewrite = method != "b" || to.typmod != -1
	return rewrite, context == "e", nil
}

const (
	oidNumeric = 1700
	oidVarchar = 1043
	oidVarbit  = 1562
)

// typmodRewrites reports whether changing only the length or precision of
// a type rewrites the table. Loosening varchar, varbit or numeric does not;
// anything else is taken to.
func typmodRewrites(from, to pgType) bool {
	if from.typmod == to.typmod {
		return false
	}
	switch from.oid {
	case oidVarchar, oidVarbit:
		return !(to.typmod == -1 || (from.typmod != -1 && to.typmod >= from.typmod))
	case oidNumeric:
		if to.typmod == -1 {
			return false
		}
		if from.typmod == -1 {
			return true
		}
		fp, fs := (from.typmod-4)>>16, (from.typmod-4)&0xffff
		tp, ts := (to.typmod-4)>>16, (to.typmod-4)&0xffff
		return !(ts == fs && tp >= fp)
	}
	return true
}

// volatileDefault spots defaults that give each row its own value, which
// makes ADD COLUMN fill every row and so rewrite the table.
var volatileDefault = regexp.MustCompile(`(?i)\b(random|clock_timestamp|timeofday|nextval|gen_random_uuid|uuid_generate_v\w*|uuidv4|uuidv7|setseed)\s*\(`)

var serialType = regexp.MustCompile(`(?i)^\s*(small|big)?serial[248]?\s*$`)

func (c *pgConn) PlanStructure(ctx context.Context, o driver.Object, changes []driver.ColumnChange) (driver.StructurePlan, error) {
	if c.conn.PgConn().TxStatus() != 'I' {
		return driver.StructurePlan{}, driver.ErrInTransaction
	}
	cur, err := c.Structure(ctx, o)
	if err != nil {
		return driver.StructurePlan{}, err
	}
	return c.plan(ctx, o, cur, changes)
}

// plan turns changes into statements: drops first, then renames, then one
// ALTER TABLE with every type, default and NOT NULL change and every new
// column, so the table is rewritten at most once.
func (c *pgConn) plan(ctx context.Context, o driver.Object, cur driver.TableStructure, changes []driver.ColumnChange) (driver.StructurePlan, error) {
	p := driver.StructurePlan{Statements: []string{}, Warnings: []string{}}
	cols := map[string]driver.StructColumn{}
	for _, col := range cur.Columns {
		cols[col.Name] = col
	}

	// Names as the table will have them, to catch clashes.
	final := map[string]string{}
	for _, col := range cur.Columns {
		final[col.Name] = col.Name
	}
	var drops, renames, alters []string
	var renameFrom, renameTo []string
	added, changed, dropped := 0, 0, 0
	seen := map[string]bool{}

	quote := func(name string) string { return pgx.Identifier{name}.Sanitize() }
	table := pgx.Identifier{o.Schema, o.Name}.Sanitize()
	if plain(o.Schema) && plain(o.Name) {
		table = o.Schema + "." + o.Name
	}
	ident := func(name string) string {
		if plain(name) {
			return name
		}
		return quote(name)
	}
	rows := cur.RowEstimate

	for _, ch := range changes {
		ch.Name = strings.TrimSpace(ch.Name)
		ch.NewName = strings.TrimSpace(ch.NewName)
		ch.Type = strings.TrimSpace(ch.Type)
		ch.Default = strings.TrimSpace(ch.Default)

		if ch.Name == "" {
			// A new column.
			if ch.Drop {
				continue
			}
			if ch.NewName == "" {
				return p, errors.New("a new column needs a name")
			}
			if ch.Type == "" {
				return p, fmt.Errorf("the new column %s needs a type", ch.NewName)
			}
			if err := checkName(ch.NewName); err != nil {
				return p, err
			}
			def := ""
			if serialType.MatchString(ch.Type) {
				p.Rewrites = true
			} else {
				t, err := c.resolveType(ctx, ch.Type)
				if err != nil {
					return p, err
				}
				ch.Type = t.name
			}
			if ch.Default != "" {
				def = " DEFAULT " + ch.Default
				if volatileDefault.MatchString(ch.Default) {
					p.Rewrites = true
				}
			}
			nn := ""
			if ch.NotNull {
				nn = " NOT NULL"
				if ch.Default == "" && !serialType.MatchString(ch.Type) && rows != 0 {
					p.Warnings = append(p.Warnings, fmt.Sprintf(
						"%s is NOT NULL without a default, so adding it fails unless %s is empty.", ch.NewName, o.Name))
				}
			}
			alters = append(alters, "ADD COLUMN "+ident(ch.NewName)+" "+ch.Type+def+nn)
			if _, clash := final[ch.NewName]; clash || seen[ch.NewName] {
				return p, fmt.Errorf("%s already has a column named %s", o.Name, ch.NewName)
			}
			seen[ch.NewName] = true
			added++
			continue
		}

		col, ok := cols[ch.Name]
		if !ok {
			return p, fmt.Errorf("%s has no column %s; read the structure again", o.Name, ch.Name)
		}
		if ch.Drop {
			drops = append(drops, "DROP COLUMN "+ident(col.Name))
			delete(final, col.Name)
			dropped++
			for _, v := range col.Views {
				p.Warnings = append(p.Warnings, fmt.Sprintf("%s reads %s, so dropping it fails until the view is changed.", v, col.Name))
			}
			if len(col.Keys) > 0 {
				p.Warnings = append(p.Warnings, fmt.Sprintf(
					"Dropping %s also drops what it takes part in: %s.", col.Name, strings.Join(col.Keys, ", ")))
			}
			continue
		}

		name := col.Name
		did := false
		if ch.NewName != "" && ch.NewName != col.Name {
			if err := checkName(ch.NewName); err != nil {
				return p, err
			}
			renameFrom = append(renameFrom, col.Name)
			renameTo = append(renameTo, ch.NewName)
			renames = append(renames, "RENAME COLUMN "+ident(col.Name)+" TO "+ident(ch.NewName))
			delete(final, col.Name)
			name = ch.NewName
			did = true
		}
		if ch.Type != "" && ch.Type != col.Type {
			from, err := c.resolveType(ctx, col.Type)
			if err != nil {
				return p, err
			}
			to, err := c.resolveType(ctx, ch.Type)
			if err != nil {
				return p, err
			}
			if to.name != from.name {
				if col.Identity != "" || col.Generated != "" {
					return p, fmt.Errorf("%s is an identity or generated column; Rida does not change its type", col.Name)
				}
				rewrite, using, err := c.castFor(ctx, from, to)
				if err != nil {
					return p, err
				}
				clause := "ALTER COLUMN " + ident(name) + " TYPE " + to.name
				if using {
					clause += " USING " + ident(name) + "::" + to.name
					p.Warnings = append(p.Warnings, fmt.Sprintf(
						"%s is converted with %s::%s; a value that does not convert stops the change.", name, name, to.name))
				}
				alters = append(alters, clause)
				p.Rewrites = p.Rewrites || rewrite
				for _, v := range col.Views {
					p.Warnings = append(p.Warnings, fmt.Sprintf("%s reads %s, so changing its type fails until the view is changed.", v, col.Name))
				}
				did = true
			}
		}
		if ch.Default != col.Default {
			if col.Identity != "" || col.Generated != "" {
				return p, fmt.Errorf("%s is an identity or generated column; Rida does not change its default", col.Name)
			}
			if ch.Default == "" {
				alters = append(alters, "ALTER COLUMN "+ident(name)+" DROP DEFAULT")
			} else {
				alters = append(alters, "ALTER COLUMN "+ident(name)+" SET DEFAULT "+ch.Default)
			}
			did = true
		}
		if ch.NotNull != col.NotNull {
			if ch.NotNull {
				alters = append(alters, "ALTER COLUMN "+ident(name)+" SET NOT NULL")
				p.Scans = true
				p.Warnings = append(p.Warnings, fmt.Sprintf("Setting %s NOT NULL fails if any row has no value in it.", name))
			} else {
				if slices.Contains(col.Keys, "pk") {
					return p, fmt.Errorf("%s is in the primary key, which needs it NOT NULL", col.Name)
				}
				alters = append(alters, "ALTER COLUMN "+ident(name)+" DROP NOT NULL")
			}
			did = true
		}
		if did {
			changed++
		}
	}

	// Renames run one by one, so a chain such as a→b, b→c works only in
	// the right order and a swap cannot work at all.
	for i, to := range renameTo {
		if _, clash := final[to]; clash {
			return p, fmt.Errorf("%s already has a column named %s", o.Name, to)
		}
		if slices.Contains(renameTo[:i], to) || seen[to] {
			return p, fmt.Errorf("two columns would be named %s", to)
		}
		final[to] = renameFrom[i]
	}

	if len(drops) > 0 {
		p.Statements = append(p.Statements, "ALTER TABLE "+table+"\n  "+strings.Join(drops, ",\n  ")+";")
	}
	for _, r := range renames {
		p.Statements = append(p.Statements, "ALTER TABLE "+table+"\n  "+r+";")
	}
	if len(alters) > 0 {
		p.Statements = append(p.Statements, "ALTER TABLE "+table+"\n  "+strings.Join(alters, ",\n  ")+";")
	}
	if len(p.Statements) == 0 {
		return p, driver.ErrNoChanges
	}
	switch {
	case p.Rewrites:
		p.Lock = "Blocks reads and writes while the table is rewritten"
	case p.Scans:
		p.Lock = "Blocks reads and writes while the table is checked"
	default:
		p.Lock = "Brief, metadata only"
	}
	var parts []string
	for _, x := range []struct {
		n    int
		verb string
	}{{added, "added"}, {changed, "changed"}, {dropped, "dropped"}} {
		if x.n == 1 {
			parts = append(parts, "1 column "+x.verb)
		} else if x.n > 1 {
			parts = append(parts, fmt.Sprintf("%d columns %s", x.n, x.verb))
		}
	}
	p.Summary = strings.Join(parts, ", ")
	return p, nil
}

var plainIdent = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// reserved are the words PostgreSQL does not take as a column name
// unquoted: its reserved and type-or-function keywords.
var reserved = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`all analyse analyze and any array as asc asymmetric authorization binary both
		case cast check collate collation column concurrently constraint create cross current_catalog
		current_date current_role current_schema current_time current_timestamp current_user default
		deferrable desc distinct do else end except false fetch for foreign freeze from full grant group
		having ilike in initially inner intersect into is isnull join lateral leading left like limit
		localtime localtimestamp natural not notnull null offset on only or order outer overlaps placing
		primary references returning right select session_user similar some symmetric system_user table
		tablesample then to trailing true union unique user using variadic verbose when where window with`) {
		reserved[w] = true
	}
}

// plain reports whether name can be written without quotes.
func plain(name string) bool { return plainIdent.MatchString(name) && !reserved[name] }

func checkName(name string) error {
	if len(name) > 63 {
		return fmt.Errorf("%s is longer than PostgreSQL's 63-byte limit for names", name)
	}
	return nil
}

func (c *pgConn) ApplyStructure(ctx context.Context, o driver.Object, changes []driver.ColumnChange, lockWait time.Duration) (driver.StructurePlan, error) {
	if c.conn.PgConn().TxStatus() != 'I' {
		return driver.StructurePlan{}, driver.ErrInTransaction
	}
	p, err := c.PlanStructure(ctx, o, changes)
	if err != nil {
		return p, err
	}
	tx, err := c.conn.Begin(ctx)
	if err != nil {
		return p, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	ms := max(lockWait.Milliseconds(), 1)
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL lock_timeout = '%dms'", ms)); err != nil {
		return p, err
	}
	for _, stmt := range p.Statements {
		// The extended protocol takes one statement, so a default or type
		// cannot smuggle in another.
		if _, err := tx.Exec(ctx, stmt, pgx.QueryExecModeExec); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
				return p, driver.ErrTableBusy
			}
			return p, err
		}
	}
	return p, tx.Commit(ctx)
}
