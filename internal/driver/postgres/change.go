package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/suberahq/rida/internal/driver"
)

const (
	// concurrentFrom is the table size from which an index is built
	// concurrently even off production: about a second of blocked writes.
	concurrentFrom = 32 << 20
	// trialUpTo is the largest table the effect is tried on in a
	// transaction, which blocks writes while the index builds.
	trialUpTo = 256 << 20
	// scanRate is how fast the server is taken to read a table, for the
	// rough guesses of how long a change takes.
	scanRate = 64 << 20
	// maxEffects is how many queries are planned before and after.
	maxEffects = 6
	// lockWaitWords is said of the lock wait Rida runs changes with.
	lockWaitWords = "5 s"
)

// relInfo is what the review reads about the table a change touches.
type relInfo struct {
	oid             uint32
	schema, name    string
	kind            string
	heap, total     int64
	rows            int64
	indexes         int
	exists, invalid bool
}

func (c *pgConn) relation(ctx context.Context, q pgx.Tx, name string) (relInfo, error) {
	var r relInfo
	err := q.QueryRow(ctx, `
SELECT c.oid, n.nspname, c.relname, c.relkind::text,
       pg_catalog.pg_relation_size(c.oid), pg_catalog.pg_total_relation_size(c.oid),
       c.reltuples::bigint,
       (SELECT count(*) FROM pg_catalog.pg_index i WHERE i.indrelid = c.oid)::int
FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE c.oid = pg_catalog.to_regclass($1)`, name).Scan(&r.oid, &r.schema, &r.name, &r.kind, &r.heap, &r.total, &r.rows, &r.indexes)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, nil
	}
	r.exists = err == nil
	return r, err
}

// existingIndex is an index the table has.
type existingIndex struct {
	name, def        string
	columns          []string
	unique, valid    bool
	partial          bool
	constraint, kind string
	scans, bytes     int64
}

func (c *pgConn) indexesOf(ctx context.Context, q pgx.Tx, table uint32) ([]existingIndex, error) {
	rows, err := q.Query(ctx, `
SELECT ic.relname, pg_catalog.pg_get_indexdef(i.indexrelid), i.indisunique, i.indisvalid, i.indpred IS NOT NULL,
       ARRAY(SELECT coalesce(a.attname::text, '')
             FROM unnest(i.indkey::int2[]) WITH ORDINALITY k(attnum, ord)
             LEFT JOIN pg_catalog.pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum AND k.attnum > 0
             WHERE k.ord <= i.indnkeyatts ORDER BY k.ord),
       coalesce(con.conname::text, ''), coalesce(con.contype::text, ''),
       coalesce(s.idx_scan, -1), pg_catalog.pg_relation_size(i.indexrelid)
FROM pg_catalog.pg_index i
JOIN pg_catalog.pg_class ic ON ic.oid = i.indexrelid
LEFT JOIN pg_catalog.pg_constraint con ON con.conindid = i.indexrelid AND con.contype IN ('p', 'u', 'x')
LEFT JOIN pg_catalog.pg_stat_all_indexes s ON s.indexrelid = i.indexrelid
WHERE i.indrelid = $1
ORDER BY ic.relname`, table)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (e existingIndex, err error) {
		err = r.Scan(&e.name, &e.def, &e.unique, &e.valid, &e.partial, &e.columns, &e.constraint, &e.kind, &e.scans, &e.bytes)
		return e, err
	})
}

// waiting counts the transactions open over a minute in this database,
// which a concurrent build waits for, and how long the oldest has been.
func (c *pgConn) waiting(ctx context.Context, q pgx.Tx) (n int, oldestMs int64) {
	_ = q.QueryRow(ctx, `
SELECT count(*)::int, coalesce(extract(epoch FROM max(now() - xact_start)) * 1000, 0)::bigint
FROM pg_catalog.pg_stat_activity
WHERE xact_start < now() - interval '1 minute' AND pid <> pg_catalog.pg_backend_pid()
  AND datname = current_database() AND backend_type = 'client backend'`).Scan(&n, &oldestMs)
	return n, oldestMs
}

// users counts the other sessions holding a lock on the table now.
func (c *pgConn) users(ctx context.Context, q pgx.Tx, table uint32) int {
	var n int
	_ = q.QueryRow(ctx, `SELECT count(DISTINCT pid)::int FROM pg_catalog.pg_locks
WHERE relation = $1 AND granted AND pid <> pg_catalog.pg_backend_pid()`, table).Scan(&n)
	return n
}

// exists says whether a relation by this name exists.
func (c *pgConn) exists(ctx context.Context, q pgx.Tx, name string) bool {
	var ok bool
	_ = q.QueryRow(ctx, `SELECT pg_catalog.to_regclass($1) IS NOT NULL`, name).Scan(&ok)
	return ok
}

// ReviewChange reads what a schema change would do, without making it. It
// runs in a read-only transaction, except a trial, which makes the change
// in a transaction that is rolled back.
func (c *pgConn) ReviewChange(ctx context.Context, sql string, opts driver.ChangeOptions) (driver.ChangeReview, error) {
	stmt, err := cleanStatement(sql)
	if err != nil {
		return driver.ChangeReview{}, err
	}
	words := firstWordsRe.FindStringSubmatch(stmt)
	if words == nil || !schemaVerbs[strings.ToLower(words[1])] {
		return driver.ChangeReview{}, driver.ErrNotSchemaChange
	}
	if c.conn.PgConn().TxStatus() != 'I' {
		return driver.ChangeReview{}, driver.ErrInTransaction
	}
	tx, err := c.conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return driver.ChangeReview{}, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '10s'; SET LOCAL lock_timeout = '2s'", pgx.QueryExecModeSimpleProtocol); err != nil {
		return driver.ChangeReview{}, err
	}
	rv := driver.ChangeReview{Statement: stmt, Original: stmt, Kind: driver.ChangeOther, Indexes: -1, IndexesAfter: -1,
		InTransaction: true, Edits: []driver.ChangeEdit{}, Checks: []driver.ChangeCheck{}, Notes: []driver.ChangeNote{},
		Effects: []driver.QueryEffect{}}
	r := &review{c: c, tx: tx, opts: opts, rv: &rv}
	if ci, ok := parseCreateIndex(stmt); ok {
		err = r.createIndex(ctx, ci)
	} else if m := dropIndexRe.FindStringSubmatch(stmt); m != nil {
		err = r.dropIndex(ctx, m)
	} else if m := reindexRe.FindStringSubmatch(stmt); m != nil {
		err = r.reindex(ctx, m)
	} else if m := alterTableRe.FindStringSubmatch(stmt); m != nil {
		err = r.alterTable(ctx, m)
	} else {
		err = r.other(ctx, stmt)
	}
	if err != nil {
		return rv, err
	}
	if opts.Trial && rv.CanTrial && rv.Blocked == "" {
		// The trial makes the change, so it runs outside the read-only
		// transaction.
		_ = tx.Rollback(ctx)
		return rv, r.trial(ctx)
	}
	return rv, nil
}

type review struct {
	c    *pgConn
	tx   pgx.Tx
	opts driver.ChangeOptions
	rv   *driver.ChangeReview
	rel  relInfo
	// hypo makes and drops what hypopg plans with; trialSQL is the change
	// as the trial makes it, inside its transaction.
	hypo     func(ctx context.Context, q pgx.Tx) (int64, error)
	trialSQL string
}

func (r *review) check(name, value string, level driver.Level) {
	r.rv.Checks = append(r.rv.Checks, driver.ChangeCheck{Name: name, Value: value, Level: level})
}

func (r *review) note(level driver.Level, title, detail string) {
	r.rv.Notes = append(r.rv.Notes, driver.ChangeNote{Title: title, Detail: detail, Level: level})
}

func (r *review) edit(what, why string) {
	r.rv.Edits = append(r.rv.Edits, driver.ChangeEdit{What: what, Why: why})
}

// table reads the table by name and fills in the size checks.
func (r *review) table(ctx context.Context, name string) error {
	rel, err := r.c.relation(ctx, r.tx, name)
	if err != nil {
		return err
	}
	r.rel = rel
	if !rel.exists {
		_, n := splitQualified(name)
		r.rv.Table = n
		r.rv.Blocked = fmt.Sprintf("There is no table called %s.", n)
		return nil
	}
	r.rv.Schema, r.rv.Table = rel.schema, rel.name
	r.rv.Indexes, r.rv.IndexesAfter = rel.indexes, rel.indexes
	return nil
}

func (r *review) sizeCheck() {
	if !r.rel.exists {
		return
	}
	v := byteSize(r.rel.total)
	if r.rel.rows >= 0 {
		v += " · " + rowWords(r.rel.rows)
	}
	r.check("Table size", v, driver.LevelOK)
}

func (r *review) qualified() string { return qname(r.rel.schema, r.rel.name) }

// --- CREATE INDEX

func (r *review) createIndex(ctx context.Context, ci createIndex) error {
	rv := r.rv
	rv.Kind = driver.ChangeCreateIndex
	if err := r.table(ctx, ci.table); err != nil || rv.Blocked != "" {
		rv.Summary = "Add an index to " + rv.Table
		return err
	}
	kind := "an index"
	if ci.unique {
		kind = "a unique index"
	}
	rv.Summary = fmt.Sprintf("Add %s to %s", kind, r.rel.name)
	rv.IndexesAfter = r.rel.indexes + 1
	cols := ci.plainColumns()

	name := ci.name
	if name == "" {
		name = indexName(r.rel.name, cols)
		for i := 1; r.c.exists(ctx, r.tx, qname(r.rel.schema, name)); i++ {
			name = indexName(r.rel.name, cols) + strconv.Itoa(i)
		}
		if !r.opts.AsWritten {
			r.edit("Named it "+name, "An index with a name can be dropped by it, which undoes the change.")
		}
	}
	rv.Index = name
	partitioned := r.rel.kind == "p"
	conc := ci.concurrently
	blockSecs := buildSeconds(r.rel.heap, r.rel.rows, false)
	if !r.opts.AsWritten && !conc && !partitioned && (r.opts.Production || r.rel.heap >= concurrentFrom) {
		conc = true
		why := fmt.Sprintf("Without it, writes to %s would be blocked for %s while the index builds.", r.rel.name, secondsWords(blockSecs))
		r.edit("Added CONCURRENTLY", why)
	}
	if r.opts.AsWritten {
		rv.Statement = ci.text
		if ci.name == "" {
			rv.Index = ""
		}
	} else {
		rv.Statement = ci.statement(conc, name)
	}
	rv.InTransaction = !conc

	if r.c.exists(ctx, r.tx, qname(r.rel.schema, name)) {
		if ci.ifNotExists {
			r.note(driver.LevelWarn, "It will do nothing", fmt.Sprintf("There is already a relation called %s, and IF NOT EXISTS skips the statement.", name))
		} else if ci.name != "" {
			rv.Blocked = fmt.Sprintf("There is already an index or table called %s. Choose another name.", name)
		}
	}

	// Lock and time.
	secs := buildSeconds(r.rel.heap, r.rel.rows, conc)
	switch {
	case conc:
		r.check("Lock taken", "Does not block reads or writes", driver.LevelOK)
	case blockSecs >= 2 || r.opts.Production:
		r.check("Lock taken", fmt.Sprintf("Blocks writes to %s while it builds; reads go on", r.rel.name), driver.LevelBad)
	default:
		r.check("Lock taken", fmt.Sprintf("Blocks writes to %s while it builds; reads go on", r.rel.name), driver.LevelWarn)
	}
	r.check("Estimated build time", capital(secondsWords(secs)), driver.LevelOK)

	// Space: the index's own size, estimated from the columns' widths,
	// or as hypopg reckons it.
	disk := r.estimateIndex(ctx, cols, ci.rest != "")
	if disk >= 0 {
		v := "About " + byteSize(disk)
		if regexp.MustCompile(`(?i)\bWHERE\b`).MatchString(ci.rest) {
			v = "At most " + byteSize(disk)
		}
		r.check("Disk needed", v, driver.LevelOK)
	}
	r.sizeCheck()
	if conc {
		r.check("Runs inside a transaction", "No, by design", driver.LevelWarn)
	} else {
		r.check("Runs inside a transaction", "Yes", driver.LevelOK)
	}
	if rv.Index != "" {
		rv.Rollback = "DROP INDEX CONCURRENTLY IF EXISTS\n  " + qname(r.rel.schema, rv.Index) + ";"
		r.check("Rollback", "DROP INDEX, ready", driver.LevelOK)
	} else {
		rv.RollbackNote = "Name the index to be able to drop it by name."
		r.check("Rollback", "Needs the index's name", driver.LevelWarn)
	}

	// Notes.
	if conc {
		r.note(driver.LevelWarn, "If the build fails",
			"A failed concurrent build leaves an invalid index behind. Rida checks for it afterwards and offers to drop it.")
		if n, ms := r.c.waiting(ctx, r.tx); n > 0 {
			r.note(driver.LevelWarn, "It waits for open transactions",
				fmt.Sprintf("A concurrent build waits for the transactions that started before it. %s been open over a minute; the oldest for %s.",
					countWords(n, "transaction has", "transactions have"), duration(ms)))
		}
	} else if n := r.c.users(ctx, r.tx, r.rel.oid); n > 0 {
		r.note(driver.LevelWarn, "The table is in use",
			fmt.Sprintf("%s using %s now. Rida waits at most %s for the table, then gives up without changing anything.",
				countWords(n, "session is", "sessions are"), r.rel.name, lockWaitWords))
	}
	if partitioned && !ci.concurrently {
		r.note(driver.LevelWarn, "A partitioned table",
			"An index on a partitioned table cannot be built concurrently, so writes to every partition wait for it. To avoid that, create it ON ONLY the parent, build each partition's concurrently, then attach them.")
	}
	if ci.unique {
		detail := "The build fails if " + r.rel.name + " has duplicate values in these columns."
		if conc {
			detail += " A failed concurrent build leaves an invalid index, which Rida offers to drop."
		}
		r.note(driver.LevelWarn, "Duplicates stop it", detail)
	}
	if existing, err := r.c.indexesOf(ctx, r.tx, r.rel.oid); err == nil && len(cols) > 0 {
		r.overlap(existing, cols, ci)
	}

	// The effect, with an index that does not exist.
	r.hypo = func(ctx context.Context, q pgx.Tx) (int64, error) {
		var oid uint32
		if err := q.QueryRow(ctx, "SELECT indexrelid FROM hypopg_create_index($1)", ci.hypothetical()).Scan(&oid); err != nil {
			return -1, err
		}
		var size int64 = -1
		_ = q.QueryRow(ctx, "SELECT hypopg_relation_size($1)", oid).Scan(&size)
		return size, nil
	}
	r.trialSQL = ci.statement(false, name)
	r.rv.TrialLock = fmt.Sprintf("Blocks writes to %s for %s while the index builds, then drops it.", r.rel.name, secondsWords(blockSecs))
	r.rv.CanTrial = !r.opts.Production && r.rel.heap <= trialUpTo && rv.Blocked == ""
	return r.effects(ctx, disk)
}

// overlap notes indexes the new one repeats or makes redundant.
func (r *review) overlap(existing []existingIndex, cols []string, ci createIndex) {
	for _, e := range existing {
		if !e.valid || e.partial || ci.rest != "" || ci.using != "" && ci.using != "btree" {
			continue
		}
		if !strings.Contains(e.def, " USING btree ") {
			continue
		}
		switch {
		case slices.Equal(e.columns, cols) && (!ci.unique || e.unique):
			r.note(driver.LevelBad, "It repeats an index",
				fmt.Sprintf("%s already indexes (%s). A second one slows writes and helps no query.", e.name, strings.Join(cols, ", ")))
		case len(e.columns) > len(cols) && slices.Equal(e.columns[:len(cols)], cols) && !ci.unique:
			r.note(driver.LevelWarn, "An index already covers it",
				fmt.Sprintf("%s on (%s) starts with these columns, so it serves the same lookups.", e.name, strings.Join(e.columns, ", ")))
		case len(cols) > len(e.columns) && slices.Equal(cols[:len(e.columns)], e.columns) && !e.unique && e.constraint == "":
			r.note(driver.LevelOK, "An index becomes redundant",
				fmt.Sprintf("Once this is built, %s on (%s) is covered by it and could be dropped to speed up writes.", e.name, strings.Join(e.columns, ", ")))
		}
	}
}

// estimateIndex is the index's size from the columns' average widths, -1
// when unknown.
func (r *review) estimateIndex(ctx context.Context, cols []string, partial bool) int64 {
	if r.rel.rows < 0 {
		return -1
	}
	widths := map[string]int64{}
	rows, err := r.tx.Query(ctx, `SELECT attname::text, avg_width FROM pg_catalog.pg_stats WHERE schemaname = $1 AND tablename = $2`, r.rel.schema, r.rel.name)
	if err == nil {
		for rows.Next() {
			var n string
			var w int64
			if rows.Scan(&n, &w) == nil {
				widths[n] = w
			}
		}
		rows.Close()
	}
	var sum int64
	for _, c := range cols {
		w, ok := widths[c]
		if !ok {
			w = 8
		}
		sum += w
	}
	if len(cols) == 0 {
		sum = 16
	}
	// Each entry: an 8-byte header and 4-byte pointer, then the key
	// aligned to 8; pages are filled to 90%.
	per := 12 + (sum+7)/8*8
	return int64(math.Ceil(float64(r.rel.rows*per) / 0.9))
}

// --- DROP INDEX

func (r *review) dropIndex(ctx context.Context, m []string) error {
	rv := r.rv
	rv.Kind = driver.ChangeDropIndex
	conc := m[1] != ""
	_, idx := splitQualified(m[3])
	rv.Index = idx
	rv.Summary = "Drop the index " + idx
	var table string
	var tableOID uint32
	err := r.tx.QueryRow(ctx, `SELECT i.indrelid, i.indrelid::regclass::text FROM pg_catalog.pg_index i WHERE i.indexrelid = pg_catalog.to_regclass($1)`, m[3]).Scan(&tableOID, &table)
	if errors.Is(err, pgx.ErrNoRows) {
		if m[2] != "" {
			r.note(driver.LevelWarn, "It will do nothing", "There is no index called "+idx+", and IF EXISTS skips the statement.")
		} else {
			rv.Blocked = "There is no index called " + idx + "."
		}
		return nil
	} else if err != nil {
		return err
	}
	if err := r.table(ctx, table); err != nil {
		return err
	}
	rv.Summary = fmt.Sprintf("Drop the index %s from %s", idx, r.rel.name)
	rv.IndexesAfter = r.rel.indexes - 1
	existing, err := r.c.indexesOf(ctx, r.tx, tableOID)
	if err != nil {
		return err
	}
	var e existingIndex
	for _, x := range existing {
		if x.name == idx {
			e = x
		}
	}
	if e.constraint != "" {
		what := map[string]string{"p": "primary key", "u": "unique constraint", "x": "exclusion constraint"}[e.kind]
		rv.Blocked = fmt.Sprintf("%s belongs to the %s %s. Drop the constraint instead, which drops its index.", idx, what, e.constraint)
	}
	if !r.opts.AsWritten && !conc && m[4] == "" && r.rel.kind != "p" && e.valid {
		conc = true
		r.edit("Added CONCURRENTLY", fmt.Sprintf("Without it, dropping waits for every query on %s to finish and blocks new ones meanwhile, reads included.", r.rel.name))
	}
	if r.opts.AsWritten {
		rv.Statement = r.rv.Original
	} else {
		rv.Statement = dropIndexHead(conc) + map[bool]string{true: "IF EXISTS ", false: ""}[m[2] != ""] + qname(r.rel.schema, idx) + strings.ToUpper(m[4])
	}
	rv.InTransaction = !conc
	if conc {
		r.check("Lock taken", "Does not block reads or writes", driver.LevelOK)
		r.check("Runs inside a transaction", "No, by design", driver.LevelWarn)
	} else {
		r.check("Lock taken", fmt.Sprintf("Blocks reads and writes to %s for a moment", r.rel.name), driver.LevelWarn)
		r.check("Runs inside a transaction", "Yes", driver.LevelOK)
	}
	r.check("Index size", byteSize(e.bytes), driver.LevelOK)
	r.sizeCheck()
	switch {
	case e.scans > 0:
		r.note(driver.LevelWarn, "Queries use it", fmt.Sprintf("%s has been used %s times since the statistics began. Queries that use it will read more once it is gone.", idx, number(e.scans)))
	case e.scans == 0:
		r.note(driver.LevelOK, "Unused", idx+" has not been used since the statistics began. Check that no replica or monthly job relies on it.")
	}
	if m[4] != "" && strings.EqualFold(strings.TrimSpace(m[4]), "CASCADE") {
		r.note(driver.LevelBad, "CASCADE", "CASCADE also drops the constraints that depend on the index.")
	}
	def := e.def
	if def != "" {
		rv.Rollback = strings.Replace(strings.Replace(def, " INDEX ", " INDEX CONCURRENTLY ", 1), " ON ", "\nON ", 1) + ";"
		r.check("Rollback", "CREATE INDEX, rebuilds in "+secondsWords(buildSeconds(r.rel.heap, r.rel.rows, true)), driver.LevelOK)
	}
	r.hypo = func(ctx context.Context, q pgx.Tx) (int64, error) {
		var ok bool
		err := q.QueryRow(ctx, "SELECT hypopg_hide_index(pg_catalog.to_regclass($1))", qname(r.rel.schema, idx)).Scan(&ok)
		return -1, err
	}
	r.trialSQL = "DROP INDEX " + qname(r.rel.schema, idx)
	rv.TrialLock = fmt.Sprintf("Blocks reads and writes to %s for a moment, then puts the index back.", r.rel.name)
	rv.CanTrial = !r.opts.Production && rv.Blocked == ""
	return r.effects(ctx, -1)
}

func dropIndexHead(conc bool) string {
	if conc {
		return "DROP INDEX CONCURRENTLY "
	}
	return "DROP INDEX "
}

// --- REINDEX

func (r *review) reindex(ctx context.Context, m []string) error {
	rv := r.rv
	rv.Kind = driver.ChangeReindex
	onTable := strings.EqualFold(m[1], "TABLE")
	conc := m[2] != ""
	table := m[3]
	if !onTable {
		_, rv.Index = splitQualified(m[3])
		var t string
		err := r.tx.QueryRow(ctx, `SELECT i.indrelid::regclass::text FROM pg_catalog.pg_index i WHERE i.indexrelid = pg_catalog.to_regclass($1)`, m[3]).Scan(&t)
		if errors.Is(err, pgx.ErrNoRows) {
			rv.Summary = "Rebuild the index " + rv.Index
			rv.Blocked = "There is no index called " + rv.Index + "."
			return nil
		} else if err != nil {
			return err
		}
		table = t
	}
	if err := r.table(ctx, table); err != nil || rv.Blocked != "" {
		return err
	}
	if onTable {
		rv.Summary = "Rebuild every index on " + r.rel.name
	} else {
		rv.Summary = "Rebuild the index " + rv.Index
	}
	if !r.opts.AsWritten && !conc && r.rel.kind != "p" {
		conc = true
		r.edit("Added CONCURRENTLY", fmt.Sprintf("Without it, writes to %s, and reads that use the index, would wait until it is rebuilt.", r.rel.name))
	}
	if r.opts.AsWritten {
		rv.Statement = rv.Original
	} else {
		target := r.qualified()
		if !onTable {
			target = qname(r.rel.schema, rv.Index)
		}
		rv.Statement = "REINDEX " + strings.ToUpper(m[1]) + map[bool]string{true: " CONCURRENTLY ", false: " "}[conc] + target
	}
	rv.InTransaction = !conc
	if conc {
		r.check("Lock taken", "Does not block reads or writes", driver.LevelOK)
	} else {
		r.check("Lock taken", fmt.Sprintf("Blocks writes to %s, and reads that use the index", r.rel.name), driver.LevelWarn)
	}
	r.check("Estimated build time", capital(secondsWords(buildSeconds(r.rel.heap, r.rel.rows, conc))), driver.LevelOK)
	r.sizeCheck()
	if conc {
		r.check("Runs inside a transaction", "No, by design", driver.LevelWarn)
		r.note(driver.LevelWarn, "If the rebuild fails",
			"A failed concurrent rebuild leaves an invalid copy ending in _ccnew. Rida checks for it afterwards and offers to drop it.")
	} else {
		r.check("Runs inside a transaction", "Yes", driver.LevelOK)
	}
	rv.RollbackNote = "Nothing to undo: a rebuilt index is the same index."
	r.check("Rollback", "Not needed", driver.LevelOK)
	return nil
}

// --- ALTER TABLE

// holdKind orders what an ALTER TABLE action holds its lock for.
type holdKind int

const (
	holdBrief holdKind = iota
	holdUnknown
	holdScan
	holdRewrite
)

type column struct {
	typ, def string
	notNull  bool
}

func (r *review) columns(ctx context.Context) map[string]column {
	out := map[string]column{}
	rows, err := r.tx.Query(ctx, `
SELECT a.attname::text, pg_catalog.format_type(a.atttypid, a.atttypmod), a.attnotnull,
       coalesce(pg_catalog.pg_get_expr(d.adbin, d.adrelid), '')
FROM pg_catalog.pg_attribute a
LEFT JOIN pg_catalog.pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
WHERE a.attrelid = $1 AND a.attnum > 0 AND NOT a.attisdropped`, r.rel.oid)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		var col column
		if rows.Scan(&n, &col.typ, &col.notNull, &col.def) == nil {
			out[n] = col
		}
	}
	return out
}

func (r *review) constraint(ctx context.Context, name string) string {
	var def string
	_ = r.tx.QueryRow(ctx, `SELECT pg_catalog.pg_get_constraintdef(oid) FROM pg_catalog.pg_constraint WHERE conrelid = $1 AND conname = $2`, r.rel.oid, name).Scan(&def)
	return def
}

func (r *review) alterTable(ctx context.Context, m []string) error {
	rv := r.rv
	rv.Kind = driver.ChangeAlterTable
	if err := r.table(ctx, m[3]); err != nil {
		return err
	}
	if rv.Blocked != "" {
		rv.Summary = "Change the table " + rv.Table
		if m[1] != "" {
			rv.Blocked = ""
			r.note(driver.LevelWarn, "It will do nothing", "There is no table called "+rv.Table+", and IF EXISTS skips the statement.")
		}
		return nil
	}
	t := r.rel.name
	cols := r.columns(ctx)
	var whats, undos []string
	worst := holdBrief
	lost := ""
	for _, a := range splitTop(m[4]) {
		what, undo, lk := r.alterAction(ctx, a, cols, &lost)
		whats = append(whats, what)
		if undo != "" {
			undos = append([]string{undo}, undos...)
		} else if lost == "" {
			lost = "Rida cannot write the statement that undoes " + what + "."
		}
		worst = max(worst, lk)
	}
	rv.Summary = fmt.Sprintf("Change %s: %s", t, strings.Join(whats, ", "))
	secs := buildSeconds(r.rel.heap, 0, false)
	switch worst {
	case holdBrief:
		r.check("Lock taken", fmt.Sprintf("Blocks reads and writes to %s for a moment", t), driver.LevelWarn)
	case holdUnknown:
		r.check("Lock taken", fmt.Sprintf("Blocks reads and writes to %s while it runs", t), driver.LevelWarn)
	case holdScan:
		r.check("Lock taken", fmt.Sprintf("Blocks reads and writes to %s while it reads every row", t), levelFor(secs))
		r.check("Estimated time", capital(secondsWords(secs)), driver.LevelOK)
	case holdRewrite:
		r.check("Lock taken", fmt.Sprintf("Blocks reads and writes to %s while it rewrites the table", t), levelFor(secs/2))
		r.check("Estimated time", capital(secondsWords(secs*2)), driver.LevelOK)
		r.check("Disk needed", "About "+byteSize(r.rel.total)+" for the new copy", driver.LevelOK)
	}
	r.sizeCheck()
	r.check("Runs inside a transaction", "Yes; waits at most "+lockWaitWords+" for the table", driver.LevelOK)
	if lost == "" && len(undos) > 0 {
		rv.Rollback = fmt.Sprintf("ALTER TABLE %s\n  %s;", r.qualified(), strings.Join(undos, ",\n  "))
		r.check("Rollback", "ALTER TABLE, ready", driver.LevelOK)
	} else {
		rv.RollbackNote = lost
		r.check("Rollback", "Not possible from Rida", driver.LevelBad)
	}
	if n := r.c.users(ctx, r.tx, r.rel.oid); n > 0 {
		r.note(driver.LevelWarn, "The table is in use",
			fmt.Sprintf("%s using %s now. Rida waits at most %s for the table, then gives up without changing anything, so queries never queue behind the change.",
				countWords(n, "session is", "sessions are"), t, lockWaitWords))
	}
	return nil
}

func levelFor(secs float64) driver.Level {
	if secs >= 1 {
		return driver.LevelBad
	}
	return driver.LevelWarn
}

// alterAction describes one action of an ALTER TABLE: what it does in
// words, the action that undoes it, and the lock it holds. lost is set to
// why it cannot be undone, when that is so.
func (r *review) alterAction(ctx context.Context, a string, cols map[string]column, lost *string) (what, undo string, lk holdKind) {
	t := r.rel.name
	if m := addConstraintRe.FindStringSubmatch(a); m != nil {
		kind := strings.ToLower(strings.Join(strings.Fields(m[2]), " "))
		what = "add a " + kind
		undo = ""
		if m[1] != "" {
			undo = "DROP CONSTRAINT " + m[1]
		} else if *lost == "" {
			*lost = "The constraint has no name, so Rida cannot drop it by name. Name it with CONSTRAINT."
		}
		switch {
		case (kind == "foreign key" || kind == "check") && notValidRe.MatchString(a):
			r.note(driver.LevelOK, "Checked later", "NOT VALID skips existing rows. Run VALIDATE CONSTRAINT afterwards; it reads every row without blocking writes.")
			return what, undo, holdBrief
		case kind == "foreign key" || kind == "check":
			r.note(driver.LevelWarn, "A safer way",
				fmt.Sprintf("Add the %s with NOT VALID, which skips existing rows, then VALIDATE CONSTRAINT, which checks them without blocking writes to %s.", kind, t))
			return what, undo, holdScan
		case usingIndexRe.MatchString(a):
			return what, undo, holdBrief
		default:
			r.note(driver.LevelWarn, "A safer way",
				fmt.Sprintf("Build a unique index with CREATE UNIQUE INDEX CONCURRENTLY first, then add the %s USING INDEX, which takes a moment.", kind))
			return what, undo, holdScan
		}
	}
	if m := dropConstrRe.FindStringSubmatch(a); m != nil {
		name := unquote(m[1])
		what = "drop the constraint " + name
		if def := r.constraint(ctx, name); def != "" {
			undo = "ADD CONSTRAINT " + pgName(name) + " " + def
		}
		return what, undo, holdBrief
	}
	if m := renameColumnRe.FindStringSubmatch(a); m != nil {
		from, to := unquote(m[1]), unquote(m[2])
		r.note(driver.LevelWarn, "Code that uses the old name breaks", fmt.Sprintf("Queries, views' callers and application code that read %s.%s stop working until they use %s.", t, from, to))
		return "rename " + from + " to " + to, "RENAME COLUMN " + pgName(to) + " TO " + pgName(from), holdBrief
	}
	if m := renameTableRe.FindStringSubmatch(a); m != nil {
		to := unquote(m[1])
		r.note(driver.LevelWarn, "Code that uses the old name breaks", fmt.Sprintf("Queries and application code that read %s stop working until they use %s.", t, to))
		// The undo runs on the new name, which ALTER TABLE names first.
		r.rv.Rollback = ""
		*lost = fmt.Sprintf("To undo, run ALTER TABLE %s RENAME TO %s.", qname(r.rel.schema, to), pgName(t))
		return "rename it to " + to, "", holdBrief
	}
	if m := addColumnRe.FindStringSubmatch(a); m != nil && !strings.EqualFold(m[1], "constraint") {
		name, rest := unquote(m[1]), m[2]
		what = "add the column " + name
		undo = "DROP COLUMN " + pgName(name)
		lk = holdBrief
		if perRowDefault.MatchString(rest) {
			lk = holdRewrite
			r.note(driver.LevelWarn, "It rewrites the table", "A default computed for each row, such as a sequence or random value, is written into every row, so the table is copied.")
		}
		if inlineCheckRe.MatchString(rest) {
			lk = max(lk, holdScan)
		}
		if notNullRe.MatchString(rest) && !defaultRe.MatchString(rest) && lk != holdRewrite && r.rel.rows != 0 {
			r.rv.Blocked = fmt.Sprintf("%s has rows, so a NOT NULL column needs a DEFAULT for them.", t)
		}
		return what, undo, lk
	}
	if m := dropColumnRe.FindStringSubmatch(a); m != nil && !strings.EqualFold(m[1], "constraint") {
		name := unquote(m[1])
		if *lost == "" {
			*lost = fmt.Sprintf("The values in %s are gone once it is dropped; only a backup brings them back.", name)
		}
		if m[2] != "" && strings.EqualFold(strings.TrimSpace(m[2]), "CASCADE") {
			r.note(driver.LevelBad, "CASCADE", "CASCADE also drops the views and constraints that use "+name+".")
		}
		return "drop the column " + name, "", holdBrief
	}
	if m := alterColumnRe.FindStringSubmatch(a); m != nil {
		name, rest := unquote(m[1]), strings.TrimSpace(m[2])
		col, known := cols[name]
		if !known {
			r.rv.Blocked = fmt.Sprintf("%s has no column called %s.", t, name)
		}
		switch {
		case setTypeRe.MatchString(rest):
			to := strings.TrimSpace(setTypeRe.FindStringSubmatch(rest)[1])
			what = "change " + name + " to " + to
			if known {
				undo = "ALTER COLUMN " + pgName(name) + " TYPE " + col.typ
			}
			if widens(col.typ, to) {
				return what, undo, holdBrief
			}
			r.note(driver.LevelWarn, "It rewrites the table", fmt.Sprintf("Changing the type copies every row of %s, holding its lock all the while.", t))
			return what, undo, holdRewrite
		case setNotNullRe.MatchString(rest):
			if r.rel.heap >= concurrentFrom {
				r.note(driver.LevelWarn, "A safer way",
					fmt.Sprintf("Add CHECK (%s IS NOT NULL) NOT VALID, VALIDATE it without blocking writes, then SET NOT NULL, which then skips the scan.", pgName(name)))
			}
			return "make " + name + " required", "ALTER COLUMN " + pgName(name) + " DROP NOT NULL", holdScan
		case dropNotNullRe.MatchString(rest):
			return "make " + name + " optional", "ALTER COLUMN " + pgName(name) + " SET NOT NULL", holdBrief
		case setDefaultRe.MatchString(rest):
			undo = "ALTER COLUMN " + pgName(name) + " DROP DEFAULT"
			if col.def != "" {
				undo = "ALTER COLUMN " + pgName(name) + " SET DEFAULT " + col.def
			}
			return "set the default of " + name, undo, holdBrief
		case dropDefaultRe.MatchString(rest):
			if col.def != "" {
				undo = "ALTER COLUMN " + pgName(name) + " SET DEFAULT " + col.def
			}
			return "drop the default of " + name, undo, holdBrief
		}
		return "change " + name, "", holdUnknown
	}
	w := strings.Fields(a)
	if len(w) > 3 {
		w = w[:3]
	}
	return strings.ToLower(strings.Join(w, " ")), "", holdUnknown
}

var varcharRe = regexp.MustCompile(`(?i)^(?:character varying|varchar)\s*(?:\((\d+)\))?$`)

// widens says whether changing a column from one type to another keeps
// its bytes, so the table is not rewritten: a longer varchar, or text.
func widens(from, to string) bool {
	f := varcharRe.FindStringSubmatch(strings.TrimSpace(from))
	if f == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(to), "text") {
		return true
	}
	t := varcharRe.FindStringSubmatch(strings.TrimSpace(to))
	if t == nil {
		return false
	}
	if t[1] == "" {
		return true
	}
	if f[1] == "" {
		return false
	}
	fn, _ := strconv.Atoi(f[1])
	tn, _ := strconv.Atoi(t[1])
	return tn >= fn
}

// --- Other statements

func (r *review) other(ctx context.Context, stmt string) error {
	rv := r.rv
	w := firstWordsRe.FindStringSubmatch(stmt)
	words := strings.ToLower(strings.TrimSpace(strings.Join(w[1:], " ")))
	rv.Summary = strings.ToUpper(words[:1]) + words[1:]
	switch {
	case createTableRe.MatchString(stmt):
		q := createTableRe.FindStringSubmatch(stmt)[1]
		_, n := splitQualified(q)
		rv.Summary = "Create the table " + n
		r.check("Lock taken", "Does not block other tables", driver.LevelOK)
		rv.Rollback = "DROP TABLE " + q + ";"
		r.check("Rollback", "DROP TABLE, ready", driver.LevelOK)
	case dropTableRe.MatchString(stmt):
		m := dropTableRe.FindStringSubmatch(stmt)
		if err := r.table(ctx, m[1]); err != nil {
			return err
		}
		rv.Summary = "Drop the table " + rv.Table
		if rv.Blocked != "" {
			return nil
		}
		r.check("Lock taken", fmt.Sprintf("Blocks reads and writes to %s for a moment", r.rel.name), driver.LevelWarn)
		r.sizeCheck()
		rv.RollbackNote = "The table's rows are gone once it is dropped; only a backup brings them back."
		r.check("Rollback", "Not possible from Rida", driver.LevelBad)
		if m[2] != "" {
			r.note(driver.LevelBad, "CASCADE", "CASCADE also drops the views and foreign keys that use "+r.rel.name+".")
		}
		r.note(driver.LevelBad, "Back up first", "Make a backup of "+r.rel.name+" before dropping it.")
	case createViewRe.MatchString(stmt):
		m := createViewRe.FindStringSubmatch(stmt)
		_, n := splitQualified(m[3])
		kind := "view"
		if m[2] != "" {
			kind = "materialized view"
		}
		rv.Summary = "Create the " + kind + " " + n
		if m[1] != "" {
			var def string
			_ = r.tx.QueryRow(ctx, `SELECT pg_catalog.pg_get_viewdef(pg_catalog.to_regclass($1))`, m[3]).Scan(&def)
			if def != "" {
				rv.Summary = "Replace the view " + n
				rv.Rollback = "CREATE OR REPLACE VIEW " + m[3] + " AS\n" + strings.TrimRight(strings.TrimSpace(def), ";") + ";"
				r.check("Lock taken", "Blocks reads of "+n+" for a moment", driver.LevelWarn)
				r.check("Rollback", "The view as it is now, ready", driver.LevelOK)
				break
			}
		}
		r.check("Lock taken", "Does not block the tables it reads", driver.LevelOK)
		rv.Rollback = "DROP " + strings.ToUpper(kind) + " " + m[3] + ";"
		r.check("Rollback", "DROP "+strings.ToUpper(kind)+", ready", driver.LevelOK)
	default:
		r.check("Lock taken", "Not known to Rida", driver.LevelWarn)
		rv.RollbackNote = "Rida cannot write the statement that undoes this."
		r.check("Rollback", "Not known", driver.LevelWarn)
	}
	r.check("Runs inside a transaction", "Yes; waits at most "+lockWaitWords+" for a lock", driver.LevelOK)
	return nil
}

// --- The effect on queries

// effects plans the queries that read the table, then plans them again
// with the change in place where hypopg can fake it.
func (r *review) effects(ctx context.Context, disk int64) error {
	rv := r.rv
	queries := r.queries()
	if len(queries) == 0 {
		rv.EffectNote = fmt.Sprintf("No saved or recent query reads %s, so there is nothing to compare.", r.rel.name)
		rv.CanTrial = false
		return nil
	}
	for _, q := range queries {
		cost, err := planCost(ctx, r.tx, q.SQL)
		if err != nil {
			continue
		}
		rv.Effects = append(rv.Effects, driver.QueryEffect{Label: q.Label, SQL: q.SQL, Before: cost, After: -1})
	}
	if len(rv.Effects) == 0 {
		rv.EffectNote = "None of the queries that read " + r.rel.name + " could be planned on their own."
		rv.CanTrial = false
		return nil
	}
	var installed bool
	_ = r.tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_catalog.pg_extension WHERE extname = 'hypopg')`).Scan(&installed)
	if installed && r.hypo != nil && rv.Blocked == "" {
		size, err := r.hypo(ctx, r.tx)
		if err == nil {
			for i := range rv.Effects {
				if cost, err := planCost(ctx, r.tx, rv.Effects[i].SQL); err == nil {
					rv.Effects[i].After = cost
				}
			}
			_, _ = r.tx.Exec(ctx, "SELECT hypopg_reset()")
			rv.EffectMethod = driver.EffectHypothetical
			rv.CanTrial = false
			rv.EffectNote = "Costs are the planner's estimates, not measured times. The hypothetical index used no disk."
			if rv.Kind == driver.ChangeDropIndex {
				rv.EffectNote = "Costs are the planner's estimates, not measured times. The index was hidden from the planner, not dropped."
			}
			if size > 0 && disk >= 0 {
				for i := range rv.Checks {
					if rv.Checks[i].Name == "Disk needed" {
						rv.Checks[i].Value = "About " + byteSize(size)
					}
				}
			}
			return nil
		}
	}
	var available bool
	_ = r.tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_catalog.pg_available_extensions WHERE name = 'hypopg')`).Scan(&available)
	switch {
	case available:
		rv.EffectNote = "Install the hypopg extension (CREATE EXTENSION hypopg) to see how these costs change without building anything."
	default:
		rv.EffectNote = "This server has no hypopg extension, which tests an index without building it."
	}
	return nil
}

// queries are the options' queries that name the table, at most
// maxEffects.
func (r *review) queries() []driver.EffectQuery {
	name := regexp.MustCompile(`(?i)(^|[^\w$])"?` + regexp.QuoteMeta(r.rel.name) + `"?($|[^\w$])`)
	var out []driver.EffectQuery
	for _, q := range r.opts.Queries {
		if len(out) == maxEffects {
			break
		}
		if name.MatchString(q.SQL) {
			out = append(out, q)
		}
	}
	return out
}

// planCost is a query's estimated total cost, planned in a savepoint so a
// query that fails to plan leaves the transaction usable.
func planCost(ctx context.Context, q pgx.Tx, sql string) (float64, error) {
	sp, err := q.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer sp.Rollback(ctx)
	var raw string
	if err := sp.QueryRow(ctx, "EXPLAIN (FORMAT JSON) "+trimStatement(sql), pgx.QueryExecModeExec).Scan(&raw); err != nil {
		return 0, err
	}
	var plans []struct {
		Plan struct {
			TotalCost float64 `json:"Total Cost"`
		} `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(raw), &plans); err != nil || len(plans) == 0 {
		return 0, errors.New("the server returned no plan")
	}
	return plans[0].Plan.TotalCost, nil
}

// trial makes the change in a transaction, plans the queries again and
// rolls it back.
func (r *review) trial(ctx context.Context) error {
	rv := r.rv
	tx, err := r.c.conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '5s'; SET LOCAL statement_timeout = '120s'", pgx.QueryExecModeSimpleProtocol); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, r.trialSQL, pgx.QueryExecModeExec); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
			return driver.ErrTableBusy
		}
		return fmt.Errorf("the trial failed: %w", err)
	}
	for i := range rv.Effects {
		if cost, err := planCost(ctx, tx, rv.Effects[i].SQL); err == nil {
			rv.Effects[i].After = cost
		}
	}
	if rv.Kind == driver.ChangeCreateIndex && rv.Index != "" {
		var size int64
		if tx.QueryRow(ctx, "SELECT pg_catalog.pg_relation_size(pg_catalog.to_regclass($1))", qname(rv.Schema, rv.Index)).Scan(&size) == nil {
			for i := range rv.Checks {
				if rv.Checks[i].Name == "Disk needed" {
					rv.Checks[i].Value = byteSize(size) + ", measured"
				}
			}
		}
	}
	rv.EffectMethod = driver.EffectTrial
	rv.CanTrial = false
	rv.EffectNote = "Costs are the planner's estimates, not measured times. The change was made in a transaction and rolled back."
	return nil
}

// --- Running

// RunChange makes a reviewed change: a concurrent statement on its own,
// anything else in a transaction that waits at most lockWait for a lock.
func (c *pgConn) RunChange(ctx context.Context, statement string, lockWait time.Duration) (driver.ChangeRun, error) {
	stmt, err := cleanStatement(statement)
	if err != nil {
		return driver.ChangeRun{}, err
	}
	words := firstWordsRe.FindStringSubmatch(stmt)
	if words == nil || !schemaVerbs[strings.ToLower(words[1])] {
		return driver.ChangeRun{}, driver.ErrNotSchemaChange
	}
	if c.conn.PgConn().TxStatus() != 'I' {
		return driver.ChangeRun{}, driver.ErrInTransaction
	}
	started := time.Now()
	run := driver.ChangeRun{}
	if concurrent(stmt) {
		_, err = c.conn.Exec(ctx, stmt, pgx.QueryExecModeExec)
		run.Ms = time.Since(started).Milliseconds()
		return run, err
	}
	tx, err := c.conn.Begin(ctx)
	if err != nil {
		return run, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL lock_timeout = '%dms'", max(lockWait.Milliseconds(), 1))); err != nil {
		return run, err
	}
	if _, err := tx.Exec(ctx, stmt, pgx.QueryExecModeExec); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
			return run, driver.ErrTableBusy
		}
		return run, err
	}
	err = tx.Commit(ctx)
	run.Ms = time.Since(started).Milliseconds()
	return run, err
}

var concurrentlyRe = regexp.MustCompile(`(?is)^(CREATE\s+(UNIQUE\s+)?INDEX|DROP\s+INDEX|REINDEX\s+(?:\([^)]*\)\s*)?(INDEX|TABLE|SCHEMA|DATABASE|SYSTEM))\s+CONCURRENTLY\b`)

// concurrent says whether a statement cannot run in a transaction.
func concurrent(stmt string) bool { return concurrentlyRe.MatchString(stmt) }

// LeftInvalid names an invalid index a failed concurrent build of the
// statement left behind, or "" when there is none.
func (c *pgConn) LeftInvalid(ctx context.Context, statement string) (string, error) {
	stmt, err := cleanStatement(statement)
	if err != nil || !concurrent(stmt) {
		return "", err
	}
	var target string
	if ci, ok := parseCreateIndex(stmt); ok && ci.name != "" {
		schema, _ := splitQualified(ci.table)
		var s string
		if schema == "" {
			if err := c.conn.QueryRow(ctx, `SELECT n.nspname FROM pg_catalog.pg_class t JOIN pg_catalog.pg_namespace n ON n.oid = t.relnamespace WHERE t.oid = pg_catalog.to_regclass($1)`, ci.table).Scan(&s); err != nil {
				return "", nil
			}
			schema = s
		}
		target = qname(schema, ci.name)
		var valid bool
		err := c.conn.QueryRow(ctx, `SELECT i.indisvalid FROM pg_catalog.pg_index i WHERE i.indexrelid = pg_catalog.to_regclass($1)`, target).Scan(&valid)
		if errors.Is(err, pgx.ErrNoRows) || valid {
			return "", nil
		}
		return target, err
	}
	if m := reindexRe.FindStringSubmatch(stmt); m != nil && strings.EqualFold(m[1], "INDEX") {
		var name string
		err := c.conn.QueryRow(ctx, `
SELECT pg_catalog.format('%I.%I', n.nspname, ic.relname)
FROM pg_catalog.pg_index i
JOIN pg_catalog.pg_class ic ON ic.oid = i.indexrelid
JOIN pg_catalog.pg_namespace n ON n.oid = ic.relnamespace
JOIN pg_catalog.pg_class orig ON orig.oid = pg_catalog.to_regclass($1)
WHERE NOT i.indisvalid AND ic.relnamespace = orig.relnamespace AND ic.relname LIKE orig.relname || '_ccnew%'
LIMIT 1`, m[3]).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return name, err
	}
	return "", nil
}

// ChangeProgress reads how far an index build on the table is.
func (c *pgConn) ChangeProgress(ctx context.Context, schema, table string) (driver.ChangeProgress, error) {
	var p driver.ChangeProgress
	err := c.conn.QueryRow(ctx, `
SELECT phase,
       CASE WHEN blocks_total > 0 THEN blocks_done ELSE tuples_done END,
       CASE WHEN blocks_total > 0 THEN blocks_total ELSE tuples_total END
FROM pg_catalog.pg_stat_progress_create_index
WHERE relid = pg_catalog.to_regclass($1)
LIMIT 1`, qname(schema, table)).Scan(&p.Phase, &p.Done, &p.Total)
	if errors.Is(err, pgx.ErrNoRows) {
		return driver.ChangeProgress{}, nil
	}
	if p.Phase != "" {
		p.Phase = strings.ToUpper(p.Phase[:1]) + p.Phase[1:]
	}
	return p, err
}

// --- Words

// buildSeconds is a rough guess of how long building an index on a table
// takes: reading it, then sorting its rows; a concurrent build reads it
// twice.
func buildSeconds(heap, rows int64, concurrently bool) float64 {
	s := float64(heap)/scanRate + float64(max(rows, 0))/2e6
	if concurrently {
		s *= 2
	}
	return s
}

func secondsWords(s float64) string {
	switch {
	case s < 1:
		return "under a second"
	case s < 90:
		return "about " + strconv.Itoa(int(math.Round(s))) + " s"
	case s < 90*60:
		return "about " + strconv.Itoa(int(math.Round(s/60))) + " min"
	}
	return fmt.Sprintf("about %.1f h", s/3600)
}

// rowWords is a row count in short: "812 rows", "34k rows", "1.2M rows".
func rowWords(n int64) string {
	switch {
	case n == 1:
		return "1 row"
	case n < 1000:
		return strconv.FormatInt(n, 10) + " rows"
	case n < 1_000_000:
		return trimZero(float64(n)/1e3) + "k rows"
	case n < 1_000_000_000:
		return trimZero(float64(n)/1e6) + "M rows"
	}
	return trimZero(float64(n)/1e9) + "B rows"
}

func trimZero(f float64) string {
	if f >= 100 {
		return strconv.FormatFloat(math.Round(f), 'f', 0, 64)
	}
	return strings.TrimSuffix(strconv.FormatFloat(f, 'f', 1, 64), ".0")
}

func countWords(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

func capital(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
