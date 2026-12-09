package postgres

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/suberahq/rida/internal/driver"
)

// Marks the checks use. They are fixed, so the same database gets the
// same result each time.
const (
	slowQueryWarn  = time.Minute
	slowQueryFail  = 5 * time.Minute
	idleXactWarn   = 5 * time.Minute
	idleXactFail   = 30 * time.Minute
	longXact       = 5 * time.Minute
	unusedMinStats = 7 * 24 * time.Hour
	unusedMinBytes = 1 << 20
	// A table read whole this often, this large, may lack an index.
	seqScanMin     = 50
	seqRowsMin     = 10000
	deadRowsMin    = 10000
	deadWarn       = 0.20
	deadFail       = 0.50
	vacuumStale    = 24 * time.Hour
	wrapWarn       = 0.40
	wrapFail       = 0.70
	seqWarn        = 0.75
	seqFail        = 0.90
	lagWarn        = 30 * time.Second
	lagFail        = 5 * time.Minute
	slotWarnBytes  = 1 << 30
	slotFailBytes  = 10 << 30
	connWarn       = 0.75
	connFail       = 0.90
	maxHealthItems = 50
	// wrapLimit is how many transaction IDs a database may use before
	// the server stops to protect its data.
	wrapLimit = 1 << 31
	// lockWait bounds how long a size query waits on a table another
	// session has locked; the check is skipped instead.
	lockWait = "3s"
	// checkTimeout bounds each check's query.
	checkTimeout = "20s"
)

func (c *pgConn) Health(ctx context.Context) (driver.Health, error) {
	h := driver.Health{Engine: "PostgreSQL", DatabaseBytes: -1, Connections: -1, MaxConnections: -1,
		CacheHit: -1, OldestXactMs: -1, StatsSinceMs: -1, Checks: []driver.HealthCheck{}, Largest: []driver.LargeTable{}}
	// This runs on the monitor connection, so the settings stay there.
	if _, err := c.conn.Exec(ctx, "SELECT pg_catalog.set_config('lock_timeout', $1, false), pg_catalog.set_config('statement_timeout', $2, false)",
		lockWait, checkTimeout); err != nil {
		return h, err
	}

	var f figures
	if err := c.figures(ctx, &f); err != nil {
		if c.conn.IsClosed() {
			return h, err
		}
		f = figures{dbBytes: -1, maxConn: -1, cacheHit: -1, statsMs: -1, autovacuum: true}
	}
	h.DatabaseBytes, h.MaxConnections, h.CacheHit, h.StatsSinceMs = f.dbBytes, f.maxConn, f.cacheHit, f.statsMs

	sessions, serr := c.healthSessions(ctx)
	if serr == nil {
		h.Connections = len(sessions)
		for _, s := range sessions {
			if s.xactMs > h.OldestXactMs {
				h.OldestXactMs = s.xactMs
			}
			if s.xactMs >= longXact.Milliseconds() {
				h.LongXacts++
			}
		}
	}
	sessionCheck := func(f func([]healthSession) driver.HealthCheck, id, name, about string) driver.HealthCheck {
		if serr != nil {
			return skipped(id, name, about, serr)
		}
		return f(sessions)
	}

	h.Checks = append(h.Checks,
		sessionCheck(slowQueries, "slow-queries", "Long-running queries", aboutSlow),
		sessionCheck(idleTransactions, "idle-transactions", "Idle transactions", aboutIdle),
	)
	run := func(id, name, about string, f func() (driver.HealthCheck, error)) {
		ch, err := f()
		if err != nil {
			ch = skipped(id, name, about, err)
		}
		h.Checks = append(h.Checks, ch)
	}
	run("unused-indexes", "Unused indexes", aboutUnused, func() (driver.HealthCheck, error) {
		rows, err := c.unusedIndexes(ctx)
		return unusedIndexes(rows, f.statsMs), err
	})
	run("missing-indexes", "Missing indexes", aboutMissing, func() (driver.HealthCheck, error) {
		rows, err := c.seqScans(ctx)
		return missingIndexes(rows), err
	})
	var tables []tableStat
	var terr error
	tables, terr = c.tableStats(ctx)
	run("bloat", "Table bloat", aboutBloat, func() (driver.HealthCheck, error) { return deadRows(tables), terr })
	run("vacuum", "Vacuum", aboutVacuum, func() (driver.HealthCheck, error) { return vacuum(tables, f.autovacuum), terr })
	run("wraparound", "Transaction ID wraparound", aboutWrap, func() (driver.HealthCheck, error) {
		var xid, mxid int64
		err := c.conn.QueryRow(ctx, wrapSQL).Scan(&xid, &mxid)
		return wraparound(xid, mxid), err
	})
	run("sequences", "Sequence limits", aboutSequences, func() (driver.HealthCheck, error) {
		rows, err := c.sequences(ctx)
		return sequenceLimits(rows), err
	})
	run("invalid-indexes", "Invalid indexes", aboutInvalid, func() (driver.HealthCheck, error) {
		rows, err := c.invalidIndexes(ctx)
		return invalidIndexes(rows), err
	})
	run("replication", "Replication", aboutReplication, func() (driver.HealthCheck, error) {
		r, err := c.replication(ctx, f.recovery)
		return replication(r), err
	})
	h.Checks = append(h.Checks, sessionCheck(func(s []healthSession) driver.HealthCheck {
		return connectionUse(s, f.maxConn)
	}, "connections", "Connection usage", aboutConnections))

	if largest, err := c.largestTables(ctx); err == nil {
		h.Largest = largest
	}
	if c.conn.IsClosed() {
		return h, errors.New("the connection was lost while checking")
	}
	return h, nil
}

const (
	aboutSlow        = "Statements running for more than a minute. They hold locks and keep vacuum from cleaning up the rows they can still see."
	aboutIdle        = "Sessions that began a transaction and then stopped sending statements. They hold their locks until they commit or roll back."
	aboutUnused      = "Indexes no statement has used since the statistics began, leaving out those behind a primary key, unique or exclusion constraint. Each one slows writes and takes space."
	aboutMissing     = "Large tables read whole far more often than through an index. A query filtering them may need one."
	aboutBloat       = "Dead rows left behind by updates and deletes, as a share of each table. Vacuum frees them for reuse."
	aboutVacuum      = "Whether autovacuum is on, and tables whose dead rows are past the point where autovacuum should have run."
	aboutWrap        = "How far the database is toward the transaction ID limit, where the server stops accepting writes until it is vacuumed."
	aboutSequences   = "How close each sequence is to the largest value it, or the column it fills, can hold."
	aboutInvalid     = "Indexes left invalid by a CREATE INDEX CONCURRENTLY that failed. They slow writes and are never used for reads."
	aboutReplication = "Replicas streaming from this server and how far behind they are, and replication slots that keep old WAL."
	aboutConnections = "Client sessions open on the server, against the number it allows ordinary users."
)

func skipped(id, name, about string, err error) driver.HealthCheck {
	return driver.HealthCheck{ID: id, Name: name, About: about, Status: driver.HealthSkipped,
		Detail: "Could not run: " + checkError(err), Items: []driver.HealthItem{}}
}

// checkError puts a failed check's error in words.
func checkError(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "lock timeout"):
		return "a table it reads is locked by another session"
	case strings.Contains(msg, "statement timeout"):
		return "it took longer than " + checkTimeout
	case strings.Contains(msg, "permission denied"):
		return "this user may not read the statistics it needs"
	}
	if i := strings.Index(msg, " (SQLSTATE"); i > 0 {
		msg = msg[:i]
	}
	return strings.TrimPrefix(msg, "ERROR: ")
}

func check(id, name, about string) driver.HealthCheck {
	return driver.HealthCheck{ID: id, Name: name, About: about, Status: driver.HealthPass, Items: []driver.HealthItem{}}
}

// --- Figures

type figures struct {
	dbBytes    int64
	maxConn    int
	cacheHit   float64
	statsMs    int64
	autovacuum bool
	recovery   bool
}

// figuresSQL reads the figures above the checks. The statistics are at
// least as old as their last reset, or as the server when they never
// were.
const figuresSQL = `
SELECT pg_catalog.pg_database_size(pg_catalog.current_database()),
       pg_catalog.current_setting('max_connections')::int
         - pg_catalog.current_setting('superuser_reserved_connections')::int
         - coalesce(pg_catalog.current_setting('reserved_connections', true), '0')::int,
       coalesce((SELECT blks_hit::float8 / nullif(blks_hit + blks_read, 0)
                 FROM pg_catalog.pg_stat_database WHERE datname = pg_catalog.current_database()), -1),
       coalesce((SELECT (extract(epoch FROM clock_timestamp() - stats_reset) * 1000)::bigint
                 FROM pg_catalog.pg_stat_database WHERE datname = pg_catalog.current_database()),
                (extract(epoch FROM clock_timestamp() - pg_catalog.pg_postmaster_start_time()) * 1000)::bigint),
       pg_catalog.current_setting('autovacuum') = 'on',
       pg_catalog.pg_is_in_recovery()`

func (c *pgConn) figures(ctx context.Context, f *figures) error {
	return c.conn.QueryRow(ctx, figuresSQL).Scan(&f.dbBytes, &f.maxConn, &f.cacheHit, &f.statsMs, &f.autovacuum, &f.recovery)
}

// --- Sessions

type healthSession struct {
	pid                      int32
	user, app, state         string
	queryMs, stateMs, xactMs int64
}

const healthSessionsSQL = `
SELECT pid,
       coalesce(usename, ''),
       coalesce(application_name, ''),
       coalesce(state, ''),
       coalesce((extract(epoch FROM clock_timestamp() - query_start) * 1000)::bigint, -1),
       coalesce((extract(epoch FROM clock_timestamp() - state_change) * 1000)::bigint, -1),
       coalesce((extract(epoch FROM clock_timestamp() - xact_start) * 1000)::bigint, -1)
FROM pg_catalog.pg_stat_activity
WHERE backend_type = 'client backend' AND pid <> pg_catalog.pg_backend_pid()`

func (c *pgConn) healthSessions(ctx context.Context) ([]healthSession, error) {
	rows, err := c.conn.Query(ctx, healthSessionsSQL)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (s healthSession, err error) {
		err = r.Scan(&s.pid, &s.user, &s.app, &s.state, &s.queryMs, &s.stateMs, &s.xactMs)
		return s, err
	})
}

func sessionName(s healthSession) string {
	var parts []string
	if s.app != "" {
		parts = append(parts, s.app)
	}
	if s.user != "" {
		parts = append(parts, s.user)
	}
	if len(parts) == 0 {
		return "session " + strconv.Itoa(int(s.pid))
	}
	return strings.Join(parts, " as ")
}

func slowQueries(sessions []healthSession) driver.HealthCheck {
	ch := check("slow-queries", "Long-running queries", aboutSlow)
	var slow []healthSession
	for _, s := range sessions {
		if s.state == "active" && s.queryMs >= slowQueryWarn.Milliseconds() {
			slow = append(slow, s)
		}
	}
	sort.Slice(slow, func(i, j int) bool { return slow[i].queryMs > slow[j].queryMs })
	if len(slow) == 0 {
		ch.Detail = "No statement has run for more than a minute"
		return ch
	}
	ch.Status = driver.HealthWarning
	if slow[0].queryMs >= slowQueryFail.Milliseconds() {
		ch.Status = driver.HealthFail
	}
	ch.Detail = fmt.Sprintf("%s from %s has run for %s", many(len(slow), "query", "queries"), sessionName(slow[0]), duration(slow[0].queryMs))
	if len(slow) > 1 {
		ch.Detail = fmt.Sprintf("%s; the longest, from %s, for %s", many(len(slow), "query has", "queries have")+" run for over a minute", sessionName(slow[0]), duration(slow[0].queryMs))
	}
	for _, s := range limit(slow) {
		ch.Items = append(ch.Items, driver.HealthItem{PID: s.pid, Name: sessionName(s), Bytes: -1,
			Detail: "running for " + duration(s.queryMs)})
	}
	ch.Action, ch.ActionLabel = driver.HealthActionActivity, "View and cancel"
	return ch
}

func idleTransactions(sessions []healthSession) driver.HealthCheck {
	ch := check("idle-transactions", "Idle transactions", aboutIdle)
	var idle []healthSession
	for _, s := range sessions {
		if strings.HasPrefix(s.state, "idle in transaction") && s.stateMs >= idleXactWarn.Milliseconds() {
			idle = append(idle, s)
		}
	}
	sort.Slice(idle, func(i, j int) bool { return idle[i].stateMs > idle[j].stateMs })
	if len(idle) == 0 {
		ch.Detail = "No transaction has waited idle for more than 5 min"
		return ch
	}
	ch.Status = driver.HealthWarning
	if idle[0].stateMs >= idleXactFail.Milliseconds() {
		ch.Status = driver.HealthFail
	}
	ch.Detail = fmt.Sprintf("%s idle in a transaction; the longest, %s, for %s",
		many(len(idle), "session", "sessions"), sessionName(idle[0]), duration(idle[0].stateMs))
	for _, s := range limit(idle) {
		ch.Items = append(ch.Items, driver.HealthItem{PID: s.pid, Name: sessionName(s), Bytes: -1,
			Detail: "idle for " + duration(s.stateMs) + ", transaction open " + duration(s.xactMs)})
	}
	ch.Action, ch.ActionLabel = driver.HealthActionActivity, "View and end"
	return ch
}

func connectionUse(sessions []healthSession, max int) driver.HealthCheck {
	ch := check("connections", "Connection usage", aboutConnections)
	n := len(sessions)
	if max <= 0 {
		ch.Status, ch.Detail = driver.HealthSkipped, fmt.Sprintf("%s open; the server's limit is unknown", many(n, "session", "sessions"))
		return ch
	}
	share := float64(n) / float64(max)
	ch.Detail = fmt.Sprintf("%d of %d in use", n, max)
	switch {
	case share >= connFail:
		ch.Status = driver.HealthFail
	case share >= connWarn:
		ch.Status = driver.HealthWarning
	}
	byApp := map[string]int{}
	for _, s := range sessions {
		name := s.app
		if name == "" {
			name = "no application name"
		}
		byApp[name]++
	}
	apps := make([]string, 0, len(byApp))
	for a := range byApp {
		apps = append(apps, a)
	}
	sort.Slice(apps, func(i, j int) bool {
		if byApp[apps[i]] != byApp[apps[j]] {
			return byApp[apps[i]] > byApp[apps[j]]
		}
		return apps[i] < apps[j]
	})
	for _, a := range limit(apps) {
		ch.Items = append(ch.Items, driver.HealthItem{Name: a, Bytes: -1, Detail: many(byApp[a], "session", "sessions")})
	}
	if ch.Status != driver.HealthPass {
		ch.Action, ch.ActionLabel = driver.HealthActionActivity, "View sessions"
	}
	return ch
}

// --- Indexes

type indexStat struct {
	schema, name, table string
	bytes               int64
}

const unusedIndexesSQL = `
SELECT s.schemaname, s.indexrelname, s.relname, pg_catalog.pg_relation_size(s.indexrelid)
FROM pg_catalog.pg_stat_user_indexes s
JOIN pg_catalog.pg_index i ON i.indexrelid = s.indexrelid
WHERE s.idx_scan = 0
  AND i.indisvalid
  AND NOT i.indisunique
  AND NOT i.indisprimary
  AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_constraint c WHERE c.conindid = s.indexrelid)
ORDER BY 4 DESC, 1, 2
LIMIT 200`

func (c *pgConn) unusedIndexes(ctx context.Context) ([]indexStat, error) {
	return c.indexRows(ctx, unusedIndexesSQL)
}

const invalidIndexesSQL = `
SELECT n.nspname, ci.relname, ct.relname, pg_catalog.pg_relation_size(i.indexrelid)
FROM pg_catalog.pg_index i
JOIN pg_catalog.pg_class ci ON ci.oid = i.indexrelid
JOIN pg_catalog.pg_class ct ON ct.oid = i.indrelid
JOIN pg_catalog.pg_namespace n ON n.oid = ci.relnamespace
WHERE NOT i.indisvalid
ORDER BY 1, 2
LIMIT 200`

func (c *pgConn) invalidIndexes(ctx context.Context) ([]indexStat, error) {
	return c.indexRows(ctx, invalidIndexesSQL)
}

func (c *pgConn) indexRows(ctx context.Context, sql string) ([]indexStat, error) {
	rows, err := c.conn.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (s indexStat, err error) {
		err = r.Scan(&s.schema, &s.name, &s.table, &s.bytes)
		return s, err
	})
}

func qident(schema, name string) string {
	return pgx.Identifier{schema, name}.Sanitize()
}

func unusedIndexes(rows []indexStat, statsMs int64) driver.HealthCheck {
	ch := check("unused-indexes", "Unused indexes", aboutUnused)
	since := "since the statistics began"
	if statsMs >= 0 {
		since = "in " + duration(statsMs)
	}
	if statsMs >= 0 && statsMs < unusedMinStats.Milliseconds() {
		ch.Status = driver.HealthSkipped
		ch.Detail = fmt.Sprintf("The statistics are %s old; a week is needed to tell", duration(statsMs))
		return ch
	}
	var big []indexStat
	var small int
	var total int64
	for _, r := range rows {
		if r.bytes >= unusedMinBytes {
			big = append(big, r)
			total += r.bytes
		} else {
			small++
		}
	}
	if len(big) == 0 {
		ch.Detail = "Every index over 1 MB has been used"
		if small > 0 {
			ch.Detail += fmt.Sprintf("; %s unused", many(small, "smaller one is", "smaller ones are"))
		}
		return ch
	}
	ch.Status = driver.HealthWarning
	ch.Detail = fmt.Sprintf("%s, %s, no scans %s", many(len(big), "index", "indexes"), byteSize(total), since)
	var sql strings.Builder
	fmt.Fprintf(&sql, "-- %s with no scans %s, %s in all.\n", many(len(big), "index", "indexes"), since, byteSize(total))
	sql.WriteString("-- Check that no replica or monthly job uses them before dropping.\n")
	sql.WriteString("-- DROP INDEX CONCURRENTLY does not block writes, but must run outside a transaction.\n")
	for _, r := range limit(big) {
		ch.Items = append(ch.Items, driver.HealthItem{Schema: r.schema, Name: r.name, Table: r.table, Bytes: r.bytes,
			Detail: "on " + r.table + ", " + byteSize(r.bytes)})
		fmt.Fprintf(&sql, "DROP INDEX CONCURRENTLY IF EXISTS %s; -- %s\n", qident(r.schema, r.name), byteSize(r.bytes))
	}
	ch.Action, ch.ActionLabel, ch.SQL = driver.HealthActionSQL, "Review", sql.String()
	return ch
}

func invalidIndexes(rows []indexStat) driver.HealthCheck {
	ch := check("invalid-indexes", "Invalid indexes", aboutInvalid)
	if len(rows) == 0 {
		ch.Detail = "None found"
		return ch
	}
	ch.Status = driver.HealthFail
	ch.Detail = fmt.Sprintf("%s: %s", many(len(rows), "invalid index", "invalid indexes"), rows[0].name)
	if len(rows) > 1 {
		ch.Detail += fmt.Sprintf(" and %d more", len(rows)-1)
	}
	var sql strings.Builder
	sql.WriteString("-- Rebuild each invalid index. REINDEX ... CONCURRENTLY does not block writes,\n")
	sql.WriteString("-- but must run outside a transaction. Drop the index instead if it is not wanted.\n")
	for _, r := range limit(rows) {
		ch.Items = append(ch.Items, driver.HealthItem{Schema: r.schema, Name: r.name, Table: r.table, Bytes: r.bytes,
			Detail: "on " + r.table})
		fmt.Fprintf(&sql, "REINDEX INDEX CONCURRENTLY %s;\n", qident(r.schema, r.name))
	}
	ch.Action, ch.ActionLabel, ch.SQL = driver.HealthActionSQL, "Review", sql.String()
	return ch
}

// --- Tables

type seqScan struct {
	schema, name                  string
	scans, rows, indexScans, live int64
}

const seqScansSQL = `
SELECT schemaname, relname, seq_scan, seq_tup_read, coalesce(idx_scan, 0), n_live_tup
FROM pg_catalog.pg_stat_user_tables
WHERE seq_scan >= $1
  AND n_live_tup >= $2
  AND seq_tup_read / seq_scan >= $2
  AND seq_scan > coalesce(idx_scan, 0)
ORDER BY seq_tup_read DESC
LIMIT 50`

func (c *pgConn) seqScans(ctx context.Context) ([]seqScan, error) {
	rows, err := c.conn.Query(ctx, seqScansSQL, seqScanMin, seqRowsMin)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (s seqScan, err error) {
		err = r.Scan(&s.schema, &s.name, &s.scans, &s.rows, &s.indexScans, &s.live)
		return s, err
	})
}

func missingIndexes(rows []seqScan) driver.HealthCheck {
	ch := check("missing-indexes", "Missing indexes", aboutMissing)
	if len(rows) == 0 {
		ch.Detail = "No large table is mostly read whole"
		return ch
	}
	ch.Status = driver.HealthWarning
	r := rows[0]
	ch.Detail = fmt.Sprintf("%s read whole %s times, %s rows each", r.name, number(r.scans), number(r.rows/r.scans))
	if len(rows) > 1 {
		ch.Detail = fmt.Sprintf("%s mostly read whole; most, %s, %s times", many(len(rows), "table", "tables"), r.name, number(r.scans))
	}
	for _, r := range limit(rows) {
		ch.Items = append(ch.Items, driver.HealthItem{Schema: r.schema, Name: r.name, Bytes: -1,
			Detail: fmt.Sprintf("%s full scans, %s by index; %s rows", number(r.scans), number(r.indexScans), number(r.live))})
	}
	ch.Action, ch.ActionLabel = driver.HealthActionTables, "Open tables"
	return ch
}

type tableStat struct {
	schema, name string
	live, dead   int64
	// vacuumMs is how long since the table was last vacuumed, -1 never.
	vacuumMs int64
}

const tableStatsSQL = `
SELECT schemaname, relname, n_live_tup, n_dead_tup,
       coalesce((extract(epoch FROM clock_timestamp() - greatest(last_vacuum, last_autovacuum)) * 1000)::bigint, -1)
FROM pg_catalog.pg_stat_user_tables
WHERE n_dead_tup > 0
ORDER BY n_dead_tup DESC
LIMIT 1000`

func (c *pgConn) tableStats(ctx context.Context) ([]tableStat, error) {
	rows, err := c.conn.Query(ctx, tableStatsSQL)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (s tableStat, err error) {
		err = r.Scan(&s.schema, &s.name, &s.live, &s.dead, &s.vacuumMs)
		return s, err
	})
}

func deadShare(t tableStat) float64 {
	if t.live+t.dead == 0 {
		return 0
	}
	return float64(t.dead) / float64(t.live+t.dead)
}

func deadRows(tables []tableStat) driver.HealthCheck {
	ch := check("bloat", "Table bloat", aboutBloat)
	var big []tableStat
	for _, t := range tables {
		if t.live+t.dead >= deadRowsMin {
			big = append(big, t)
		}
	}
	sort.Slice(big, func(i, j int) bool { return deadShare(big[i]) > deadShare(big[j]) })
	if len(big) == 0 || deadShare(big[0]) < 0.005 {
		ch.Detail = "No large table has many dead rows"
		return ch
	}
	top := big[0]
	ch.Detail = fmt.Sprintf("Highest is %s at %s dead rows", top.name, percent(deadShare(top)))
	switch {
	case deadShare(top) >= deadFail:
		ch.Status = driver.HealthFail
	case deadShare(top) >= deadWarn:
		ch.Status = driver.HealthWarning
	}
	for _, t := range big {
		if deadShare(t) < deadWarn || len(ch.Items) >= maxHealthItems {
			break
		}
		ch.Items = append(ch.Items, driver.HealthItem{Schema: t.schema, Name: t.name, Bytes: -1,
			Detail: fmt.Sprintf("%s dead, %s of %s rows", percent(deadShare(t)), number(t.dead), number(t.live+t.dead))})
	}
	if len(ch.Items) > 0 {
		var sql strings.Builder
		sql.WriteString("-- VACUUM frees dead rows for reuse without blocking reads or writes.\n")
		sql.WriteString("-- It must run outside a transaction.\n")
		for _, it := range ch.Items {
			fmt.Fprintf(&sql, "VACUUM (ANALYZE) %s;\n", qident(it.Schema, it.Name))
		}
		ch.Action, ch.ActionLabel, ch.SQL = driver.HealthActionSQL, "Review", sql.String()
	}
	return ch
}

// vacuumDue is true when a table's dead rows are past autovacuum's
// default threshold and it has not been vacuumed lately.
func vacuumDue(t tableStat) bool {
	return t.dead >= 1000 && float64(t.dead) > 50+0.2*float64(t.live) &&
		(t.vacuumMs < 0 || t.vacuumMs > vacuumStale.Milliseconds())
}

func vacuum(tables []tableStat, autovacuum bool) driver.HealthCheck {
	ch := check("vacuum", "Vacuum", aboutVacuum)
	var due []tableStat
	for _, t := range tables {
		if vacuumDue(t) {
			due = append(due, t)
		}
	}
	sort.Slice(due, func(i, j int) bool { return due[i].dead > due[j].dead })
	switch {
	case !autovacuum:
		ch.Status, ch.Detail = driver.HealthFail, "Autovacuum is off on this server"
		if len(due) > 0 {
			ch.Detail += fmt.Sprintf(", and %s due", many(len(due), "table is", "tables are"))
		}
	case len(due) == 0:
		ch.Detail = "Autovacuum is on and keeping up"
		return ch
	default:
		ch.Status = driver.HealthWarning
		ch.Detail = fmt.Sprintf("%s due a vacuum, not vacuumed in the last day", many(len(due), "table is", "tables are"))
	}
	for _, t := range limit(due) {
		last := "never vacuumed"
		if t.vacuumMs >= 0 {
			last = "vacuumed " + duration(t.vacuumMs) + " ago"
		}
		ch.Items = append(ch.Items, driver.HealthItem{Schema: t.schema, Name: t.name, Bytes: -1,
			Detail: fmt.Sprintf("%s dead rows, %s", number(t.dead), last)})
	}
	if len(ch.Items) > 0 {
		var sql strings.Builder
		sql.WriteString("-- VACUUM does not block reads or writes. It must run outside a transaction.\n")
		for _, it := range ch.Items {
			fmt.Fprintf(&sql, "VACUUM (ANALYZE) %s;\n", qident(it.Schema, it.Name))
		}
		ch.Action, ch.ActionLabel, ch.SQL = driver.HealthActionSQL, "Review", sql.String()
	}
	return ch
}

const largestSQL = `
SELECT n.nspname, c.relname, pg_catalog.pg_total_relation_size(c.oid)
FROM pg_catalog.pg_class c
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'm', 'p')
  AND NOT c.relispartition
  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
  AND n.nspname NOT LIKE 'pg\_toast%'
ORDER BY 3 DESC, 1, 2
LIMIT 8`

// largestTables lists the largest tables. A partitioned table counts its
// partitions, which are not listed on their own.
func (c *pgConn) largestTables(ctx context.Context) ([]driver.LargeTable, error) {
	rows, err := c.conn.Query(ctx, strings.Replace(largestSQL, "pg_catalog.pg_total_relation_size(c.oid)",
		`CASE WHEN c.relkind = 'p' THEN (SELECT coalesce(sum(pg_catalog.pg_total_relation_size(t.relid)), 0)::bigint
		      FROM pg_catalog.pg_partition_tree(c.oid) t WHERE t.isleaf)
		 ELSE pg_catalog.pg_total_relation_size(c.oid) END`, 1))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (t driver.LargeTable, err error) {
		err = r.Scan(&t.Schema, &t.Name, &t.Bytes)
		return t, err
	})
}

// --- Wraparound

const wrapSQL = `
SELECT pg_catalog.age(datfrozenxid)::bigint, pg_catalog.mxid_age(datminmxid)::bigint
FROM pg_catalog.pg_database WHERE datname = pg_catalog.current_database()`

func wraparound(xid, mxid int64) driver.HealthCheck {
	ch := check("wraparound", "Transaction ID wraparound", aboutWrap)
	used := float64(max(xid, mxid)) / wrapLimit
	ch.Detail = strings.Replace(percent(used), "under", "Under", 1) + " of the limit used"
	if mxid > xid {
		ch.Detail += ", by multixact IDs"
	}
	switch {
	case used >= wrapFail:
		ch.Status = driver.HealthFail
	case used >= wrapWarn:
		ch.Status = driver.HealthWarning
	}
	if ch.Status != driver.HealthPass {
		ch.Detail += "; vacuum the oldest tables"
		ch.SQL = "-- Freezes old rows in every table of this database. It can take long on a large\n" +
			"-- database and must run outside a transaction.\nVACUUM (FREEZE, VERBOSE);\n"
		ch.Action, ch.ActionLabel = driver.HealthActionSQL, "Review"
	}
	return ch
}

// --- Sequences

type sequenceStat struct {
	schema, name    string
	last, max       int64
	column, colType string
}

// sequencesSQL lists sequences in use with the column each fills, whose
// type may hold fewer values than the sequence. last_value is null for
// one never used, or one this user may not read.
const sequencesSQL = `
SELECT s.schemaname, s.sequencename, s.last_value, s.max_value,
       coalesce(dep.col, ''), coalesce(dep.typ, '')
FROM pg_catalog.pg_sequences s
JOIN pg_catalog.pg_namespace n ON n.nspname = s.schemaname
JOIN pg_catalog.pg_class c ON c.relnamespace = n.oid AND c.relname = s.sequencename
LEFT JOIN LATERAL (
  SELECT t.relname || '.' || a.attname AS col, pg_catalog.format_type(a.atttypid, NULL) AS typ
  FROM pg_catalog.pg_depend d
  JOIN pg_catalog.pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
  JOIN pg_catalog.pg_class t ON t.oid = d.refobjid
  WHERE d.classid = 'pg_catalog.pg_class'::regclass AND d.objid = c.oid
    AND d.refclassid = 'pg_catalog.pg_class'::regclass AND d.deptype IN ('a', 'i')
  LIMIT 1) dep ON true
WHERE s.last_value IS NOT NULL AND s.increment_by > 0
LIMIT 5000`

func (c *pgConn) sequences(ctx context.Context) ([]sequenceStat, error) {
	rows, err := c.conn.Query(ctx, sequencesSQL)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (s sequenceStat, err error) {
		err = r.Scan(&s.schema, &s.name, &s.last, &s.max, &s.column, &s.colType)
		return s, err
	})
}

// sequenceLimit is the largest value a sequence can hand out: its own
// maximum, or the largest its column's type holds.
func sequenceLimit(s sequenceStat) int64 {
	m := s.max
	switch s.colType {
	case "smallint":
		m = min(m, math.MaxInt16)
	case "integer":
		m = min(m, math.MaxInt32)
	}
	return m
}

func sequenceShare(s sequenceStat) float64 {
	l := sequenceLimit(s)
	if l <= 0 {
		return 0
	}
	return float64(s.last) / float64(l)
}

func sequenceLimits(rows []sequenceStat) driver.HealthCheck {
	ch := check("sequences", "Sequence limits", aboutSequences)
	if len(rows) == 0 {
		ch.Detail = "No sequence has been used yet"
		return ch
	}
	sort.Slice(rows, func(i, j int) bool { return sequenceShare(rows[i]) > sequenceShare(rows[j]) })
	top := rows[0]
	ch.Detail = fmt.Sprintf("Closest is %s at %s", top.name, percent(sequenceShare(top)))
	if sequenceLimit(top) < top.max && top.column != "" {
		ch.Detail += " of its " + top.colType + " column"
	}
	switch {
	case sequenceShare(top) >= seqFail:
		ch.Status = driver.HealthFail
	case sequenceShare(top) >= seqWarn:
		ch.Status = driver.HealthWarning
	}
	for _, s := range rows {
		if sequenceShare(s) < seqWarn || len(ch.Items) >= maxHealthItems {
			break
		}
		detail := fmt.Sprintf("%s used, at %s of %s", percent(sequenceShare(s)), number(s.last), number(sequenceLimit(s)))
		if s.column != "" {
			detail += ", fills " + s.column + " (" + s.colType + ")"
		}
		ch.Items = append(ch.Items, driver.HealthItem{Schema: s.schema, Name: s.name, Bytes: -1, Detail: detail})
	}
	return ch
}

// --- Replication

type replica struct {
	name  string
	lagMs int64
}

type slot struct {
	name     string
	active   bool
	retained int64
}

type replicationState struct {
	recovery bool
	// replayMs is how long since a replica replayed its last
	// transaction, -1 unknown; caughtUp is true when it has replayed
	// everything it received.
	replayMs int64
	caughtUp bool
	replicas []replica
	slots    []slot
}

const replicasSQL = `
SELECT coalesce(nullif(application_name, ''), coalesce(host(client_addr), 'local')),
       coalesce((extract(epoch FROM replay_lag) * 1000)::bigint, -1)
FROM pg_catalog.pg_stat_replication
ORDER BY 1`

const slotsSQL = `
SELECT slot_name, active,
       coalesce(pg_catalog.pg_wal_lsn_diff(pg_catalog.pg_current_wal_lsn(), restart_lsn), 0)::bigint
FROM pg_catalog.pg_replication_slots
ORDER BY 3 DESC`

const replaySQL = `
SELECT coalesce((extract(epoch FROM clock_timestamp() - pg_catalog.pg_last_xact_replay_timestamp()) * 1000)::bigint, -1),
       coalesce(pg_catalog.pg_last_wal_receive_lsn() = pg_catalog.pg_last_wal_replay_lsn(), false)`

func (c *pgConn) replication(ctx context.Context, recovery bool) (replicationState, error) {
	r := replicationState{recovery: recovery, replayMs: -1}
	if recovery {
		err := c.conn.QueryRow(ctx, replaySQL).Scan(&r.replayMs, &r.caughtUp)
		return r, err
	}
	rows, err := c.conn.Query(ctx, replicasSQL)
	if err != nil {
		return r, err
	}
	if r.replicas, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (x replica, err error) {
		err = row.Scan(&x.name, &x.lagMs)
		return x, err
	}); err != nil {
		return r, err
	}
	rows, err = c.conn.Query(ctx, slotsSQL)
	if err != nil {
		return r, err
	}
	r.slots, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (s slot, err error) {
		err = row.Scan(&s.name, &s.active, &s.retained)
		return s, err
	})
	return r, err
}

func replication(r replicationState) driver.HealthCheck {
	ch := check("replication", "Replication", aboutReplication)
	if r.recovery {
		switch {
		case r.caughtUp:
			ch.Detail = "This server is a replica and has replayed all it received"
		case r.replayMs < 0:
			ch.Detail = "This server is a replica and has not replayed anything yet"
		default:
			ch.Detail = "This server is a replica, " + duration(r.replayMs) + " behind"
			ch.Status = lagStatus(r.replayMs)
		}
		return ch
	}
	var stale []slot
	for _, s := range r.slots {
		if !s.active && s.retained >= slotWarnBytes {
			stale = append(stale, s)
		}
	}
	if len(r.replicas) == 0 && len(stale) == 0 {
		ch.Status, ch.Detail = driver.HealthSkipped, "No replica streams from this server"
		return ch
	}
	worst := int64(-1)
	for _, x := range r.replicas {
		worst = max(worst, x.lagMs)
		detail := "lag unknown"
		if x.lagMs >= 0 {
			detail = duration(x.lagMs) + " behind"
		}
		ch.Items = append(ch.Items, driver.HealthItem{Name: x.name, Bytes: -1, Detail: detail})
	}
	switch {
	case len(r.replicas) == 0:
		ch.Detail = "No replica streams from this server"
	case worst >= 0:
		ch.Detail = fmt.Sprintf("%s behind on %s", duration(worst), many(len(r.replicas), "replica", "replicas"))
		if len(r.replicas) > 1 {
			ch.Detail = fmt.Sprintf("At most %s behind on %s", duration(worst), many(len(r.replicas), "replica", "replicas"))
		}
		ch.Status = lagStatus(worst)
	default:
		ch.Detail = fmt.Sprintf("%s; lag is unknown while idle, or to users without pg_monitor", many(len(r.replicas), "replica", "replicas"))
	}
	if len(stale) > 0 {
		var kept int64
		for _, s := range stale {
			kept += s.retained
			ch.Items = append(ch.Items, driver.HealthItem{Name: s.name, Bytes: s.retained,
				Detail: "inactive slot keeping " + byteSize(s.retained) + " of WAL"})
		}
		ch.Detail += fmt.Sprintf("; %s keeping %s of WAL", many(len(stale), "inactive slot", "inactive slots"), byteSize(kept))
		st := driver.HealthWarning
		if kept >= slotFailBytes {
			st = driver.HealthFail
		}
		if rank(st) > rank(ch.Status) {
			ch.Status = st
		}
		var sql strings.Builder
		sql.WriteString("-- An inactive slot keeps every WAL file its consumer has not read, until the disk\n")
		sql.WriteString("-- fills. Drop it only when its replica or consumer is gone for good.\n")
		for _, s := range stale {
			fmt.Fprintf(&sql, "SELECT pg_drop_replication_slot(%s); -- %s\n", quoteLiteral(s.name), byteSize(s.retained))
		}
		ch.Action, ch.ActionLabel, ch.SQL = driver.HealthActionSQL, "Review", sql.String()
	}
	return ch
}

func lagStatus(ms int64) driver.HealthStatus {
	switch {
	case ms >= lagFail.Milliseconds():
		return driver.HealthFail
	case ms >= lagWarn.Milliseconds():
		return driver.HealthWarning
	}
	return driver.HealthPass
}

func rank(s driver.HealthStatus) int {
	switch s {
	case driver.HealthFail:
		return 3
	case driver.HealthWarning:
		return 2
	case driver.HealthPass:
		return 1
	}
	return 0
}

func quoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// --- Words

func limit[T any](s []T) []T {
	if len(s) > maxHealthItems {
		return s[:maxHealthItems]
	}
	return s
}

func many(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return number(int64(n)) + " " + many
}

// number writes n with thousands separated by commas.
func number(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// percent writes a share, with a decimal only when it is small.
func percent(f float64) string {
	p := f * 100
	switch {
	case p == 0:
		return "0%"
	case p < 0.01:
		return "under 0.01%"
	case p < 1:
		return strconv.FormatFloat(p, 'f', 2, 64) + "%"
	case p < 10:
		return strconv.FormatFloat(p, 'f', 1, 64) + "%"
	}
	return strconv.FormatFloat(math.Floor(p), 'f', 0, 64) + "%"
}

func duration(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	switch {
	case d < time.Second:
		return strconv.FormatInt(ms, 10) + " ms"
	case d < time.Minute:
		return strconv.FormatFloat(d.Seconds(), 'f', 0, 64) + " s"
	case d < time.Hour:
		return strconv.Itoa(int(d.Minutes())) + " min"
	case d < 48*time.Hour:
		return strconv.Itoa(int(d.Hours())) + " h"
	}
	return strconv.Itoa(int(d.Hours()/24)) + " days"
}

func byteSize(n int64) string {
	const unit = 1024
	if n < unit {
		return strconv.FormatInt(n, 10) + " B"
	}
	units := []string{"kB", "MB", "GB", "TB", "PB"}
	f := float64(n) / unit
	i := 0
	for f >= unit && i < len(units)-1 {
		f /= unit
		i++
	}
	if f < 10 {
		return strconv.FormatFloat(f, 'f', 1, 64) + " " + units[i]
	}
	return strconv.FormatFloat(f, 'f', 0, 64) + " " + units[i]
}
