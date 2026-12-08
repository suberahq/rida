package postgres

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/suberahq/rida/internal/driver"
)

// notExtension leaves out what an extension created; alias is the
// object's catalog row and class its catalog.
func notExtension(alias, class string) string {
	return ` NOT EXISTS (SELECT 1 FROM pg_catalog.pg_depend d WHERE d.classid = '` + class +
		`'::regclass AND d.objid = ` + alias + `.oid AND d.deptype = 'e')`
}

var catalogRelationsSQL = `
SELECT c.relname, c.relkind::text, pg_catalog.pg_get_userbyid(c.relowner),
       coalesce(pg_catalog.obj_description(c.oid, 'pg_class'), ''),
       CASE WHEN c.reltuples < 0 THEN -1 ELSE c.reltuples::bigint END,
       CASE WHEN c.relkind IN ('r', 'm') THEN pg_catalog.pg_total_relation_size(c.oid) ELSE 0 END,
       CASE WHEN c.relkind IN ('v', 'm') THEN coalesce(pg_catalog.pg_get_viewdef(c.oid, true), '') ELSE '' END
FROM pg_catalog.pg_class c
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = $1 AND c.relkind IN ('r', 'p', 'v', 'm') AND NOT c.relispartition
  AND` + notExtension("c", "pg_catalog.pg_class") + `
ORDER BY c.relname`

var catalogRoutinesSQL = `
SELECT p.proname, pg_catalog.oidvectortypes(p.proargtypes), p.prokind::text, l.lanname,
       CASE WHEN p.prokind = 'p' THEN '' ELSE coalesce(pg_catalog.pg_get_function_result(p.oid), '') END,
       pg_catalog.pg_get_userbyid(p.proowner), coalesce(pg_catalog.obj_description(p.oid, 'pg_proc'), ''),
       p.prosecdef, p.provolatile::text
FROM pg_catalog.pg_proc p
JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
JOIN pg_catalog.pg_language l ON l.oid = p.prolang
WHERE n.nspname = $1 AND p.prokind IN ('f', 'p')
  AND` + notExtension("p", "pg_catalog.pg_proc") + `
ORDER BY p.proname, 2`

// The column a sequence numbers: serial columns depend on it
// automatically ('a'), identity columns internally ('i').
var catalogSequencesSQL = `
SELECT c.relname, pg_catalog.format_type(s.seqtypid, NULL), pg_catalog.pg_get_userbyid(c.relowner),
       s.seqstart, s.seqincrement, s.seqmin, s.seqmax, s.seqcycle, ps.last_value,
       coalesce((SELECT t.relname || '.' || a.attname
                 FROM pg_catalog.pg_depend d
                 JOIN pg_catalog.pg_class t ON t.oid = d.refobjid
                 JOIN pg_catalog.pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
                 WHERE d.classid = 'pg_catalog.pg_class'::regclass AND d.objid = c.oid
                   AND d.refclassid = 'pg_catalog.pg_class'::regclass AND d.deptype IN ('a', 'i')
                 LIMIT 1), '')
FROM pg_catalog.pg_sequence s
JOIN pg_catalog.pg_class c ON c.oid = s.seqrelid
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
LEFT JOIN pg_catalog.pg_sequences ps ON ps.schemaname = n.nspname AND ps.sequencename = c.relname
WHERE n.nspname = $1
  AND` + notExtension("c", "pg_catalog.pg_class") + `
ORDER BY c.relname`

// Composite types are listed only when made on their own: every table and
// view has one too.
var catalogTypesSQL = `
SELECT t.typname, t.typtype::text, pg_catalog.pg_get_userbyid(t.typowner),
       coalesce(pg_catalog.obj_description(t.oid, 'pg_type'), ''),
       CASE WHEN t.typtype = 'e'
            THEN ARRAY(SELECT e.enumlabel::text FROM pg_catalog.pg_enum e WHERE e.enumtypid = t.oid ORDER BY e.enumsortorder)
            ELSE '{}'::text[] END,
       coalesce(CASE t.typtype
         WHEN 'd' THEN pg_catalog.format_type(t.typbasetype, t.typtypmod)
                       || CASE WHEN t.typnotnull THEN ' NOT NULL' ELSE '' END
                       || coalesce(' DEFAULT ' || t.typdefault, '')
                       || coalesce((SELECT string_agg(' ' || pg_catalog.pg_get_constraintdef(k.oid), '' ORDER BY k.conname)
                                    FROM pg_catalog.pg_constraint k WHERE k.contypid = t.oid AND k.contype = 'c'), '')
         WHEN 'c' THEN (SELECT string_agg(pg_catalog.quote_ident(a.attname) || ' ' || pg_catalog.format_type(a.atttypid, a.atttypmod), ', ' ORDER BY a.attnum)
                        FROM pg_catalog.pg_attribute a WHERE a.attrelid = t.typrelid AND a.attnum > 0 AND NOT a.attisdropped)
         WHEN 'r' THEN (SELECT 'range of ' || pg_catalog.format_type(r.rngsubtype, NULL) FROM pg_catalog.pg_range r WHERE r.rngtypid = t.oid)
       END, '')
FROM pg_catalog.pg_type t
JOIN pg_catalog.pg_namespace n ON n.oid = t.typnamespace
WHERE n.nspname = $1 AND t.typtype IN ('e', 'd', 'c', 'r')
  AND (t.typtype <> 'c' OR (SELECT c.relkind FROM pg_catalog.pg_class c WHERE c.oid = t.typrelid) = 'c')
  AND` + notExtension("t", "pg_catalog.pg_type") + `
ORDER BY t.typname`

// The server's own roles (pg_read_all_data and the like) are left out.
const catalogRolesSQL = `
SELECT r.rolname, r.rolcanlogin, r.rolsuper, r.rolcreatedb, r.rolcreaterole, r.rolreplication, r.rolbypassrls,
       r.rolconnlimit, coalesce(to_char(r.rolvaliduntil AT TIME ZONE 'UTC', 'YYYY-MM-DD'), ''),
       ARRAY(SELECT g.rolname::text FROM pg_catalog.pg_auth_members m JOIN pg_catalog.pg_roles g ON g.oid = m.roleid
             WHERE m.member = r.oid ORDER BY 1)
FROM pg_catalog.pg_roles r
WHERE r.rolname NOT LIKE 'pg\_%'
ORDER BY r.rolname`

const catalogExtensionsSQL = `
SELECT e.extname, e.extversion, n.nspname, coalesce(pg_catalog.obj_description(e.oid, 'pg_extension'), '')
FROM pg_catalog.pg_extension e
JOIN pg_catalog.pg_namespace n ON n.oid = e.extnamespace
ORDER BY e.extname`

const catalogSchemasSQL = `
SELECT n.nspname, pg_catalog.pg_get_userbyid(n.nspowner), coalesce(pg_catalog.obj_description(n.oid, 'pg_namespace'), ''),
       (SELECT count(*) FROM pg_catalog.pg_class c WHERE c.relnamespace = n.oid AND c.relkind IN ('r', 'p') AND NOT c.relispartition),
       (SELECT count(*) FROM pg_catalog.pg_class c WHERE c.relnamespace = n.oid AND c.relkind IN ('v', 'm')),
       (SELECT count(*) FROM pg_catalog.pg_proc p WHERE p.pronamespace = n.oid AND p.prokind IN ('f', 'p')),
       pg_catalog.has_schema_privilege(n.oid, 'USAGE')
FROM pg_catalog.pg_namespace n
WHERE n.nspname NOT LIKE 'pg\_%' AND n.nspname <> 'information_schema'
ORDER BY n.nspname`

func (c *pgConn) Catalog(ctx context.Context, schema string) (driver.Catalog, error) {
	out := driver.Catalog{
		Relations: []driver.CatalogRelation{}, Routines: []driver.CatalogRoutine{}, Sequences: []driver.CatalogSequence{},
		Types: []driver.CatalogType{}, Roles: []driver.CatalogRole{}, Extensions: []driver.CatalogExtension{},
		Schemas: []driver.CatalogSchema{},
	}
	if err := c.conn.QueryRow(ctx, `SELECT current_user`).Scan(&out.CurrentRole); err != nil {
		return out, err
	}
	steps := []struct {
		sql  string
		args []any
		scan func(pgx.Rows) error
	}{
		{catalogRelationsSQL, []any{schema}, func(r pgx.Rows) error {
			var x driver.CatalogRelation
			var kind string
			if err := r.Scan(&x.Name, &kind, &x.Owner, &x.Comment, &x.RowEstimate, &x.Bytes, &x.Definition); err != nil {
				return err
			}
			x.Kind = objectKind(kind)
			if x.Kind != driver.KindTable {
				x.RowEstimate = -1
				prefix := "CREATE VIEW "
				if x.Kind == driver.KindMaterializedView {
					prefix = "CREATE MATERIALIZED VIEW "
				}
				x.Definition = prefix + sqlName(schema) + "." + sqlName(x.Name) + " AS\n" + x.Definition
			}
			out.Relations = append(out.Relations, x)
			return nil
		}},
		{catalogRoutinesSQL, []any{schema}, func(r pgx.Rows) error {
			var x driver.CatalogRoutine
			var kind, vol string
			if err := r.Scan(&x.Name, &x.Signature, &kind, &x.Language, &x.Returns, &x.Owner, &x.Comment,
				&x.SecurityDefiner, &vol); err != nil {
				return err
			}
			x.Kind = driver.KindFunction
			if kind == "p" {
				x.Kind = driver.KindProcedure
			}
			x.Volatility = map[string]string{"i": "immutable", "s": "stable", "v": "volatile"}[vol]
			out.Routines = append(out.Routines, x)
			return nil
		}},
		{catalogSequencesSQL, []any{schema}, func(r pgx.Rows) error {
			var x driver.CatalogSequence
			if err := r.Scan(&x.Name, &x.Type, &x.Owner, &x.Start, &x.Increment, &x.Min, &x.Max, &x.Cycle, &x.Last,
				&x.OwnedBy); err != nil {
				return err
			}
			out.Sequences = append(out.Sequences, x)
			return nil
		}},
		{catalogTypesSQL, []any{schema}, func(r pgx.Rows) error {
			var x driver.CatalogType
			var kind string
			if err := r.Scan(&x.Name, &kind, &x.Owner, &x.Comment, &x.Labels, &x.Definition); err != nil {
				return err
			}
			x.Kind = map[string]string{"e": "enum", "d": "domain", "c": "composite", "r": "range"}[kind]
			if x.Labels == nil {
				x.Labels = []string{}
			}
			out.Types = append(out.Types, x)
			return nil
		}},
		{catalogRolesSQL, nil, func(r pgx.Rows) error {
			var x driver.CatalogRole
			if err := r.Scan(&x.Name, &x.Login, &x.Superuser, &x.CreateDB, &x.CreateRole, &x.Replication, &x.BypassRLS,
				&x.ConnLimit, &x.ValidUntil, &x.MemberOf); err != nil {
				return err
			}
			if x.MemberOf == nil {
				x.MemberOf = []string{}
			}
			out.Roles = append(out.Roles, x)
			return nil
		}},
		{catalogExtensionsSQL, nil, func(r pgx.Rows) error {
			var x driver.CatalogExtension
			if err := r.Scan(&x.Name, &x.Version, &x.Schema, &x.Comment); err != nil {
				return err
			}
			out.Extensions = append(out.Extensions, x)
			return nil
		}},
		{catalogSchemasSQL, nil, func(r pgx.Rows) error {
			var x driver.CatalogSchema
			if err := r.Scan(&x.Name, &x.Owner, &x.Comment, &x.Tables, &x.Views, &x.Routines, &x.Usable); err != nil {
				return err
			}
			out.Schemas = append(out.Schemas, x)
			return nil
		}},
	}
	for _, s := range steps {
		rows, err := c.conn.Query(ctx, s.sql, s.args...)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			if err := s.scan(rows); err != nil {
				rows.Close()
				return out, err
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return out, err
		}
	}
	return out, nil
}

// roleAccessSQL asks for each table and view what the role may do,
// counting the rights of the roles it belongs to. A right on some columns
// only shows through has_any_column_privilege.
const roleAccessSQL = `
SELECT c.relname, c.relkind::text,
       pg_catalog.has_table_privilege($2, c.oid, 'SELECT'), pg_catalog.has_any_column_privilege($2, c.oid, 'SELECT'),
       pg_catalog.has_table_privilege($2, c.oid, 'INSERT'), pg_catalog.has_any_column_privilege($2, c.oid, 'INSERT'),
       pg_catalog.has_table_privilege($2, c.oid, 'UPDATE'), pg_catalog.has_any_column_privilege($2, c.oid, 'UPDATE'),
       pg_catalog.has_table_privilege($2, c.oid, 'DELETE'),
       pg_catalog.has_table_privilege($2, c.oid, 'TRUNCATE')
FROM pg_catalog.pg_class c
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = $1 AND c.relkind IN ('r', 'p', 'v', 'm') AND NOT c.relispartition
ORDER BY c.relname`

func (c *pgConn) RoleAccess(ctx context.Context, schema, role string) (driver.RoleAccess, error) {
	out := driver.RoleAccess{Role: role, Tables: []driver.TableAccess{}}
	var db string
	err := c.conn.QueryRow(ctx, `
SELECT r.rolsuper, pg_catalog.has_schema_privilege(r.oid, $1, 'USAGE'), pg_catalog.has_schema_privilege(r.oid, $1, 'CREATE'),
       pg_catalog.current_database()
FROM pg_catalog.pg_roles r WHERE r.rolname = $2`, schema, role).Scan(&out.Superuser, &out.Usage, &out.Create, &db)
	if err == pgx.ErrNoRows {
		return out, fmt.Errorf("there is no role %s", role)
	}
	if err != nil {
		return out, err
	}
	rows, err := c.conn.Query(ctx, roleAccessSQL, schema, role)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var t driver.TableAccess
		var kind string
		var sel, selCols, ins, insCols, upd, updCols, del, trunc bool
		if err := rows.Scan(&t.Name, &kind, &sel, &selCols, &ins, &insCols, &upd, &updCols, &del, &trunc); err != nil {
			return out, err
		}
		t.Kind = objectKind(kind)
		t.Select, t.Insert, t.Update = access(sel, selCols), access(ins, insCols), access(upd, updCols)
		t.Delete, t.Truncate = access(del, false), access(trunc, false)
		out.Tables = append(out.Tables, t)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	out.Grants = roleGrants(schema, out)
	out.ReadOnlyDraft = readOnlyDraft(db, schema, role+"_readonly")
	return out, nil
}

func access(all, some bool) driver.Access {
	switch {
	case all:
		return driver.AccessAll
	case some:
		return driver.AccessColumns
	}
	return driver.AccessNone
}

// roleGrants writes the role's rights on the schema's tables as GRANT
// statements. Rights on some columns only are noted, since which columns
// is not known here.
func roleGrants(schema string, a driver.RoleAccess) string {
	who := sqlName(a.Role)
	var b strings.Builder
	fmt.Fprintf(&b, "-- What %s may do on the tables in %s, as grants.\n", a.Role, schema)
	if a.Superuser {
		fmt.Fprintf(&b, "-- %s is a superuser: it may do anything, and no grant changes that.\n", a.Role)
		return b.String()
	}
	if a.Usage {
		fmt.Fprintf(&b, "GRANT USAGE ON SCHEMA %s TO %s;\n", sqlName(schema), who)
	}
	if a.Create {
		fmt.Fprintf(&b, "GRANT CREATE ON SCHEMA %s TO %s;\n", sqlName(schema), who)
	}
	for _, t := range a.Tables {
		var all, some []string
		for _, p := range []struct {
			name string
			a    driver.Access
		}{{"SELECT", t.Select}, {"INSERT", t.Insert}, {"UPDATE", t.Update}, {"DELETE", t.Delete}, {"TRUNCATE", t.Truncate}} {
			switch p.a {
			case driver.AccessAll:
				all = append(all, p.name)
			case driver.AccessColumns:
				some = append(some, p.name)
			}
		}
		name := sqlName(schema) + "." + sqlName(t.Name)
		if len(all) > 0 {
			fmt.Fprintf(&b, "GRANT %s ON %s TO %s;\n", strings.Join(all, ", "), name, who)
		}
		if len(some) > 0 {
			fmt.Fprintf(&b, "-- Also %s on some columns of %s.\n", strings.Join(some, ", "), name)
		}
	}
	return b.String()
}

// readOnlyDraft writes statements that make a role that may read the
// schema's tables, now and later, and change nothing.
func readOnlyDraft(db, schema, role string) string {
	who, s := sqlName(role), sqlName(schema)
	return fmt.Sprintf(`-- A role that may read the tables in %[1]s and change nothing.
-- Review it, then run it as a role that may create roles.
CREATE ROLE %[2]s LOGIN;
GRANT CONNECT ON DATABASE %[3]s TO %[2]s;
GRANT USAGE ON SCHEMA %[4]s TO %[2]s;
GRANT SELECT ON ALL TABLES IN SCHEMA %[4]s TO %[2]s;
-- Tables the role running this creates later, too.
ALTER DEFAULT PRIVILEGES IN SCHEMA %[4]s GRANT SELECT ON TABLES TO %[2]s;
-- Then give it a password; Rida keeps passwords out of its history.
-- ALTER ROLE %[2]s PASSWORD '…';
`, schema, who, sqlName(db), s)
}
