package mysql

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// A backup of a MySQL database is a script Rida writes over the
// connection, as mysqldump --single-transaction would: one transaction
// with a consistent snapshot, so InnoDB tables are seen as they were at
// one moment, without locking anyone out. Times are written in UTC, and
// every object's DEFINER is left out, so whoever restores it owns it.

// dumpDone ends a whole dump; mysqldump ends its dumps with the same.
const dumpDone = "Dump completed"

// insertBytes is about how long one INSERT of a dump grows.
const insertBytes = 1 << 20

var definer = regexp.MustCompile("(?i)\\s+DEFINER\\s*=\\s*(`[^`]*`|'[^']*'|[^\\s@]+)@(`[^`]*`|'[^']*'|[^\\s]+)")

func (c *mysqlConn) Dump(ctx context.Context, w io.Writer, o driver.DumpOptions, progress func(driver.DumpProgress)) (err error) {
	var db string
	if err := c.queryRow(ctx, "SELECT IFNULL(DATABASE(), '')", nil, &db); err != nil {
		return err
	}
	if db == "" {
		return errors.New("choose a database for this connection to back up")
	}
	for _, q := range []string{
		"SET SESSION time_zone = '+00:00'",
		"SET SESSION TRANSACTION ISOLATION LEVEL REPEATABLE READ",
		"START TRANSACTION WITH CONSISTENT SNAPSHOT, READ ONLY",
	} {
		if err := c.exec(ctx, q); err != nil {
			return err
		}
	}
	defer func() { _ = c.exec(context.WithoutCancel(ctx), "ROLLBACK") }()

	type object struct{ name, kind string }
	var tables, views []object
	rows, err := c.queryRows(ctx, `SELECT TABLE_NAME, TABLE_TYPE FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = DATABASE() ORDER BY TABLE_NAME`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var ob object
		if err := rows.Scan(&ob.name, &ob.kind); err != nil {
			rows.Close()
			return err
		}
		if ob.kind == "VIEW" {
			views = append(views, ob)
		} else if ob.kind == "BASE TABLE" || ob.kind == "SYSTEM VERSIONED" {
			tables = append(tables, ob)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	whole := len(o.Tables) == 0
	if !whole {
		chosen := map[string]bool{}
		for _, t := range o.Tables {
			chosen[strings.TrimPrefix(t, db+".")] = true
		}
		tables = slices.DeleteFunc(tables, func(t object) bool { return !chosen[t.name] })
		if len(tables) == 0 {
			return errors.New("none of the chosen tables is in the database")
		}
		views = nil
	}

	bw := bufio.NewWriterSize(w, 1<<16)
	q := dialect{}.QuoteIdent
	fmt.Fprintf(bw, "-- Rida dump of %s\n-- Server version\t%s\n-- Taken %s\n\n", q(db), c.version, time.Now().UTC().Format(time.RFC3339))
	bw.WriteString(`/*!40101 SET @OLD_CHARACTER_SET_CLIENT=@@CHARACTER_SET_CLIENT */;
SET NAMES utf8mb4;
SET @OLD_TIME_ZONE=@@TIME_ZONE, TIME_ZONE='+00:00';
SET @OLD_UNIQUE_CHECKS=@@UNIQUE_CHECKS, UNIQUE_CHECKS=0;
SET @OLD_FOREIGN_KEY_CHECKS=@@FOREIGN_KEY_CHECKS, FOREIGN_KEY_CHECKS=0;
SET @OLD_SQL_MODE=@@SQL_MODE, SQL_MODE='NO_AUTO_VALUE_ON_ZERO';

`)
	for i, t := range tables {
		progress(driver.DumpProgress{Table: t.name, Done: i, Total: len(tables)})
		var name, create string
		if err := c.queryRow(ctx, "SHOW CREATE TABLE "+q(t.name), nil, &name, &create); err != nil {
			return err
		}
		fmt.Fprintf(bw, "--\n-- Table %s\n--\n\nDROP TABLE IF EXISTS %s;\n%s;\n\n", q(t.name), q(t.name), create)
		if o.Data && !excluded(t.name, o.ExcludeData) {
			if err := c.dumpRows(ctx, bw, t.name, func(n int64) {
				progress(driver.DumpProgress{Table: t.name, Done: i, Total: len(tables), Rows: n})
			}); err != nil {
				return err
			}
		}
		if err := bw.Flush(); err != nil {
			return err
		}
	}

	if whole && len(views) > 0 {
		defs := map[string]string{}
		for _, v := range views {
			var name, create, cs, coll string
			if err := c.queryRow(ctx, "SHOW CREATE VIEW "+q(v.name), nil, &name, &create, &cs, &coll); err != nil {
				return err
			}
			defs[v.name] = definer.ReplaceAllString(create, "")
		}
		for _, name := range viewOrder(defs) {
			fmt.Fprintf(bw, "DROP VIEW IF EXISTS %s;\n%s;\n\n", q(name), defs[name])
		}
	}
	if err := c.dumpTriggers(ctx, bw, func(t string) bool { return slices.ContainsFunc(tables, func(o object) bool { return o.name == t }) }); err != nil {
		return err
	}
	if whole {
		if err := c.dumpRoutines(ctx, bw); err != nil {
			return err
		}
	}
	fmt.Fprintf(bw, `SET SQL_MODE=@OLD_SQL_MODE;
SET FOREIGN_KEY_CHECKS=@OLD_FOREIGN_KEY_CHECKS;
SET UNIQUE_CHECKS=@OLD_UNIQUE_CHECKS;
SET TIME_ZONE=@OLD_TIME_ZONE;
/*!40101 SET CHARACTER_SET_CLIENT=@OLD_CHARACTER_SET_CLIENT */;

-- %s on %s
`, dumpDone, time.Now().UTC().Format("2006-01-02 15:04:05"))
	return bw.Flush()
}

// excluded is a table whose rows are left out.
func excluded(table string, patterns []string) bool {
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		if i := strings.LastIndexByte(p, '.'); i >= 0 {
			p = p[i+1:]
		}
		if ok, _ := path.Match(strings.ReplaceAll(p, "?", `\?`), table); ok || p == table {
			return true
		}
	}
	return false
}

// viewOrder puts views after the views they read.
func viewOrder(defs map[string]string) []string {
	names := make([]string, 0, len(defs))
	for n := range defs {
		names = append(names, n)
	}
	slices.Sort(names)
	var out []string
	done := map[string]bool{}
	var visit func(n string, depth int)
	visit = func(n string, depth int) {
		if done[n] || depth > len(names) {
			return
		}
		for _, m := range names {
			if m != n && strings.Contains(defs[n][strings.Index(strings.ToUpper(defs[n]), " AS ")+1:], "`"+strings.ReplaceAll(m, "`", "``")+"`") {
				visit(m, depth+1)
			}
		}
		if !done[n] {
			done[n] = true
			out = append(out, n)
		}
	}
	for _, n := range names {
		visit(n, 0)
	}
	return out
}

// dumpRows writes a table's rows as INSERTs of about insertBytes each.
func (c *mysqlConn) dumpRows(ctx context.Context, w *bufio.Writer, table string, progress func(int64)) error {
	type col struct{ name, typ string }
	var cols []col
	rows, err := c.queryRows(ctx, `SELECT COLUMN_NAME, DATA_TYPE, EXTRA FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? ORDER BY ORDINAL_POSITION`, table)
	if err != nil {
		return err
	}
	for rows.Next() {
		var name, typ, extra string
		if err := rows.Scan(&name, &typ, &extra); err != nil {
			rows.Close()
			return err
		}
		extra = strings.ToUpper(extra)
		if strings.Contains(extra, "VIRTUAL GENERATED") || strings.Contains(extra, "STORED GENERATED") || strings.Contains(extra, "PERSISTENT GENERATED") {
			continue // the server computes it
		}
		cols = append(cols, col{name, strings.ToLower(typ)})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(cols) == 0 {
		return nil
	}
	q := dialect{}.QuoteIdent
	names := make([]string, len(cols))
	for i, cl := range cols {
		names[i] = q(cl.name)
	}
	list := strings.Join(names, ", ")
	data, err := c.queryRows(ctx, "SELECT "+list+" FROM "+q(table))
	if err != nil {
		return err
	}
	defer data.Close()
	vals := make([]sql.RawBytes, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	head := "INSERT INTO " + q(table) + " (" + list + ") VALUES\n"
	var n int64
	size := 0
	var line []byte
	for data.Next() {
		if err := data.Scan(ptrs...); err != nil {
			return err
		}
		line = line[:0]
		line = append(line, '(')
		for i, v := range vals {
			if i > 0 {
				line = append(line, ',')
			}
			line = appendValue(line, v, cols[i].typ)
		}
		line = append(line, ')')
		if size == 0 {
			w.WriteString(head)
		} else {
			w.WriteString(",\n")
		}
		w.Write(line)
		size += len(line) + 2
		n++
		if size >= insertBytes {
			w.WriteString(";\n")
			size = 0
			progress(n)
		}
	}
	if err := data.Err(); err != nil {
		return err
	}
	if size > 0 {
		w.WriteString(";\n")
	}
	w.WriteString("\n")
	progress(n)
	return nil
}

// appendValue writes a value as a literal: NULL, a number bare, bytes in
// hex, and text quoted with MySQL's escapes, so no literal spans a line.
func appendValue(b []byte, v sql.RawBytes, typ string) []byte {
	switch {
	case v == nil:
		return append(b, "NULL"...)
	case typ == "bit" || binaryTypes[typ]:
		if len(v) == 0 {
			return append(b, "''"...)
		}
		b = append(b, "0x"...)
		return hex.AppendEncode(b, v)
	case numericTypes[typ]:
		return append(b, v...)
	}
	b = append(b, '\'')
	for _, ch := range v {
		switch ch {
		case 0:
			b = append(b, `\0`...)
		case '\'':
			b = append(b, `\'`...)
		case '\\':
			b = append(b, `\\`...)
		case '\n':
			b = append(b, `\n`...)
		case '\r':
			b = append(b, `\r`...)
		case 0x1a:
			b = append(b, `\Z`...)
		default:
			b = append(b, ch)
		}
	}
	return append(b, '\'')
}

// dumpTriggers writes the triggers of the tables dumped, each under the
// sql_mode it was made with.
func (c *mysqlConn) dumpTriggers(ctx context.Context, w *bufio.Writer, dumped func(string) bool) error {
	rows, err := c.queryRows(ctx, `SELECT TRIGGER_NAME, EVENT_OBJECT_TABLE FROM information_schema.TRIGGERS
		WHERE TRIGGER_SCHEMA = DATABASE() ORDER BY EVENT_OBJECT_TABLE, ACTION_ORDER`)
	if err != nil {
		return err
	}
	var names []string
	for rows.Next() {
		var name, table string
		if err := rows.Scan(&name, &table); err != nil {
			rows.Close()
			return err
		}
		if dumped(table) {
			names = append(names, name)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, name := range names {
		def, mode, err := c.definition(ctx, "TRIGGER", name, "SQL Original Statement")
		if err != nil {
			return err
		}
		writeRoutine(w, "TRIGGER", name, def, mode)
	}
	return nil
}

// dumpRoutines writes the database's procedures and functions.
func (c *mysqlConn) dumpRoutines(ctx context.Context, w *bufio.Writer) error {
	rows, err := c.queryRows(ctx, `SELECT ROUTINE_NAME, ROUTINE_TYPE FROM information_schema.ROUTINES
		WHERE ROUTINE_SCHEMA = DATABASE() AND ROUTINE_TYPE IN ('PROCEDURE', 'FUNCTION') ORDER BY ROUTINE_TYPE, ROUTINE_NAME`)
	if err != nil {
		return err
	}
	type routine struct{ name, kind string }
	var list []routine
	for rows.Next() {
		var r routine
		if err := rows.Scan(&r.name, &r.kind); err != nil {
			rows.Close()
			return err
		}
		list = append(list, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range list {
		col := "Create Procedure"
		if r.kind == "FUNCTION" {
			col = "Create Function"
		}
		def, mode, err := c.definition(ctx, r.kind, r.name, col)
		if err != nil {
			return err
		}
		writeRoutine(w, r.kind, r.name, def, mode)
	}
	return nil
}

// definition reads SHOW CREATE kind name's definition, from the column
// named col, and the sql_mode it was made with.
func (c *mysqlConn) definition(ctx context.Context, kind, name, col string) (def, mode string, err error) {
	rows, err := c.queryRows(ctx, "SHOW CREATE "+kind+" "+dialect{}.QuoteIdent(name))
	if err != nil {
		return "", "", err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return "", "", err
	}
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return "", "", err
		}
		return "", "", fmt.Errorf("%s %s is gone", strings.ToLower(kind), name)
	}
	vals := make([]sql.NullString, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return "", "", err
	}
	for i, cn := range cols {
		switch cn {
		case col:
			def = vals[i].String
			if !vals[i].Valid {
				return "", "", fmt.Errorf("this user cannot read the definition of %s %s", strings.ToLower(kind), name)
			}
		case "sql_mode":
			mode = vals[i].String
		}
	}
	return definer.ReplaceAllString(def, ""), mode, rows.Err()
}

// writeRoutine writes a trigger or routine between DELIMITER lines, as
// its body has semicolons of its own.
func writeRoutine(w *bufio.Writer, kind, name, def, mode string) {
	q := dialect{}.QuoteIdent(name)
	fmt.Fprintf(w, "DROP %s IF EXISTS %s;\nSET SESSION SQL_MODE='%s';\nDELIMITER ;;\n%s;;\nDELIMITER ;\nSET SESSION SQL_MODE='NO_AUTO_VALUE_ON_ZERO';\n\n",
		kind, q, strings.ReplaceAll(mode, "'", "''"), def)
}

var (
	createTable  = regexp.MustCompile("(?is)^CREATE\\s+(?:TEMPORARY\\s+)?TABLE\\s+(?:IF\\s+NOT\\s+EXISTS\\s+)?(`(?:[^`]|``)+`|[\\w$]+)\\s*(\\.)?")
	insertInto   = regexp.MustCompile("(?is)^(?:INSERT|REPLACE)\\s+(?:IGNORE\\s+)?INTO\\s+(`(?:[^`]|``)+`|[\\w$]+)")
	createOther  = regexp.MustCompile(`(?is)^CREATE\s+(?:OR\s+REPLACE\s+)?(?:ALGORITHM\s*=\s*\w+\s+)?(?:DEFINER\s*=\s*\S+\s+)?(?:SQL\s+SECURITY\s+\w+\s+)?(VIEW|TRIGGER|PROCEDURE|FUNCTION|EVENT)\b`)
	switchesDB   = regexp.MustCompile(`(?is)^(USE\s|CREATE\s+(DATABASE|SCHEMA)\b|DROP\s+(DATABASE|SCHEMA)\b)`)
	serverHeader = regexp.MustCompile(`^Server version\s+(\S+)`)
)

func unquote(id string) string {
	if strings.HasPrefix(id, "`") {
		return strings.ReplaceAll(id[1:len(id)-1], "``", "`")
	}
	return id
}

func (c *mysqlConn) ReadDump(ctx context.Context, r io.Reader) (driver.DumpSummary, error) {
	sum := driver.DumpSummary{Counts: map[string]int{}}
	sc := newScript(r)
	last := ""
	sc.comment = func(line string) {
		if line == "" {
			return
		}
		last = line
		if m := serverHeader.FindStringSubmatch(line); m != nil && sum.From == "" {
			sum.From = m[1]
			if i := strings.IndexByte(sum.From, '-'); i > 0 && !strings.Contains(strings.ToLower(sum.From), "mariadb") {
				sum.From = sum.From[:i]
			}
		}
	}
	rowsOf := map[string]int{}
	for {
		if err := ctx.Err(); err != nil {
			return sum, err
		}
		st, err := sc.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return sum, err
		}
		last = ""
		sum.Statements++
		switch {
		case switchesDB.MatchString(st):
			if sum.Problem == "" {
				sum.Problem = "The script makes or switches databases itself (" + firstWords(st) + "), so it could change another database than the one restored into. Restore it with MySQL's own client."
			}
		case createTable.MatchString(st):
			m := createTable.FindStringSubmatch(st)
			if m[2] != "" {
				if sum.Problem == "" {
					sum.Problem = "The script names tables with their database, so it could change another database than the one restored into."
				}
				continue
			}
			name := unquote(m[1])
			if _, ok := rowsOf[name]; !ok {
				rowsOf[name] = len(sum.Tables)
				sum.Tables = append(sum.Tables, driver.DumpTable{Name: name})
			}
			sum.Counts["TABLE"]++
		case insertInto.MatchString(st):
			name := unquote(insertInto.FindStringSubmatch(st)[1])
			if i, ok := rowsOf[name]; ok {
				sum.Tables[i].Rows += tuples(st)
			}
		case createOther.MatchString(st):
			sum.Counts[strings.ToUpper(createOther.FindStringSubmatch(st)[1])]++
		}
	}
	sum.Complete = strings.Contains(last, dumpDone)
	return sum, nil
}

func firstWords(st string) string {
	f := strings.Fields(st)
	if len(f) > 3 {
		f = f[:3]
	}
	return strings.Join(f, " ")
}

// tuples counts the rows of an INSERT … VALUES (…), (…).
func tuples(st string) int64 {
	i := strings.Index(strings.ToUpper(st), "VALUES")
	if i < 0 {
		return 0
	}
	var n int64
	depth := 0
	var quote byte
	for j := i + 6; j < len(st); j++ {
		ch := st[j]
		if quote != 0 {
			if ch == '\\' && quote != '`' {
				j++
			} else if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '\'', '"', '`':
			quote = ch
		case '(':
			if depth == 0 {
				n++
			}
			depth++
		case ')':
			depth--
		}
	}
	return n
}

func (c *mysqlConn) Load(ctx context.Context, r io.Reader, progress func(driver.LoadProgress)) error {
	if c.InTransaction() {
		return errors.New("a transaction is open on this connection; commit or roll it back first")
	}
	sc := newScript(r)
	var p driver.LoadProgress
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		st, err := sc.next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if switchesDB.MatchString(st) {
			return fmt.Errorf("the script makes or switches databases itself (%s); nothing after it ran", firstWords(st))
		}
		if m := createTable.FindStringSubmatch(st); m != nil {
			p.Table = unquote(m[1])
		} else if m := insertInto.FindStringSubmatch(st); m != nil {
			p.Table = unquote(m[1])
		}
		if err := c.exec(ctx, st); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("statement %d failed: %w", p.Statements+1, err)
		}
		p.Statements++
		progress(p)
	}
}

func (c *mysqlConn) Size(ctx context.Context) (int64, error) {
	var n sql.NullInt64
	err := c.queryRow(ctx, `SELECT SUM(DATA_LENGTH + INDEX_LENGTH) FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = DATABASE()`, nil, &n)
	if err != nil || !n.Valid {
		return -1, err
	}
	return n.Int64, nil
}

func (c *mysqlConn) Database(ctx context.Context) (string, error) {
	var db string
	err := c.queryRow(ctx, "SELECT IFNULL(DATABASE(), '')", nil, &db)
	return db, err
}

func (c *mysqlConn) Databases(ctx context.Context) ([]string, error) {
	rows, err := c.queryRows(ctx, "SHOW DATABASES")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// CreateDatabase makes the database with this one's character set and
// collation.
func (c *mysqlConn) CreateDatabase(ctx context.Context, name string) error {
	var cs, coll sql.NullString
	_ = c.queryRow(ctx, `SELECT DEFAULT_CHARACTER_SET_NAME, DEFAULT_COLLATION_NAME FROM information_schema.SCHEMATA
		WHERE SCHEMA_NAME = DATABASE()`, nil, &cs, &coll)
	q := "CREATE DATABASE " + dialect{}.QuoteIdent(name)
	if cs.Valid && validName.MatchString(cs.String) {
		q += " CHARACTER SET " + cs.String
	}
	if coll.Valid && validName.MatchString(coll.String) {
		q += " COLLATE " + coll.String
	}
	return c.exec(ctx, q)
}

var validName = regexp.MustCompile(`^\w+$`)

func (c *mysqlConn) DropDatabase(ctx context.Context, name string) error {
	return c.exec(ctx, "DROP DATABASE "+dialect{}.QuoteIdent(name))
}
