package mssql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
	hk "github.com/suberahq/rida/internal/driver/healthkit"
)

const (
	// checkTimeout bounds each check's query.
	checkTimeout = 20 * time.Second
	// A missing index SQL Server has wanted this often, for this much of
	// a query's cost, is worth a look.
	missingUsesMin   = 10
	missingImpactMin = 50
	logWarn          = 0.75
	logFail          = 0.90
)

const (
	aboutMissing  = "Indexes SQL Server's optimizer wanted while planning queries since the server started, by how much they would have cut the queries' cost."
	aboutIdentity = "How close each IDENTITY column is to the largest value its type can hold. Past it, inserts fail."
	aboutLog      = "How full the database's transaction log is, and what keeps SQL Server from reusing it."
)

// Health runs the checks on the server's sessions and this database.
// Sessions, index use and the cache's figures need VIEW SERVER STATE;
// without it the checks that need them are skipped.
func (c *msConn) Health(ctx context.Context) (driver.Health, error) {
	h := hk.New("SQL Server")
	// This runs on the monitor connection, so the setting stays there.
	_ = c.exec(ctx, "SET LOCK_TIMEOUT 3000")

	var dbBytes sql.NullInt64
	var maxConn int
	if err := c.timed(ctx, func(ctx context.Context) error {
		return c.queryRow(ctx, "SELECT (SELECT SUM(CAST(size AS bigint)) * 8192 FROM sys.database_files), @@MAX_CONNECTIONS",
			nil, &dbBytes, &maxConn)
	}); err == nil {
		h.MaxConnections = maxConn
		if dbBytes.Valid {
			h.DatabaseBytes = dbBytes.Int64
		}
	} else if c.IsClosed() {
		return h, err
	}
	var upMs int64
	if c.timed(ctx, func(ctx context.Context) error {
		return c.queryRow(ctx, "SELECT DATEDIFF_BIG(millisecond, sqlserver_start_time, SYSDATETIME()) FROM sys.dm_os_sys_info", nil, &upMs)
	}) == nil {
		h.StatsSinceMs = upMs
	}
	var hit sql.NullFloat64
	if c.timed(ctx, func(ctx context.Context) error {
		return c.queryRow(ctx, `SELECT CAST(a.cntr_value AS float) / NULLIF(b.cntr_value, 0)
			FROM sys.dm_os_performance_counters a JOIN sys.dm_os_performance_counters b ON b.object_name = a.object_name
			WHERE a.counter_name = 'Buffer cache hit ratio' AND b.counter_name = 'Buffer cache hit ratio base'
			  AND a.object_name LIKE '%Buffer Manager%'`, nil, &hit)
	}) == nil && hit.Valid {
		h.CacheHit = math.Min(1, math.Max(0, hit.Float64))
	}

	var sessions []hk.Session
	act, serr := c.Activity(ctx)
	if serr == nil {
		sessions = hk.Sessions(act)
		hk.Figures(&h, sessions)
	} else if c.IsClosed() {
		return h, serr
	}
	sessionCheck := func(id, name, about string, f func() driver.HealthCheck) driver.HealthCheck {
		if serr != nil {
			return hk.Skipped(id, name, about, "Could not run: "+checkError(serr))
		}
		return f()
	}
	// SQL Server stops another session's statement only by ending it.
	h.Checks = append(h.Checks,
		sessionCheck("slow-queries", "Long-running queries", hk.AboutSlow, func() driver.HealthCheck {
			return hk.SlowQueries(sessions, "View and end")
		}),
		sessionCheck("idle-transactions", "Idle transactions", hk.AboutIdle, func() driver.HealthCheck {
			return hk.IdleTransactions(sessions)
		}),
	)

	run := func(id, name, about string, f func(ctx context.Context) (driver.HealthCheck, error)) {
		var ch driver.HealthCheck
		err := c.timed(ctx, func(ctx context.Context) (err error) {
			ch, err = f(ctx)
			return err
		})
		if err != nil {
			ch = hk.Skipped(id, name, about, "Could not run: "+checkError(err))
		}
		h.Checks = append(h.Checks, ch)
	}
	run("unused-indexes", "Unused indexes", hk.AboutUnused, func(ctx context.Context) (driver.HealthCheck, error) {
		if h.StatsSinceMs < 0 {
			// Index use counts from the server's start, which this user
			// may not read.
			return hk.Skipped("unused-indexes", "Unused indexes", hk.AboutUnused,
				"Could not run: "+checkError(errNoServerState)), nil
		}
		rows, err := c.unusedIndexes(ctx)
		return hk.UnusedIndexes(rows, h.StatsSinceMs,
			"ALTER INDEX … DISABLE first keeps an index's definition while you see that no query slows down.",
			func(i hk.Index) string {
				return fmt.Sprintf("DROP INDEX %s ON %s;", dialect{}.QuoteIdent(i.Name), dialect{}.table(i.Schema, i.Table))
			}), err
	})
	run("missing-indexes", "Missing indexes", aboutMissing, func(ctx context.Context) (driver.HealthCheck, error) {
		rows, err := c.missingIndexes(ctx)
		return missingIndexes(rows), err
	})
	run("identity", "IDENTITY limits", aboutIdentity, func(ctx context.Context) (driver.HealthCheck, error) {
		rows, err := c.identities(ctx)
		return hk.CounterLimits("identity", "IDENTITY limits", aboutIdentity, rows, widen), err
	})
	run("log-space", "Transaction log", aboutLog, func(ctx context.Context) (driver.HealthCheck, error) {
		return c.logSpace(ctx)
	})
	h.Checks = append(h.Checks, sessionCheck("connections", "Connection usage", hk.AboutConnections, func() driver.HealthCheck {
		return hk.ConnectionUse(sessions, h.MaxConnections)
	}))

	if err := c.timed(ctx, func(ctx context.Context) (err error) {
		h.Largest, err = c.largestTables(ctx)
		return err
	}); err != nil || h.Largest == nil {
		h.Largest = []driver.LargeTable{}
	}
	if c.IsClosed() {
		return h, errors.New("the connection was lost while checking")
	}
	return h, nil
}

// errNoServerState is a check that needs VIEW SERVER STATE.
var errNoServerState = errors.New("VIEW SERVER STATE is needed")

// timed runs one check's queries under the check's time limit.
func (c *msConn) timed(ctx context.Context, f func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	return f(ctx)
}

// checkError puts a failed check's error in words.
func checkError(err error) string {
	if errors.Is(err, errNoServerState) {
		return "this user may not read the statistics it needs; it needs VIEW SERVER STATE"
	}
	switch number(err) {
	case 297, 300, 229, 15151:
		return "this user may not read the statistics it needs; it needs VIEW SERVER STATE"
	case 1222:
		return "a table it reads is locked by another session"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "it took longer than " + checkTimeout.String()
	}
	return err.Error()
}

// unusedIndexesSQL lists this database's nonclustered indexes no query
// has read since the server started, leaving out primary keys, unique
// indexes and those of the system's own tables.
const unusedIndexesSQL = `
SELECT TOP (200) s.name, i.name, o.name,
       ISNULL((SELECT SUM(ps.used_page_count) * 8192 FROM sys.dm_db_partition_stats ps
               WHERE ps.object_id = i.object_id AND ps.index_id = i.index_id), -1)
FROM sys.indexes i
JOIN sys.objects o ON o.object_id = i.object_id AND o.type = 'U' AND o.is_ms_shipped = 0
JOIN sys.schemas s ON s.schema_id = o.schema_id
LEFT JOIN sys.dm_db_index_usage_stats u ON u.database_id = DB_ID() AND u.object_id = i.object_id AND u.index_id = i.index_id
WHERE i.type IN (2, 6) AND i.is_primary_key = 0 AND i.is_unique = 0 AND i.is_unique_constraint = 0
  AND i.is_disabled = 0 AND i.is_hypothetical = 0
  AND ISNULL(u.user_seeks, 0) + ISNULL(u.user_scans, 0) + ISNULL(u.user_lookups, 0) = 0
ORDER BY 4 DESC, 1, 3, 2`

func (c *msConn) unusedIndexes(ctx context.Context) ([]hk.Index, error) {
	rows, err := c.queryRows(ctx, unusedIndexesSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []hk.Index
	for rows.Next() {
		var i hk.Index
		if err := rows.Scan(&i.Schema, &i.Name, &i.Table, &i.Bytes); err != nil {
			return nil, c.fail(ctx, err)
		}
		out = append(out, i)
	}
	return out, c.fail(ctx, rows.Err())
}

type missingIndex struct {
	schema, table                  string
	equality, inequality, included string
	uses                           int64
	impact, gain                   float64
}

// missingIndexesSQL lists the indexes the optimizer wanted for this
// database's tables, by how much cost they would have saved in all.
const missingIndexesSQL = `
SELECT TOP (200) OBJECT_SCHEMA_NAME(d.object_id), OBJECT_NAME(d.object_id),
       ISNULL(d.equality_columns, ''), ISNULL(d.inequality_columns, ''), ISNULL(d.included_columns, ''),
       s.user_seeks + s.user_scans, s.avg_user_impact,
       s.avg_total_user_cost * s.avg_user_impact / 100.0 * (s.user_seeks + s.user_scans)
FROM sys.dm_db_missing_index_details d
JOIN sys.dm_db_missing_index_groups g ON g.index_handle = d.index_handle
JOIN sys.dm_db_missing_index_group_stats s ON s.group_handle = g.index_group_handle
WHERE d.database_id = DB_ID() AND s.user_seeks + s.user_scans >= @p1 AND s.avg_user_impact >= @p2
ORDER BY 8 DESC`

func (c *msConn) missingIndexes(ctx context.Context) ([]missingIndex, error) {
	rows, err := c.queryRows(ctx, missingIndexesSQL, missingUsesMin, missingImpactMin)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []missingIndex
	for rows.Next() {
		var m missingIndex
		if err := rows.Scan(&m.schema, &m.table, &m.equality, &m.inequality, &m.included, &m.uses, &m.impact, &m.gain); err != nil {
			return nil, c.fail(ctx, err)
		}
		if m.schema != "" && m.table != "" {
			out = append(out, m)
		}
	}
	return out, c.fail(ctx, rows.Err())
}

func missingIndexes(rows []missingIndex) driver.HealthCheck {
	ch := hk.Check("missing-indexes", "Missing indexes", aboutMissing)
	if len(rows) == 0 {
		ch.Detail = "SQL Server has not wanted an index often enough to say"
		return ch
	}
	ch.Status = driver.HealthWarning
	r := rows[0]
	ch.Detail = fmt.Sprintf("An index on %s would cut %s of the cost of %s", r.table, hk.Percent(r.impact/100), hk.Many(int(r.uses), "query", "queries"))
	if len(rows) > 1 {
		ch.Detail = fmt.Sprintf("%s wanted; the most, on %s, for %s", hk.Many(len(rows), "index", "indexes"), r.table, hk.Many(int(r.uses), "query", "queries"))
	}
	var b strings.Builder
	b.WriteString("-- Indexes SQL Server's optimizer wanted since the server started, the most useful first.\n")
	b.WriteString("-- Each speeds the queries that wanted it and slows writes to its table; some overlap.\n")
	b.WriteString("-- ONLINE = ON, where the edition has it, keeps the table writable while the index is built.\n")
	type wanted struct {
		schema, table string
		keys          []string
		cols          map[string]bool
	}
	var chosen []wanted
	// covered is an index another, more useful, already gives: one on the
	// same table led by the same keys, with its columns too.
	covered := func(r missingIndex, keys, included []string) bool {
		for _, w := range chosen {
			if w.schema != r.schema || w.table != r.table || len(keys) > len(w.keys) {
				continue
			}
			same := true
			for i, k := range keys {
				same = same && w.keys[i] == k
			}
			for _, col := range included {
				same = same && w.cols[col]
			}
			if same {
				return true
			}
		}
		return false
	}
	for _, r := range hk.Limit(rows) {
		keys := append(bracketList(r.equality), bracketList(r.inequality)...)
		included := bracketList(r.included)
		if len(keys) == 0 || covered(r, keys, included) {
			continue
		}
		w := wanted{schema: r.schema, table: r.table, keys: keys, cols: map[string]bool{}}
		for _, col := range append(append([]string{}, keys...), included...) {
			w.cols[col] = true
		}
		chosen = append(chosen, w)
		cols := strings.Join(keys, ", ")
		if r.included != "" {
			cols += "; also " + strings.Join(bracketList(r.included), ", ")
		}
		ch.Items = append(ch.Items, driver.HealthItem{Schema: r.schema, Name: r.table, Bytes: -1,
			Detail: fmt.Sprintf("on %s; cuts %s of the cost of %s", cols, hk.Percent(r.impact/100), hk.Many(int(r.uses), "query", "queries"))})
		fmt.Fprintf(&b, "%s -- %s, %s\n", indexSQL(r.schema, r.table, keys, included), hk.Many(int(r.uses), "query", "queries"),
			hk.Percent(r.impact/100))
	}
	ch.Action, ch.ActionLabel, ch.SQL = driver.HealthActionSQL, "Review", b.String()
	return ch
}

// bracketList splits a list of bracketed names, "[a], [b]]c]", into
// the names.
func bracketList(s string) []string {
	var out []string
	var name strings.Builder
	in := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case !in && ch == '[':
			in = true
			name.Reset()
		case in && ch == ']' && i+1 < len(s) && s[i+1] == ']':
			name.WriteByte(']')
			i++
		case in && ch == ']':
			in = false
			out = append(out, name.String())
		case in:
			name.WriteByte(ch)
		}
	}
	return out
}

// identitiesSQL lists this database's IDENTITY columns, with the last
// value each gave and the most its type holds.
const identitiesSQL = `
SELECT s.name, o.name, ic.name, t.name, ic.precision,
       ISNULL(ABS(CAST(ic.last_value AS decimal(38, 0))), 0), ISNULL(CAST(ic.increment_value AS decimal(38, 0)), 1)
FROM sys.identity_columns ic
JOIN sys.objects o ON o.object_id = ic.object_id AND o.type = 'U' AND o.is_ms_shipped = 0
JOIN sys.schemas s ON s.schema_id = o.schema_id
JOIN sys.types t ON t.user_type_id = ic.system_type_id`

func (c *msConn) identities(ctx context.Context) ([]hk.Counter, error) {
	rows, err := c.queryRows(ctx, identitiesSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []hk.Counter{}
	for rows.Next() {
		var k hk.Counter
		var precision int
		var last, step string
		if err := rows.Scan(&k.Schema, &k.Table, &k.Column, &k.Type, &precision, &last, &step); err != nil {
			return nil, c.fail(ctx, err)
		}
		switch k.Type {
		case "tinyint":
			k.Max = 255
		case "smallint":
			k.Max = 32767
		case "int":
			k.Max = 2147483647
		case "bigint":
			k.Max = 9223372036854775807
		case "decimal", "numeric":
			k.Max = math.Pow10(precision) - 1
			k.Type = fmt.Sprintf("%s(%d, 0)", k.Type, precision)
		default:
			continue
		}
		fmt.Sscan(last, &k.Value)
		out = append(out, k)
	}
	return out, c.fail(ctx, rows.Err())
}

// widen is the statement that gives an IDENTITY column room.
func widen(k hk.Counter) string {
	wider := "bigint"
	switch k.Type {
	case "tinyint":
		wider = "smallint"
	case "smallint":
		wider = "int"
	case "bigint":
		wider = "decimal(38, 0)"
	}
	if strings.HasPrefix(k.Type, "decimal(38") || strings.HasPrefix(k.Type, "numeric(38") {
		return fmt.Sprintf("-- %s.%s is already %s, the widest there is.", k.Table, k.Column, k.Type)
	}
	return fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s %s NOT NULL; -- drop and make again its keys, indexes and foreign keys first",
		dialect{}.table(k.Schema, k.Table), dialect{}.QuoteIdent(k.Column), strings.ToUpper(wider))
}

// logSpace weighs how full the transaction log is.
func (c *msConn) logSpace(ctx context.Context) (driver.HealthCheck, error) {
	ch := hk.Check("log-space", "Transaction log", aboutLog)
	var size int64
	var used float64
	var wait, recovery string
	err := c.queryRow(ctx, `SELECT l.total_log_size_in_bytes, l.used_log_space_in_percent, d.log_reuse_wait_desc, d.recovery_model_desc
		FROM sys.dm_db_log_space_usage l JOIN sys.databases d ON d.database_id = DB_ID()`, nil, &size, &used, &wait, &recovery)
	if err != nil {
		return ch, err
	}
	share := used / 100
	ch.Detail = fmt.Sprintf("%s of the %s log in use", hk.Percent(share), hk.ByteSize(size))
	switch {
	case share >= logFail:
		ch.Status = driver.HealthFail
	case share >= logWarn:
		ch.Status = driver.HealthWarning
	}
	reason := map[string]string{
		"LOG_BACKUP":               "it waits for a log backup; the database uses the " + strings.ToLower(recovery) + " recovery model",
		"ACTIVE_TRANSACTION":       "an open transaction keeps it",
		"REPLICATION":              "replication has not read it yet",
		"AVAILABILITY_REPLICA":     "an availability group replica has not received it yet",
		"ACTIVE_BACKUP_OR_RESTORE": "a backup or restore is running",
		"CHECKPOINT":               "it waits for a checkpoint",
	}[wait]
	if reason != "" && ch.Status != driver.HealthPass {
		ch.Detail += "; " + reason
		ch.Items = append(ch.Items, driver.HealthItem{Name: wait, Bytes: -1, Detail: reason})
		if wait == "ACTIVE_TRANSACTION" {
			ch.Action, ch.ActionLabel = driver.HealthActionActivity, "View sessions"
		}
	}
	return ch, nil
}

func (c *msConn) largestTables(ctx context.Context) ([]driver.LargeTable, error) {
	rows, err := c.queryRows(ctx, `SELECT TOP (8) s.name, o.name, SUM(ps.reserved_page_count) * 8192
		FROM sys.dm_db_partition_stats ps
		JOIN sys.objects o ON o.object_id = ps.object_id AND o.type = 'U' AND o.is_ms_shipped = 0
		JOIN sys.schemas s ON s.schema_id = o.schema_id
		GROUP BY s.name, o.name
		ORDER BY 3 DESC, 1, 2`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []driver.LargeTable{}
	for rows.Next() {
		var t driver.LargeTable
		if err := rows.Scan(&t.Schema, &t.Name, &t.Bytes); err != nil {
			return nil, c.fail(ctx, err)
		}
		out = append(out, t)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Bytes > out[j].Bytes })
	return out, c.fail(ctx, rows.Err())
}

var _ driver.HealthConn = (*msConn)(nil)
