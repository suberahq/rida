package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/suberahq/rida/internal/driver"
	hk "github.com/suberahq/rida/internal/driver/healthkit"
)

const (
	// checkTimeout bounds each check's query.
	checkTimeout = 20 * time.Second
	// A large table whose rows are mostly read by full scans, about this
	// many times over, may lack an index.
	fullScansMin = 50
	fullRowsMin  = 10000
	fullShare    = 0.90
	lagWarn      = 30 * time.Second
	lagFail      = 5 * time.Minute
)

const (
	aboutMissing     = "Large tables whose rows are mostly read by full scans rather than through an index, from performance_schema. A query filtering them may need one."
	aboutCounters    = "How close each AUTO_INCREMENT column is to the largest value its type can hold. Past it, inserts fail."
	aboutReplication = "Whether this server replicates from another, whether both replication threads run, and how far behind it is."
)

// Health runs the checks on the server's sessions and on the tables of
// every database the user can see. Most read performance_schema, which
// counts since the server started; without it they are skipped.
func (c *mysqlConn) Health(ctx context.Context) (driver.Health, error) {
	engine := "MySQL"
	if c.mariadb {
		engine = "MariaDB"
	}
	h := hk.New(engine)
	// information_schema caches table statistics for a day on MySQL 8;
	// the checks read them fresh. MariaDB has no such setting.
	if !c.mariadb {
		_ = c.exec(ctx, "SET SESSION information_schema_stats_expiry = 0")
	}

	status := c.globalStatus(ctx)
	if v, ok := status["Uptime"]; ok {
		h.StatsSinceMs = int64(v * 1000)
	}
	if req, ok := status["Innodb_buffer_pool_read_requests"]; ok && req > 0 {
		h.CacheHit = math.Max(0, 1-status["Innodb_buffer_pool_reads"]/req)
	}
	var dbBytes sql.NullInt64
	var maxConn int
	if err := c.timed(ctx, func(ctx context.Context) error {
		return c.queryRow(ctx, `SELECT (SELECT SUM(DATA_LENGTH + INDEX_LENGTH) FROM information_schema.TABLES
			WHERE TABLE_SCHEMA NOT IN (`+system+`)), @@max_connections`, nil, &dbBytes, &maxConn)
	}); err == nil {
		h.DatabaseBytes, h.MaxConnections = dbBytes.Int64, maxConn
	} else if c.IsClosed() {
		return h, err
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
	h.Checks = append(h.Checks,
		sessionCheck("slow-queries", "Long-running queries", hk.AboutSlow, func() driver.HealthCheck {
			return hk.SlowQueries(sessions, "View and cancel")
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
	var perfOff bool
	_ = c.queryRow(ctx, "SELECT @@performance_schema = 0", nil, &perfOff)
	perf := func(id, name, about string, f func(ctx context.Context) (driver.HealthCheck, error)) {
		if perfOff {
			h.Checks = append(h.Checks, hk.Skipped(id, name, about, "performance_schema is off on this server, so index use is not counted"))
			return
		}
		run(id, name, about, f)
	}
	perf("unused-indexes", "Unused indexes", hk.AboutUnused, func(ctx context.Context) (driver.HealthCheck, error) {
		rows, err := c.unusedIndexes(ctx)
		note := "Dropping an index blocks writes to its table only briefly."
		if !c.mariadb {
			note = "ALTER TABLE … ALTER INDEX … INVISIBLE first hides an index from queries, to see that none slows down."
		}
		return hk.UnusedIndexes(rows, h.StatsSinceMs, note, func(i hk.Index) string {
			return fmt.Sprintf("ALTER TABLE %s DROP INDEX %s;", qualified(i.Schema, i.Table), quoteIdent(i.Name))
		}), err
	})
	perf("missing-indexes", "Missing indexes", aboutMissing, func(ctx context.Context) (driver.HealthCheck, error) {
		rows, err := c.fullScans(ctx)
		return missingIndexes(rows), err
	})
	run("auto-increment", "AUTO_INCREMENT limits", aboutCounters, func(ctx context.Context) (driver.HealthCheck, error) {
		rows, err := c.counters(ctx)
		return hk.CounterLimits("auto-increment", "AUTO_INCREMENT limits", aboutCounters, rows, widen), err
	})
	run("replication", "Replication", aboutReplication, func(ctx context.Context) (driver.HealthCheck, error) {
		return c.replication(ctx)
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

// timed runs one check's queries under the check's time limit.
func (c *mysqlConn) timed(ctx context.Context, f func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	return f(ctx)
}

// checkError puts a failed check's error in words.
func checkError(err error) string {
	var me *gomysql.MySQLError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "it took longer than " + checkTimeout.String()
	case errors.As(err, &me) && (me.Number == 1142 || me.Number == 1227 || me.Number == 1044):
		return "this user may not read the statistics it needs"
	case errors.As(err, &me):
		return me.Message
	}
	return err.Error()
}

// globalStatus reads the server's counters the checks use.
func (c *mysqlConn) globalStatus(ctx context.Context) map[string]float64 {
	out := map[string]float64{}
	_ = c.timed(ctx, func(ctx context.Context) error {
		rows, err := c.queryRows(ctx, `SHOW GLOBAL STATUS WHERE Variable_name IN
			('Uptime', 'Innodb_buffer_pool_reads', 'Innodb_buffer_pool_read_requests')`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var name, value string
			if rows.Scan(&name, &value) == nil {
				if f, err := strconv.ParseFloat(value, 64); err == nil {
					out[name] = f
				}
			}
		}
		return rows.Err()
	})
	return out
}

func qualified(schema, name string) string { return quoteIdent(schema) + "." + quoteIdent(name) }

func quoteIdent(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }

// unusedIndexesSQL lists the indexes no statement has read since the
// server started, leaving out primary keys and unique indexes. Sizes come
// from InnoDB's statistics, -1 when the user may not read them.
const unusedIndexesSQL = `
SELECT u.OBJECT_SCHEMA, u.INDEX_NAME, u.OBJECT_NAME, %s
FROM performance_schema.table_io_waits_summary_by_index_usage u
WHERE u.INDEX_NAME IS NOT NULL AND u.INDEX_NAME <> 'PRIMARY' AND u.COUNT_READ = 0
  AND u.OBJECT_SCHEMA NOT IN (` + system + `)
  AND NOT EXISTS (SELECT 1 FROM information_schema.STATISTICS s WHERE s.TABLE_SCHEMA = u.OBJECT_SCHEMA
      AND s.TABLE_NAME = u.OBJECT_NAME AND s.INDEX_NAME = u.INDEX_NAME AND s.NON_UNIQUE = 0)
  AND EXISTS (SELECT 1 FROM information_schema.STATISTICS s WHERE s.TABLE_SCHEMA = u.OBJECT_SCHEMA
      AND s.TABLE_NAME = u.OBJECT_NAME AND s.INDEX_NAME = u.INDEX_NAME)
ORDER BY 1, 3, 2
LIMIT 200`

const indexSizeSQL = `IFNULL((SELECT s.stat_value * @@innodb_page_size FROM mysql.innodb_index_stats s
    WHERE s.database_name = u.OBJECT_SCHEMA AND s.table_name = u.OBJECT_NAME AND s.index_name = u.INDEX_NAME
      AND s.stat_name = 'size'), -1)`

func (c *mysqlConn) unusedIndexes(ctx context.Context) ([]hk.Index, error) {
	rows, err := c.indexRows(ctx, fmt.Sprintf(unusedIndexesSQL, indexSizeSQL))
	if err != nil && ctx.Err() == nil && !c.IsClosed() {
		// Without access to mysql.innodb_index_stats, sizes are unknown.
		rows, err = c.indexRows(ctx, fmt.Sprintf(unusedIndexesSQL, "-1"))
	}
	return rows, err
}

func (c *mysqlConn) indexRows(ctx context.Context, q string) ([]hk.Index, error) {
	rows, err := c.queryRows(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []hk.Index
	for rows.Next() {
		var i hk.Index
		if err := rows.Scan(&i.Schema, &i.Name, &i.Table, &i.Bytes); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

type fullScan struct {
	schema, name             string
	fullRows, indexRows, est int64
}

// fullScansSQL lists large tables by the rows read from them without an
// index, against those read through one.
const fullScansSQL = `
SELECT u.OBJECT_SCHEMA, u.OBJECT_NAME,
       SUM(CASE WHEN u.INDEX_NAME IS NULL THEN u.COUNT_READ ELSE 0 END),
       SUM(CASE WHEN u.INDEX_NAME IS NOT NULL THEN u.COUNT_READ ELSE 0 END),
       MAX(t.TABLE_ROWS)
FROM performance_schema.table_io_waits_summary_by_index_usage u
JOIN information_schema.TABLES t ON t.TABLE_SCHEMA = u.OBJECT_SCHEMA AND t.TABLE_NAME = u.OBJECT_NAME
WHERE u.OBJECT_SCHEMA NOT IN (` + system + `) AND t.TABLE_TYPE = 'BASE TABLE' AND t.TABLE_ROWS >= ?
GROUP BY u.OBJECT_SCHEMA, u.OBJECT_NAME
HAVING SUM(CASE WHEN u.INDEX_NAME IS NULL THEN u.COUNT_READ ELSE 0 END) >= ? * MAX(t.TABLE_ROWS)
ORDER BY 3 DESC
LIMIT 200`

func (c *mysqlConn) fullScans(ctx context.Context) ([]fullScan, error) {
	rows, err := c.queryRows(ctx, fullScansSQL, fullRowsMin, fullScansMin)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []fullScan
	for rows.Next() {
		var f fullScan
		if err := rows.Scan(&f.schema, &f.name, &f.fullRows, &f.indexRows, &f.est); err != nil {
			return nil, err
		}
		if float64(f.fullRows) >= fullShare*float64(f.fullRows+f.indexRows) {
			out = append(out, f)
		}
	}
	return out, rows.Err()
}

func missingIndexes(rows []fullScan) driver.HealthCheck {
	ch := hk.Check("missing-indexes", "Missing indexes", aboutMissing)
	if len(rows) == 0 {
		ch.Detail = "No large table is mostly read whole"
		return ch
	}
	times := func(f fullScan) int64 { return f.fullRows / max(f.est, 1) }
	ch.Status = driver.HealthWarning
	r := rows[0]
	ch.Detail = fmt.Sprintf("%s read whole about %s times, %s rows each", r.name, hk.Number(times(r)), hk.Number(r.est))
	if len(rows) > 1 {
		ch.Detail = fmt.Sprintf("%s mostly read whole; most, %s, about %s times", hk.Many(len(rows), "table", "tables"), r.name, hk.Number(times(r)))
	}
	for _, r := range hk.Limit(rows) {
		ch.Items = append(ch.Items, driver.HealthItem{Schema: r.schema, Name: r.name, Bytes: -1,
			Detail: fmt.Sprintf("%s rows read by full scans, %s through indexes; about %s rows", hk.Number(r.fullRows),
				hk.Number(r.indexRows), hk.Number(r.est))})
	}
	ch.Action, ch.ActionLabel = driver.HealthActionTables, "Open tables"
	return ch
}

// countersSQL lists AUTO_INCREMENT columns with the next value each
// table will give.
const countersSQL = `
SELECT c.TABLE_SCHEMA, c.TABLE_NAME, c.COLUMN_NAME, c.DATA_TYPE, c.COLUMN_TYPE LIKE '%unsigned%', IFNULL(t.AUTO_INCREMENT, 0)
FROM information_schema.COLUMNS c
JOIN information_schema.TABLES t ON t.TABLE_SCHEMA = c.TABLE_SCHEMA AND t.TABLE_NAME = c.TABLE_NAME
WHERE c.EXTRA LIKE '%auto_increment%' AND c.TABLE_SCHEMA NOT IN (` + system + `)`

// counterMax is the largest value of each integer type, signed and not.
var counterMax = map[string][2]float64{
	"tinyint":   {127, 255},
	"smallint":  {32767, 65535},
	"mediumint": {8388607, 16777215},
	"int":       {2147483647, 4294967295},
	"bigint":    {9223372036854775807, 18446744073709551615},
}

func (c *mysqlConn) counters(ctx context.Context) ([]hk.Counter, error) {
	rows, err := c.queryRows(ctx, countersSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []hk.Counter{}
	for rows.Next() {
		var k hk.Counter
		var unsigned bool
		var next string
		if err := rows.Scan(&k.Schema, &k.Table, &k.Column, &k.Type, &unsigned, &next); err != nil {
			return nil, err
		}
		limits, ok := counterMax[strings.ToLower(k.Type)]
		if !ok {
			continue
		}
		k.Max = limits[0]
		if unsigned {
			k.Max, k.Type = limits[1], k.Type+" unsigned"
		}
		if n, err := strconv.ParseFloat(next, 64); err == nil && n > 0 {
			k.Value = n - 1
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// widen is the statement that gives a counter room: the next wider type,
// unsigned. Columns that refer to it need the same type.
func widen(k hk.Counter) string {
	wider := "bigint unsigned"
	switch strings.TrimSuffix(k.Type, " unsigned") {
	case "tinyint":
		wider = "smallint unsigned"
	case "smallint":
		wider = "int unsigned"
	case "mediumint":
		wider = "int unsigned"
	}
	if k.Type == "bigint unsigned" {
		return fmt.Sprintf("-- %s.%s is already bigint unsigned, the widest there is.", k.Table, k.Column)
	}
	return fmt.Sprintf("ALTER TABLE %s MODIFY %s %s NOT NULL AUTO_INCREMENT; -- foreign keys to it need %s too",
		qualified(k.Schema, k.Table), quoteIdent(k.Column), strings.ToUpper(wider), strings.ToUpper(wider))
}

// replication reads the replica's state, when the server replicates from
// another.
func (c *mysqlConn) replication(ctx context.Context) (driver.HealthCheck, error) {
	ch := hk.Check("replication", "Replication", aboutReplication)
	stmt := "SHOW REPLICA STATUS"
	if c.mariadb {
		stmt = "SHOW ALL SLAVES STATUS"
	}
	rows, err := c.queryRows(ctx, stmt)
	var me *gomysql.MySQLError
	if err != nil && errors.As(err, &me) && me.Number == 1064 {
		// Before MySQL 8.0.22.
		rows, err = c.queryRows(ctx, "SHOW SLAVE STATUS")
	}
	if err != nil {
		return ch, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return ch, err
	}
	type replica struct {
		name, io, sql, ioErr, sqlErr string
		lag                          int64
	}
	var reps []replica
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return ch, err
		}
		get := func(names ...string) (string, bool) {
			for _, n := range names {
				for i, col := range cols {
					if strings.EqualFold(col, n) {
						return vals[i].String, vals[i].Valid
					}
				}
			}
			return "", false
		}
		r := replica{lag: -1}
		r.name, _ = get("Connection_name", "Channel_Name")
		if host, _ := get("Source_Host", "Master_Host"); host != "" {
			if r.name == "" {
				r.name = host
			} else {
				r.name += " (" + host + ")"
			}
		}
		r.io, _ = get("Replica_IO_Running", "Slave_IO_Running")
		r.sql, _ = get("Replica_SQL_Running", "Slave_SQL_Running")
		r.ioErr, _ = get("Last_IO_Error")
		r.sqlErr, _ = get("Last_SQL_Error")
		if v, ok := get("Seconds_Behind_Source", "Seconds_Behind_Master"); ok {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				r.lag = n * 1000
			}
		}
		reps = append(reps, r)
	}
	if err := rows.Err(); err != nil {
		return ch, err
	}
	if len(reps) == 0 {
		ch.Status, ch.Detail = driver.HealthSkipped, "This server does not replicate from another"
		return ch, nil
	}
	sort.SliceStable(reps, func(i, j int) bool { return reps[i].lag > reps[j].lag })
	var stopped, behind int
	for _, r := range reps {
		item := driver.HealthItem{Name: r.name, Bytes: -1}
		switch {
		case r.io != "Yes" || r.sql != "Yes":
			stopped++
			ch.Status = driver.HealthFail
			item.Detail = "stopped"
			if e := strings.TrimSpace(r.sqlErr + " " + r.ioErr); e != "" {
				item.Detail += ": " + e
			}
		case r.lag >= lagFail.Milliseconds():
			behind++
			ch.Status = driver.HealthFail
			item.Detail = hk.Duration(r.lag) + " behind"
		case r.lag >= lagWarn.Milliseconds():
			behind++
			if ch.Status == driver.HealthPass {
				ch.Status = driver.HealthWarning
			}
			item.Detail = hk.Duration(r.lag) + " behind"
		case r.lag >= 0:
			item.Detail = hk.Duration(r.lag) + " behind"
		default:
			item.Detail = "running; lag unknown"
		}
		ch.Items = append(ch.Items, item)
	}
	switch {
	case stopped > 0:
		ch.Detail = fmt.Sprintf("Replication has stopped from %s", hk.Many(stopped, "source", "sources"))
	case behind > 0:
		ch.Detail = fmt.Sprintf("%s behind its source", hk.Duration(reps[0].lag))
	case reps[0].lag >= 0:
		ch.Detail = fmt.Sprintf("Replicating, %s behind", hk.Duration(reps[0].lag))
	default:
		ch.Detail = "Replicating"
	}
	return ch, nil
}

func (c *mysqlConn) largestTables(ctx context.Context) ([]driver.LargeTable, error) {
	rows, err := c.queryRows(ctx, `SELECT TABLE_SCHEMA, TABLE_NAME, IFNULL(DATA_LENGTH, 0) + IFNULL(INDEX_LENGTH, 0)
		FROM information_schema.TABLES WHERE TABLE_SCHEMA NOT IN (`+system+`) AND TABLE_TYPE = 'BASE TABLE'
		ORDER BY 3 DESC, 1, 2 LIMIT 8`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []driver.LargeTable{}
	for rows.Next() {
		var t driver.LargeTable
		if err := rows.Scan(&t.Schema, &t.Name, &t.Bytes); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

var _ driver.HealthConn = (*mysqlConn)(nil)
