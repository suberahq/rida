package clickhouse

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/driver/sqlscript"
)

// A backup of a ClickHouse database is a script of statements Rida
// writes over HTTP: the views and dictionaries dropped first, then each
// table dropped, made again from SHOW CREATE and filled with INSERTs of
// the rows the server writes in its own Values format, and last the
// views, materialized views and dictionaries, each after what it reads.
// Names lose their database, so the script restores into any database.
// ClickHouse has no snapshot: each table is read as it is when Rida
// reaches it.

// dumpDone ends a whole dump.
const dumpDone = "Dump completed"

// insertBytes is about how large one INSERT of a dump grows.
var insertBytes = 1 << 20

// dumpObject is a table, view or dictionary of a dump.
type dumpObject struct {
	name, engine, create string
	cols                 []string
}

func (o dumpObject) dictionary() bool { return o.engine == "Dictionary" }
func (o dumpObject) view() bool {
	return o.engine == "View" || o.engine == "MaterializedView" || o.engine == "LiveView" || o.engine == "WindowView"
}

// innerData is a materialized view that keeps its own rows, with no TO
// table: they are dumped from it and inserted into it.
func (o dumpObject) innerData() bool {
	return o.engine == "MaterializedView" && !materializedTo.MatchString(o.create)
}

var materializedTo = regexp.MustCompile("(?is)^CREATE MATERIALIZED VIEW\\s+(?:`(?:[^`\\\\]|\\\\.)*`|\\S+)\\s+TO\\s")

// holdsRows is an engine whose tables hold rows of their own.
func holdsRows(engine string) bool {
	switch engine {
	case "Memory", "Log", "TinyLog", "StripeLog", "Set", "Join", "EmbeddedRocksDB":
		return true
	}
	return strings.HasSuffix(engine, "MergeTree")
}

func (c *chConn) dbName() string {
	if c.database == "" {
		return "default"
	}
	return c.database
}

// unqualify takes the database off the names in a definition, so it
// makes the object in whichever database the script runs in.
func unqualify(def, db string) string {
	alts := "`" + regexp.QuoteMeta(strings.NewReplacer(`\`, `\\`, "`", "\\`").Replace(db)) + "`"
	if plainName.MatchString(db) {
		alts += "|" + regexp.QuoteMeta(db)
	}
	re := regexp.MustCompile("(^|[^\\w.`])(?:" + alts + ")\\.")
	// Only outside string literals: 'db.x' is a value, not a name.
	var b strings.Builder
	for len(def) > 0 {
		i := strings.IndexByte(def, '\'')
		if i < 0 {
			i = len(def)
		}
		b.WriteString(re.ReplaceAllString(def[:i], "$1"))
		def = def[i:]
		if def == "" {
			break
		}
		j := 1
		for j < len(def) && def[j] != '\'' {
			if def[j] == '\\' {
				j++
			}
			j++
		}
		j = min(j+1, len(def))
		b.WriteString(def[:j])
		def = def[j:]
	}
	return b.String()
}

var plainName = regexp.MustCompile(`^[A-Za-z_]\w*$`)

// objects lists the database's tables, views and dictionaries with their
// definitions and the columns an INSERT names.
func (c *chConn) objects(ctx context.Context) ([]dumpObject, error) {
	db := c.dbName()
	rows, err := c.all(ctx, "SELECT name, engine FROM system.tables WHERE database = ? AND NOT is_temporary AND name NOT LIKE '.inner%' ORDER BY name", db)
	if err != nil {
		return nil, err
	}
	cols, err := c.all(ctx, "SELECT table, name FROM system.columns WHERE database = ? AND default_kind NOT IN ('MATERIALIZED', 'ALIAS', 'EPHEMERAL') ORDER BY table, position", db)
	if err != nil {
		return nil, err
	}
	byTable := map[string][]string{}
	for _, r := range cols {
		byTable[*r[0]] = append(byTable[*r[0]], *r[1])
	}
	var out []dumpObject
	for _, r := range rows {
		o := dumpObject{name: *r[0], engine: *r[1], cols: byTable[*r[0]]}
		show := "SHOW CREATE TABLE "
		if o.dictionary() {
			show = "SHOW CREATE DICTIONARY "
		}
		def, err := c.all(ctx, show+dialect{}.QuoteIdent(db)+"."+dialect{}.QuoteIdent(o.name))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", o.name, err)
		}
		if len(def) == 0 || def[0][0] == nil {
			return nil, fmt.Errorf("%s: no definition", o.name)
		}
		if strings.Contains(*def[0][0], "'[HIDDEN]'") {
			return nil, fmt.Errorf("the server hides a password in the definition of %s, so it cannot be made again from a backup; back up chosen tables instead, which leaves it out", o.name)
		}
		o.create = unqualify(*def[0][0], db)
		out = append(out, o)
	}
	return out, nil
}

// dependencyOrder puts each view and dictionary after the others it
// names.
func dependencyOrder(objs []dumpObject) []dumpObject {
	names := map[string]*regexp.Regexp{}
	for _, o := range objs {
		names[o.name] = regexp.MustCompile("(^|[^\\w.])`?" + regexp.QuoteMeta(o.name) + "`?($|[^\\w`])")
	}
	var out []dumpObject
	done := map[string]bool{}
	var visit func(o dumpObject, depth int)
	visit = func(o dumpObject, depth int) {
		if done[o.name] || depth > len(objs) {
			return
		}
		// What follows AS is what the view reads; a dictionary names its
		// source anywhere.
		body := o.create
		if i := strings.Index(body, "\nAS "); i >= 0 {
			body = body[i:]
		}
		for _, d := range objs {
			if d.name != o.name && names[d.name].MatchString(body) {
				visit(d, depth+1)
			}
		}
		if !done[o.name] {
			done[o.name] = true
			out = append(out, o)
		}
	}
	for _, o := range objs {
		visit(o, 0)
	}
	return out
}

// utcSettings make DateTime values without a time zone read and write as
// UTC on both sides of a backup, where the server knows the setting.
func (c *chConn) utcSettings(ctx context.Context) (url.Values, error) {
	r, err := c.all(ctx, "SELECT count() FROM system.settings WHERE name = 'session_timezone'")
	if err != nil {
		return nil, err
	}
	if len(r) == 1 && r[0][0] != nil && *r[0][0] == "1" {
		return url.Values{"session_timezone": {"UTC"}}, nil
	}
	return url.Values{}, nil
}

func (c *chConn) Dump(ctx context.Context, w io.Writer, o driver.DumpOptions, progress func(driver.DumpProgress)) error {
	objs, err := c.objects(ctx)
	if err != nil {
		return err
	}
	var tables, others []dumpObject
	for _, ob := range objs {
		if ob.view() || ob.dictionary() {
			others = append(others, ob)
		} else {
			tables = append(tables, ob)
		}
	}
	if len(o.Tables) > 0 {
		chosen := map[string]bool{}
		for _, t := range o.Tables {
			chosen[strings.TrimPrefix(t, c.dbName()+".")] = true
		}
		tables = slices.DeleteFunc(tables, func(ob dumpObject) bool { return !chosen[ob.name] })
		if len(tables) == 0 {
			return errors.New("none of the chosen tables is in the database")
		}
		others = nil
	}
	others = dependencyOrder(others)
	settings, err := c.utcSettings(ctx)
	if err != nil {
		return err
	}
	q := dialect{}.QuoteIdent

	bw := bufio.NewWriterSize(w, 1<<16)
	fmt.Fprintf(bw, "-- Rida dump of ClickHouse database %s\n-- Server version\t%s\n-- Taken %s\n\n", q(c.dbName()), c.version, time.Now().UTC().Format(time.RFC3339))
	if settings.Has("session_timezone") {
		bw.WriteString("SET session_timezone = 'UTC';\n\n")
	}
	for i := len(others) - 1; i >= 0; i-- {
		if others[i].dictionary() {
			fmt.Fprintf(bw, "DROP DICTIONARY IF EXISTS %s;\n", q(others[i].name))
		} else {
			fmt.Fprintf(bw, "DROP VIEW IF EXISTS %s;\n", q(others[i].name))
		}
	}
	if len(others) > 0 {
		bw.WriteString("\n")
	}
	for i, t := range tables {
		progress(driver.DumpProgress{Table: t.name, Done: i, Total: len(tables)})
		fmt.Fprintf(bw, "DROP TABLE IF EXISTS %s;\n%s;\n", q(t.name), t.create)
		if o.Data && holdsRows(t.engine) && !excluded(t.name, o.ExcludeData) {
			if err := c.dumpRows(ctx, bw, t, settings, func(n int64) {
				progress(driver.DumpProgress{Table: t.name, Done: i, Total: len(tables), Rows: n})
			}); err != nil {
				return fmt.Errorf("%s: %w", t.name, err)
			}
		}
		bw.WriteString("\n")
		if err := bw.Flush(); err != nil {
			return err
		}
	}
	for _, ob := range others {
		fmt.Fprintf(bw, "%s;\n", ob.create)
		if o.Data && ob.innerData() && !excluded(ob.name, o.ExcludeData) {
			if err := c.dumpRows(ctx, bw, ob, settings, func(int64) {}); err != nil {
				return fmt.Errorf("%s: %w", ob.name, err)
			}
		}
	}
	fmt.Fprintf(bw, "\n-- %s on %s\n", dumpDone, time.Now().UTC().Format("2006-01-02 15:04:05"))
	return bw.Flush()
}

// excluded is a table whose rows are left out.
func excluded(name string, patterns []string) bool {
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		if ok, _ := path.Match(p, name); ok || p == name {
			return true
		}
	}
	return false
}

// dumpRows writes a table's rows as INSERTs of about insertBytes each,
// copying the server's Values output and splitting it between rows.
func (c *chConn) dumpRows(ctx context.Context, w *bufio.Writer, t dumpObject, settings url.Values, progress func(int64)) error {
	if len(t.cols) == 0 {
		return nil
	}
	q := dialect{}.QuoteIdent
	names := make([]string, len(t.cols))
	for i, col := range t.cols {
		names[i] = q(col)
	}
	list := strings.Join(names, ", ")
	id := newID()
	resp, err := c.post(ctx, request{
		query:    "SELECT " + list + " FROM " + q(t.name) + " FORMAT Values",
		id:       id,
		settings: settings,
		readOnly: true,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	stop := context.AfterFunc(ctx, func() { c.kill(id) })
	defer stop()
	head := "INSERT INTO " + q(t.name) + " (" + list + ") VALUES "
	r := bufio.NewReaderSize(resp.Body, 64<<10)
	var n int64
	size, depth := 0, 0
	var quote byte
	escaped, open := false, false
	for {
		b, err := r.ReadByte()
		if err == io.EOF {
			break
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if quote != 0 {
			switch {
			case escaped:
				escaped = false
			case b == '\\':
				escaped = true
			case b == quote:
				quote = 0
			}
			w.WriteByte(b)
			size++
			continue
		}
		if depth == 0 {
			switch b {
			case '(':
				if !open {
					w.WriteString(head)
					open, size = true, 0
				}
				n++
			case ',':
				if size >= insertBytes {
					w.WriteString(";\n")
					open = false
					progress(n)
					continue
				}
			case '\n', '\r':
				continue
			default:
				// Not a row: the server reports a failure after rows began.
				rest, _ := io.ReadAll(io.LimitReader(r, 64<<10))
				return parseError(append([]byte{b}, rest...))
			}
		}
		switch b {
		case '\'':
			quote = b
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		}
		w.WriteByte(b)
		size++
	}
	if quote != 0 || depth != 0 {
		return errors.New("the server's rows ended part way through a row")
	}
	if open {
		w.WriteString(";\n")
	}
	progress(n)
	return nil
}

var (
	// dumpTarget is the object a statement of a dump makes, drops or
	// fills, and what follows its name.
	dumpTarget   = regexp.MustCompile("(?is)^(CREATE\\s+(?:OR\\s+REPLACE\\s+)?(TABLE|VIEW|MATERIALIZED\\s+VIEW|DICTIONARY)|DROP\\s+(?:TABLE|VIEW|DICTIONARY)(?:\\s+IF\\s+EXISTS)?|INSERT\\s+INTO)\\s+(`(?:[^`\\\\]|\\\\.)*`|[^\\s(.]+)(\\.?)")
	setStatement = regexp.MustCompile(`(?is)^SET\s+session_timezone\s*=\s*'[^']*'$`)
	serverHeader = regexp.MustCompile(`^Server version\s+(\S+)`)
)

// statementOf reads what a dump statement does: its verb, the kind of
// object it makes, and the object's name. A statement that is not one a
// dump has, or that names another database, is refused with why.
func statementOf(st string) (verb, kind, name, refused string) {
	if setStatement.MatchString(st) {
		return "SET", "", "", ""
	}
	m := dumpTarget.FindStringSubmatch(st)
	if m == nil {
		return "", "", "", fmt.Sprintf("The script runs %s, which a restore does not.", firstWords(st))
	}
	if m[4] != "" {
		return "", "", "", "The script names objects with their database, so it could change another database than the one restored into."
	}
	name = m[3]
	if strings.HasPrefix(name, "`") {
		name = strings.NewReplacer("\\`", "`", "\\\\", "\\").Replace(name[1 : len(name)-1])
	}
	verb = strings.ToUpper(strings.Fields(m[1])[0])
	kind = strings.ToUpper(strings.Join(strings.Fields(m[2]), " "))
	return verb, kind, name, ""
}

// firstWords is the start of a statement, to name it.
func firstWords(st string) string {
	f := strings.Fields(st)
	if len(f) > 3 {
		f = f[:3]
	}
	return strings.Join(f, " ")
}

func (c *chConn) ReadDump(ctx context.Context, r io.Reader) (driver.DumpSummary, error) {
	sum := driver.DumpSummary{Counts: map[string]int{}}
	sc := sqlscript.New(r)
	last := ""
	sc.Comment = func(line string) {
		line = strings.TrimSpace(strings.TrimPrefix(line, "--"))
		if line == "" {
			return
		}
		last = line
		if m := serverHeader.FindStringSubmatch(line); m != nil && sum.From == "" {
			sum.From = m[1]
		}
	}
	at := map[string]int{}
	for {
		if err := ctx.Err(); err != nil {
			return sum, err
		}
		st, err := sc.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return sum, err
		}
		last = ""
		sum.Statements++
		verb, kind, name, why := statementOf(st)
		if why != "" {
			if sum.Problem == "" {
				sum.Problem = why
			}
			continue
		}
		switch {
		case verb == "CREATE" && kind == "TABLE":
			if _, ok := at[name]; !ok {
				at[name] = len(sum.Tables)
				sum.Tables = append(sum.Tables, driver.DumpTable{Name: name})
			}
			sum.Counts["TABLE"]++
		case verb == "CREATE" && kind == "DICTIONARY":
			sum.Counts["DICTIONARY"]++
		case verb == "CREATE":
			sum.Counts["VIEW"]++
		case verb == "INSERT":
			if i, ok := at[name]; ok {
				sum.Tables[i].Rows += sqlscript.Tuples(st)
			}
		}
	}
	sum.Complete = strings.HasPrefix(last, dumpDone)
	return sum, nil
}

func (c *chConn) Load(ctx context.Context, r io.Reader, progress func(driver.LoadProgress)) error {
	c.mu.Lock()
	ro := c.readOnly
	c.mu.Unlock()
	if ro {
		return errors.New("the connection is read-only")
	}
	sc := sqlscript.New(r)
	var p driver.LoadProgress
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		st, err := sc.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		_, _, name, why := statementOf(st)
		if why != "" {
			return fmt.Errorf("statement %d: %s Nothing after it ran.", p.Statements+1, why)
		}
		if err := c.exec(ctx, st); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("statement %d failed: %w", p.Statements+1, err)
		}
		p.Statements++
		if name != "" {
			p.Table = name
		}
		progress(p)
	}
}

func (c *chConn) Database(context.Context) (string, error) { return c.dbName(), nil }

func (c *chConn) Size(ctx context.Context) (int64, error) {
	r, err := c.all(ctx, "SELECT sum(bytes_on_disk) FROM system.parts WHERE database = ? AND active", c.dbName())
	if err != nil || len(r) != 1 || r[0][0] == nil {
		return -1, err
	}
	var n int64
	if _, err := fmt.Sscan(*r[0][0], &n); err != nil {
		return -1, err
	}
	return n, nil
}

// systemDatabases are ClickHouse's own.
var systemDatabases = map[string]bool{"system": true, "INFORMATION_SCHEMA": true, "information_schema": true}

func (c *chConn) Databases(ctx context.Context) ([]string, error) {
	r, err := c.all(ctx, "SELECT name FROM system.databases ORDER BY name")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, row := range r {
		if row[0] != nil && !systemDatabases[*row[0]] {
			out = append(out, *row[0])
		}
	}
	return out, nil
}

func (c *chConn) CreateDatabase(ctx context.Context, name string) error {
	return c.exec(ctx, "CREATE DATABASE "+dialect{}.QuoteIdent(name))
}

func (c *chConn) DropDatabase(ctx context.Context, name string) error {
	return c.exec(ctx, "DROP DATABASE IF EXISTS "+dialect{}.QuoteIdent(name)+" SYNC")
}
