package postgres

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/suberahq/rida/internal/driver"
)

// routineSQL reads a routine's signature and attributes. Argument types
// come from proallargtypes when there are OUT or TABLE arguments, else
// from proargtypes.
const routineSQL = `
SELECT n.nspname, p.proname, p.prokind::text, coalesce(pg_get_function_result(p.oid), ''),
       p.provolatile::text, p.prosecdef, p.proisstrict, pg_get_userbyid(p.proowner),
       coalesce(p.proargnames, '{}'), coalesce(p.proargmodes::text[], '{}'),
       ARRAY(SELECT format_type(t, NULL) FROM unnest(coalesce(p.proallargtypes, p.proargtypes::oid[])) WITH ORDINALITY u(t, i) ORDER BY i),
       ARRAY(SELECT ty.typtype::text FROM unnest(p.proargtypes::oid[]) WITH ORDINALITY u(t, i) JOIN pg_type ty ON ty.oid = u.t ORDER BY i),
       p.pronargdefaults, p.prorettype IN ('trigger'::regtype, 'event_trigger'::regtype),
       l.lanname, CASE WHEN l.lanname IN ('internal', 'c') THEN '' ELSE p.prosrc END
FROM pg_proc p
JOIN pg_namespace n ON n.oid = p.pronamespace
JOIN pg_language l ON l.oid = p.prolang
WHERE p.oid = $1`

// refKindSQL names a pg_class relkind or a pg_proc prokind.
const refKindSQL = `CASE %[1]s WHEN 'r' THEN 'table' WHEN 'p' THEN 'table' WHEN 'v' THEN 'view'
  WHEN 'm' THEN 'materialized view' WHEN 'f' THEN 'foreign table' WHEN 'S' THEN 'sequence' ELSE 'relation' END`

// dependsOnSQL lists what PostgreSQL records a routine as using: tables,
// views, functions and types in user schemas. Only routines with a
// BEGIN ATOMIC body record the tables and functions they use.
var dependsOnSQL = `
SELECT DISTINCT kind, schema, name, detail FROM (
  SELECT ` + fmt.Sprintf(refKindSQL, "c.relkind") + ` AS kind, cn.nspname AS schema, c.relname AS name, '' AS detail
  FROM pg_depend d JOIN pg_class c ON c.oid = d.refobjid JOIN pg_namespace cn ON cn.oid = c.relnamespace
  WHERE d.classid = 'pg_proc'::regclass AND d.objid = $1 AND d.refclassid = 'pg_class'::regclass AND d.deptype = 'n'
  UNION ALL
  SELECT CASE rp.prokind WHEN 'p' THEN 'procedure' ELSE 'function' END, pn.nspname, rp.proname, pg_catalog.oidvectortypes(rp.proargtypes)
  FROM pg_depend d JOIN pg_proc rp ON rp.oid = d.refobjid JOIN pg_namespace pn ON pn.oid = rp.pronamespace
  WHERE d.classid = 'pg_proc'::regclass AND d.objid = $1 AND d.refclassid = 'pg_proc'::regclass AND d.deptype = 'n'
  UNION ALL
  SELECT 'type', tn.nspname, t.typname, ''
  FROM pg_depend d JOIN pg_type t ON t.oid = d.refobjid JOIN pg_namespace tn ON tn.oid = t.typnamespace
  WHERE d.classid = 'pg_proc'::regclass AND d.objid = $1 AND d.refclassid = 'pg_type'::regclass AND d.deptype = 'n'
) x
WHERE schema NOT IN ('pg_catalog', 'information_schema') AND schema NOT LIKE 'pg_toast%'
ORDER BY kind, schema, name`

// usedBySQL lists what PostgreSQL records as using a routine: views,
// triggers, column defaults, constraints, indexes and routines with a
// BEGIN ATOMIC body.
const usedBySQL = `
SELECT DISTINCT kind, schema, name, detail FROM (
  SELECT CASE vc.relkind WHEN 'm' THEN 'materialized view' ELSE 'view' END AS kind, vn.nspname AS schema, vc.relname AS name, '' AS detail
  FROM pg_depend d JOIN pg_rewrite r ON r.oid = d.objid JOIN pg_class vc ON vc.oid = r.ev_class JOIN pg_namespace vn ON vn.oid = vc.relnamespace
  WHERE d.refclassid = 'pg_proc'::regclass AND d.refobjid = $1 AND d.classid = 'pg_rewrite'::regclass
  UNION ALL
  SELECT 'trigger', tn.nspname, tg.tgname, pg_get_triggerdef(tg.oid, true)
  FROM pg_depend d JOIN pg_trigger tg ON tg.oid = d.objid JOIN pg_class tc ON tc.oid = tg.tgrelid JOIN pg_namespace tn ON tn.oid = tc.relnamespace
  WHERE d.refclassid = 'pg_proc'::regclass AND d.refobjid = $1 AND d.classid = 'pg_trigger'::regclass
  UNION ALL
  SELECT 'column default', an.nspname, ac.relname || '.' || a.attname, ''
  FROM pg_depend d JOIN pg_attrdef ad ON ad.oid = d.objid JOIN pg_class ac ON ac.oid = ad.adrelid JOIN pg_namespace an ON an.oid = ac.relnamespace
  JOIN pg_attribute a ON a.attrelid = ad.adrelid AND a.attnum = ad.adnum
  WHERE d.refclassid = 'pg_proc'::regclass AND d.refobjid = $1 AND d.classid = 'pg_attrdef'::regclass
  UNION ALL
  SELECT 'constraint', cn.nspname, co.conname, 'on ' || cc.relname
  FROM pg_depend d JOIN pg_constraint co ON co.oid = d.objid JOIN pg_class cc ON cc.oid = co.conrelid JOIN pg_namespace cn ON cn.oid = cc.relnamespace
  WHERE d.refclassid = 'pg_proc'::regclass AND d.refobjid = $1 AND d.classid = 'pg_constraint'::regclass
  UNION ALL
  SELECT 'index', inn.nspname, ic.relname, 'on ' || tc.relname
  FROM pg_depend d JOIN pg_class ic ON ic.oid = d.objid JOIN pg_index i ON i.indexrelid = ic.oid JOIN pg_class tc ON tc.oid = i.indrelid
  JOIN pg_namespace inn ON inn.oid = ic.relnamespace
  WHERE d.refclassid = 'pg_proc'::regclass AND d.refobjid = $1 AND d.classid = 'pg_class'::regclass AND ic.relkind IN ('i', 'I')
  UNION ALL
  SELECT CASE p.prokind WHEN 'p' THEN 'procedure' ELSE 'function' END, pn.nspname, p.proname, pg_catalog.oidvectortypes(p.proargtypes)
  FROM pg_depend d JOIN pg_proc p ON p.oid = d.objid JOIN pg_namespace pn ON pn.oid = p.pronamespace
  WHERE d.refclassid = 'pg_proc'::regclass AND d.refobjid = $1 AND d.classid = 'pg_proc'::regclass AND p.oid <> $1
) x
ORDER BY kind, schema, name`

// callersSQL finds routines in user schemas whose source calls a name,
// given as a regular expression.
const callersSQL = `
SELECT CASE p.prokind WHEN 'p' THEN 'procedure' ELSE 'function' END, n.nspname, p.proname, pg_catalog.oidvectortypes(p.proargtypes)
FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace JOIN pg_language l ON l.oid = p.prolang
WHERE p.oid <> $1 AND l.lanname NOT IN ('internal', 'c')
  AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg_toast%'
  AND p.prosrc ~* $2
ORDER BY 2, 3
LIMIT 200`

// namedSQL finds the relations and routines in user schemas a source
// names, given its identifiers, lower-cased unless quoted.
var namedSQL = `
SELECT ` + fmt.Sprintf(refKindSQL, "c.relkind") + `, n.nspname, c.relname, ''
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relname = ANY($1) AND c.relkind IN ('r', 'p', 'v', 'm', 'f')
  AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg_toast%'
UNION ALL
SELECT CASE p.prokind WHEN 'p' THEN 'procedure' ELSE 'function' END, n.nspname, p.proname, pg_catalog.oidvectortypes(p.proargtypes)
FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
WHERE p.proname = ANY($2) AND p.oid <> $3 AND p.prokind IN ('f', 'p')
  AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg_toast%'`

const grantsSQL = `
SELECT CASE WHEN a.grantee = 0 THEN 'PUBLIC' ELSE pg_get_userbyid(a.grantee) END, a.privilege_type,
       pg_get_userbyid(a.grantor), a.is_grantable
FROM pg_proc p, aclexplode(coalesce(p.proacl, acldefault('f', p.proowner))) a
WHERE p.oid = $1
ORDER BY 1, 2`

const statsSQL = `
SELECT current_setting('track_functions'), s.calls, s.total_time, s.self_time
FROM (SELECT 1) one LEFT JOIN pg_stat_user_functions s ON s.funcid = $1`

func routineOID(o driver.Object) (uint32, error) {
	if !o.Kind.IsRoutine() {
		return 0, fmt.Errorf("postgres: %s.%s is not a function or procedure", o.Schema, o.Name)
	}
	oid, err := strconv.ParseUint(o.Ref, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("postgres: bad function reference %q", o.Ref)
	}
	return uint32(oid), nil
}

// routineHead is what routineSQL reads.
type routineHead struct {
	schema, name, kind, returns, volatility, owner, language, source string
	definer, strict, trigger                                         bool
	argNames, argModes, argTypes, inTypeKinds                        []string
	nDefaults                                                        int16
}

func (c *pgConn) routineHead(ctx context.Context, oid uint32, o driver.Object) (routineHead, error) {
	var h routineHead
	err := c.conn.QueryRow(ctx, routineSQL, oid).Scan(
		&h.schema, &h.name, &h.kind, &h.returns, &h.volatility, &h.definer, &h.strict, &h.owner,
		&h.argNames, &h.argModes, &h.argTypes, &h.inTypeKinds, &h.nDefaults, &h.trigger, &h.language, &h.source)
	if err == pgx.ErrNoRows {
		return h, fmt.Errorf("postgres: %s.%s no longer exists", o.Schema, o.Name)
	}
	return h, err
}

// args pairs the argument names, modes and types, and marks the inputs
// that have defaults: the last nDefaults of them.
func (h routineHead) args() []driver.RoutineArg {
	modes := map[string]string{"i": "in", "o": "out", "b": "inout", "v": "variadic", "t": "table"}
	out := make([]driver.RoutineArg, len(h.argTypes))
	inputs := 0
	for i, t := range h.argTypes {
		a := driver.RoutineArg{Type: t, Mode: "in"}
		if i < len(h.argNames) {
			a.Name = h.argNames[i]
		}
		if i < len(h.argModes) {
			a.Mode = modes[h.argModes[i]]
		}
		if a.Input() {
			inputs++
		}
		out[i] = a
	}
	seen := 0
	for i := range out {
		if out[i].Input() {
			seen++
			out[i].HasDefault = seen > inputs-int(h.nDefaults)
		}
	}
	return out
}

func (h routineHead) callable() bool {
	// Pseudo-types such as anyelement cannot take a value cast from text.
	return h.kind == "f" && !h.trigger && !slices.Contains(h.inTypeKinds, "p")
}

func (c *pgConn) Routine(ctx context.Context, o driver.Object) (driver.RoutineInfo, error) {
	oid, err := routineOID(o)
	if err != nil {
		return driver.RoutineInfo{}, err
	}
	h, err := c.routineHead(ctx, oid, o)
	if err != nil {
		return driver.RoutineInfo{}, err
	}
	info := driver.RoutineInfo{
		Args:       h.args(),
		Returns:    h.returns,
		Volatility: map[string]string{"i": "immutable", "s": "stable", "v": "volatile"}[h.volatility],
		Security:   "invoker",
		Strict:     h.strict,
		Owner:      h.owner,
		Callable:   h.callable(),
		DependsOn:  []driver.RoutineRef{},
		UsedBy:     []driver.RoutineRef{},
		Grants:     []driver.Grant{},
		DependsNote: "PostgreSQL records what a routine uses only for SQL bodies written with BEGIN ATOMIC. " +
			"Other names come from reading the source, which can mistake a variable or column for a table of the same name.",
		UsedByNote: "Views, triggers, defaults, constraints and indexes are recorded by PostgreSQL. " +
			"Routines that call it are found by its name in their source; dynamic SQL is missed.",
	}
	if h.definer {
		info.Security = "definer"
	}
	if h.kind == "p" {
		info.Returns = ""
	}

	if info.DependsOn, err = c.refs(ctx, dependsOnSQL, oid); err != nil {
		return info, err
	}
	named, err := c.namedIn(ctx, oid, h)
	if err != nil {
		return info, err
	}
	info.DependsOn = mergeRefs(info.DependsOn, named)

	if info.UsedBy, err = c.refs(ctx, usedBySQL, oid); err != nil {
		return info, err
	}
	callers, err := c.refs(ctx, callersSQL, oid, `\m`+regexp.QuoteMeta(h.name)+`\s*\(`)
	if err != nil {
		return info, err
	}
	for i := range callers {
		callers[i].FromSource = true
	}
	info.UsedBy = mergeRefs(info.UsedBy, callers)

	rows, err := c.conn.Query(ctx, grantsSQL, oid)
	if err != nil {
		return info, err
	}
	for rows.Next() {
		var g driver.Grant
		if err := rows.Scan(&g.Grantee, &g.Privilege, &g.Grantor, &g.Grantable); err != nil {
			rows.Close()
			return info, err
		}
		info.Grants = append(info.Grants, g)
	}
	if err := rows.Err(); err != nil {
		return info, err
	}

	var (
		track             string
		calls             *int64
		totalMs, selfMsec *float64
	)
	if err := c.conn.QueryRow(ctx, statsSQL, oid).Scan(&track, &calls, &totalMs, &selfMsec); err != nil {
		return info, err
	}
	switch {
	case calls != nil:
		info.Stats = &driver.CallStats{Calls: *calls, TotalMs: *totalMs, SelfMs: *selfMsec}
	case track == "none":
		info.StatsNote = "Calls are not counted: track_functions is off on this server."
	case track == "pl" && (h.language == "sql" || h.language == "internal" || h.language == "c"):
		info.StatsNote = "Calls are not counted: track_functions is pl, which counts procedural-language functions only."
	default:
		info.StatsNote = "No calls since statistics were last reset."
	}
	return info, nil
}

// refs runs a query that returns kind, schema, name and detail.
func (c *pgConn) refs(ctx context.Context, sql string, args ...any) ([]driver.RoutineRef, error) {
	rows, err := c.conn.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []driver.RoutineRef{}
	for rows.Next() {
		var r driver.RoutineRef
		if err := rows.Scan(&r.Kind, &r.Schema, &r.Name, &r.Detail); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// namedIn finds the tables, views and routines a routine's source names.
// A name in more than one schema is taken from the routine's own schema,
// then public; one that is still ambiguous is left out.
func (c *pgConn) namedIn(ctx context.Context, oid uint32, h routineHead) ([]driver.RoutineRef, error) {
	rels, funcs := sourceNames(h.source)
	for _, a := range h.argNames {
		delete(rels, strings.ToLower(a))
	}
	if len(rels) == 0 && len(funcs) == 0 {
		return nil, nil
	}
	found, err := c.refs(ctx, namedSQL, keys(rels), keys(funcs), oid)
	if err != nil {
		return nil, err
	}
	// Group candidates by name and kind family, then pick one schema.
	type key struct{ name, family string }
	groups := map[key][]driver.RoutineRef{}
	var order []key
	for _, r := range found {
		fam := "rel"
		if r.Kind == "function" || r.Kind == "procedure" {
			fam = "fn"
		}
		k := key{r.Name, fam}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], r)
	}
	var out []driver.RoutineRef
	for _, k := range order {
		cands := groups[k]
		var qualified map[string]bool
		if k.family == "rel" {
			qualified = rels[k.name]
		} else {
			qualified = funcs[k.name]
		}
		var pick []driver.RoutineRef
		for _, r := range cands {
			if qualified[r.Schema] {
				pick = append(pick, r)
			}
		}
		if len(pick) == 0 && qualified[""] {
			for _, schema := range []string{h.schema, "public"} {
				for _, r := range cands {
					if r.Schema == schema {
						pick = append(pick, r)
					}
				}
				if len(pick) > 0 {
					break
				}
			}
			if len(pick) == 0 && len(uniqueSchemas(cands)) == 1 {
				pick = cands
			}
		}
		for _, r := range pick {
			r.FromSource = true
			out = append(out, r)
		}
	}
	return out, nil
}

func uniqueSchemas(rs []driver.RoutineRef) map[string]bool {
	m := map[string]bool{}
	for _, r := range rs {
		m[r.Schema] = true
	}
	return m
}

func keys(m map[string]map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// mergeRefs adds the refs in more that are not already in base, by kind,
// schema and name.
func mergeRefs(base, more []driver.RoutineRef) []driver.RoutineRef {
	seen := map[string]bool{}
	for _, r := range base {
		seen[r.Kind+"\x00"+r.Schema+"\x00"+r.Name] = true
	}
	for _, r := range more {
		k := r.Kind + "\x00" + r.Schema + "\x00" + r.Name
		if !seen[k] {
			seen[k] = true
			base = append(base, r)
		}
	}
	return base
}

var (
	// sourceSkip matches what names cannot appear in: comments, string
	// literals and dollar-quoted strings.
	sourceSkip = regexp.MustCompile(`(?s)--[^\n]*|/\*.*?\*/|'(?:[^']|'')*'|\$([A-Za-z_]*)\$.*?\$[A-Za-z_]*\$`)
	// sourceName matches a name, optionally schema-qualified, and whether a
	// parenthesis follows it.
	sourceName = regexp.MustCompile(`((?:"[^"]+"|[A-Za-z_][A-Za-z0-9_$]*)\s*\.\s*)?("[^"]+"|[A-Za-z_][A-Za-z0-9_$]*)(\s*\()?`)
)

// sourceNames finds the names in SQL source: those followed by a
// parenthesis as possible routines, the rest as possible relations. Each
// maps to the schemas it was qualified with, "" for unqualified.
func sourceNames(src string) (rels, funcs map[string]map[string]bool) {
	rels, funcs = map[string]map[string]bool{}, map[string]map[string]bool{}
	clean := sourceSkip.ReplaceAllString(src, " ")
	for _, m := range sourceName.FindAllStringSubmatch(clean, -1) {
		schema := ""
		if m[1] != "" {
			schema = ident(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(m[1]), ".")))
		}
		name := ident(m[2])
		target := rels
		if m[3] != "" {
			target = funcs
		}
		if target[name] == nil {
			target[name] = map[string]bool{}
		}
		target[name][schema] = true
	}
	return rels, funcs
}

// ident is a name as PostgreSQL stores it: unquoted names fold to lower case.
func ident(s string) string {
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) && len(s) >= 2 {
		return strings.ReplaceAll(s[1:len(s)-1], `""`, `"`)
	}
	return strings.ToLower(s)
}

// tryTimeout limits how long TryRoutine lets a function run.
const tryTimeout = "5s"

func (c *pgConn) TryRoutine(ctx context.Context, o driver.Object, args []*string, maxRows int) (driver.TryResult, error) {
	oid, err := routineOID(o)
	if err != nil {
		return driver.TryResult{}, err
	}
	if c.conn.PgConn().TxStatus() != 'I' {
		return driver.TryResult{}, driver.ErrInTransaction
	}
	h, err := c.routineHead(ctx, oid, o)
	if err != nil {
		return driver.TryResult{}, err
	}
	if !h.callable() {
		return driver.TryResult{}, driver.ErrNotCallable
	}
	call, params, err := callSQL(h, args)
	if err != nil {
		return driver.TryResult{}, err
	}
	sql := fmt.Sprintf("SELECT * FROM %s LIMIT %d", call, maxRows+1)

	tx, err := c.conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return driver.TryResult{}, err
	}
	// Whatever the function did, it is undone.
	defer tx.Rollback(context.WithoutCancel(ctx))
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '"+tryTimeout+"'"); err != nil {
		return driver.TryResult{}, err
	}
	start := time.Now()
	rows, err := tx.Query(ctx, sql, append([]any{textResults}, params...)...)
	if err != nil {
		return driver.TryResult{}, err
	}
	defer rows.Close()
	res := driver.TryResult{Columns: columns(c.conn, rows.FieldDescriptions()), Rows: [][]*string{}}
	for rows.Next() {
		if len(res.Rows) == maxRows {
			res.Truncated = true
			break
		}
		raw := rows.RawValues()
		row := make([]*string, len(raw))
		for i, v := range raw {
			if v != nil {
				s := string(v)
				row[i] = &s
			}
		}
		res.Rows = append(res.Rows, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return driver.TryResult{}, err
	}
	res.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000
	return res, nil
}

// callSQL writes a call of the routine with a bound, cast parameter per
// argument given. Trailing nil arguments that have defaults are left out,
// so the defaults apply.
func callSQL(h routineHead, args []*string) (string, []any, error) {
	var inputs []driver.RoutineArg
	for _, a := range h.args() {
		if a.Input() {
			inputs = append(inputs, a)
		}
	}
	if len(args) > len(inputs) {
		return "", nil, fmt.Errorf("postgres: %s takes %d arguments, not %d", h.name, len(inputs), len(args))
	}
	n := len(args)
	for n > 0 && args[n-1] == nil && inputs[n-1].HasDefault {
		n--
	}
	for i := n; i < len(inputs); i++ {
		if !inputs[i].HasDefault {
			return "", nil, fmt.Errorf("postgres: argument %d of %s has no default; give a value", i+1, h.name)
		}
	}
	var parts []string
	params := make([]any, n)
	for i := 0; i < n; i++ {
		p := fmt.Sprintf("$%d::%s", i+1, inputs[i].Type)
		if inputs[i].Mode == "variadic" {
			p = "VARIADIC " + p
		}
		parts = append(parts, p)
		if args[i] != nil {
			params[i] = *args[i]
		}
	}
	return pgx.Identifier{h.schema, h.name}.Sanitize() + "(" + strings.Join(parts, ", ") + ")", params, nil
}
