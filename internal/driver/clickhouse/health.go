package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
	hk "github.com/suberahq/rida/internal/driver/healthkit"
)

const (
	// checkTimeout bounds each check's query.
	checkTimeout = 20 * time.Second
	// A mutation still running this long is worth a look.
	mutationWarn = time.Hour
	lagWarn      = 30 * time.Second
	lagFail      = 5 * time.Minute
	diskWarn     = 0.80
	diskFail     = 0.90
)

const (
	aboutParts       = "Active parts in each table's busiest partition, against the counts where ClickHouse slows inserts and then refuses them. Many small inserts make many parts."
	aboutMutations   = "ALTER … UPDATE and DELETE mutations that failed or have run for over an hour. A stuck mutation holds back the merges after it."
	aboutReplication = "Replicated tables that are read-only, or behind their replicas."
	aboutDisks       = "How full each of the server's disks is."
	aboutDetached    = "Parts ClickHouse set aside, most often broken ones found at startup. They take space and are never read."
	aboutConnections = "Connections open on the server, against the number it allows."
)

// Health runs the checks on the server's running queries, its tables'
// parts, mutations and replicas, and its disks.
func (c *chConn) Health(ctx context.Context) (driver.Health, error) {
	h := hk.New("ClickHouse")
	figures := func(q string, dest ...*string) {
		_ = c.timed(ctx, func(ctx context.Context) error {
			rows, err := c.all(ctx, q)
			if err == nil && len(rows) > 0 {
				for i := range dest {
					if i < len(rows[0]) {
						*dest[i] = deref(rows[0][i])
					}
				}
			}
			return err
		})
	}
	var size, up, conns, maxConns, hits, misses string
	figures(`SELECT (SELECT sum(bytes_on_disk) FROM system.parts WHERE active AND database NOT IN (`+system+`)), uptime(),
		(SELECT sum(value) FROM system.metrics WHERE metric IN ('TCPConnection', 'HTTPConnection', 'MySQLConnection', 'PostgreSQLConnection')),
		(SELECT sum(value) FROM system.events WHERE event = 'MarkCacheHits'),
		(SELECT sum(value) FROM system.events WHERE event = 'MarkCacheMisses')`, &size, &up, &conns, &hits, &misses)
	figures(`SELECT value FROM system.server_settings WHERE name = 'max_connections'`, &maxConns)
	if c.IsClosed() {
		return h, errors.New("the connection was lost while checking")
	}
	num := func(s string) int64 { n, _ := strconv.ParseInt(s, 10, 64); return n }
	if size != "" {
		h.DatabaseBytes = num(size)
	}
	if up != "" {
		h.StatsSinceMs = num(up) * 1000
	}
	if conns != "" {
		// A connection is the monitor's own.
		h.Connections = int(max(num(conns)-1, 0))
	}
	if maxConns != "" {
		h.MaxConnections = int(num(maxConns))
	}
	if total := num(hits) + num(misses); total > 0 {
		h.CacheHit = float64(num(hits)) / float64(total)
	}

	act, aerr := c.Activity(ctx)
	if aerr != nil {
		h.Checks = append(h.Checks, hk.Skipped("slow-queries", "Long-running queries", hk.AboutSlow, "Could not run: "+checkError(aerr)))
	} else {
		h.Checks = append(h.Checks, hk.SlowQueries(hk.Sessions(act), "View and cancel"))
	}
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
	run("parts", "Parts per partition", aboutParts, c.partsCheck)
	run("mutations", "Mutations", aboutMutations, c.mutationsCheck)
	run("replication", "Replication", aboutReplication, c.replicationCheck)
	run("disks", "Disk space", aboutDisks, c.disksCheck)
	run("detached-parts", "Detached parts", aboutDetached, c.detachedCheck)
	h.Checks = append(h.Checks, connectionUse(h.Connections, h.MaxConnections))

	if err := c.timed(ctx, func(ctx context.Context) error {
		rows, err := c.all(ctx, `SELECT database, table, sum(bytes_on_disk) AS b FROM system.parts
			WHERE active AND database NOT IN (`+system+`) GROUP BY database, table ORDER BY b DESC, database, table LIMIT 8`)
		for _, r := range rows {
			if len(r) == 3 {
				h.Largest = append(h.Largest, driver.LargeTable{Schema: deref(r[0]), Name: deref(r[1]), Bytes: num(deref(r[2]))})
			}
		}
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
func (c *chConn) timed(ctx context.Context, f func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	return f(ctx)
}

// checkError puts a failed check's error in words.
func checkError(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "it took longer than " + checkTimeout.String()
	case codeOf(err) == 497:
		return "this user may not read the system tables it needs"
	}
	return err.Error()
}

// partsCheck finds tables whose busiest partition has many active
// parts, against the server's limits for MergeTree tables.
func (c *chConn) partsCheck(ctx context.Context) (driver.HealthCheck, error) {
	ch := hk.Check("parts", "Parts per partition", aboutParts)
	delay, throw := int64(1000), int64(3000)
	if rows, err := c.all(ctx, `SELECT name, value FROM system.merge_tree_settings WHERE name IN ('parts_to_delay_insert', 'parts_to_throw_insert')`); err == nil {
		for _, r := range rows {
			if len(r) == 2 {
				n, _ := strconv.ParseInt(deref(r[1]), 10, 64)
				switch deref(r[0]) {
				case "parts_to_delay_insert":
					delay = n
				case "parts_to_throw_insert":
					throw = n
				}
			}
		}
	}
	rows, err := c.all(ctx, `SELECT database, table, partition_id, count() AS n FROM system.parts
		WHERE active AND database NOT IN (`+system+`)
		GROUP BY database, table, partition_id ORDER BY n DESC LIMIT 1 BY database, table LIMIT 200`)
	if err != nil {
		return ch, err
	}
	type busy struct {
		schema, table, partition string
		n                        int64
	}
	var many []busy
	var most int64
	for _, r := range rows {
		if len(r) != 4 {
			continue
		}
		n, _ := strconv.ParseInt(deref(r[3]), 10, 64)
		most = max(most, n)
		if n >= delay/2 {
			many = append(many, busy{deref(r[0]), deref(r[1]), deref(r[2]), n})
		}
	}
	if len(many) == 0 {
		ch.Detail = fmt.Sprintf("At most %s in one partition; inserts slow at %s", hk.Many(int(most), "part", "parts"), hk.Number(delay))
		return ch, nil
	}
	ch.Status = driver.HealthWarning
	if many[0].n >= delay {
		ch.Status = driver.HealthFail
	}
	top := many[0]
	ch.Detail = fmt.Sprintf("%s has %s in one partition; inserts slow at %s and fail at %s", top.table, hk.Number(top.n),
		hk.Number(delay), hk.Number(throw))
	var sql strings.Builder
	sql.WriteString("-- Many parts come from many small inserts: insert in larger batches, or turn on async_insert.\n")
	sql.WriteString("-- OPTIMIZE … FINAL merges a partition's parts now, but rewrites the whole partition; run it off-peak.\n")
	d := dialect{}
	for _, b := range hk.Limit(many) {
		ch.Items = append(ch.Items, driver.HealthItem{Schema: b.schema, Name: b.table, Bytes: -1,
			Detail: fmt.Sprintf("%s parts in partition %s", hk.Number(b.n), b.partition)})
		fmt.Fprintf(&sql, "OPTIMIZE TABLE %s PARTITION ID %s FINAL;\n", d.table(b.schema, b.table), quote(b.partition))
	}
	ch.Action, ch.ActionLabel, ch.SQL = driver.HealthActionSQL, "Review", sql.String()
	return ch, nil
}

// mutationsCheck finds mutations that failed or run long.
func (c *chConn) mutationsCheck(ctx context.Context) (driver.HealthCheck, error) {
	ch := hk.Check("mutations", "Mutations", aboutMutations)
	rows, err := c.all(ctx, `SELECT database, table, mutation_id, command, toInt64(dateDiff('second', create_time, now())) AS secs,
		parts_to_do, latest_fail_reason FROM system.mutations
		WHERE NOT is_done AND database NOT IN (`+system+`) ORDER BY create_time LIMIT 200`)
	if err != nil {
		return ch, err
	}
	var failed, slow int
	var sql strings.Builder
	sql.WriteString("-- KILL MUTATION stops a mutation; the parts it already changed stay changed.\n")
	d := dialect{}
	for _, r := range rows {
		if len(r) != 7 {
			continue
		}
		secs, _ := strconv.ParseInt(deref(r[4]), 10, 64)
		reason := strings.TrimSpace(deref(r[6]))
		ms := secs * 1000
		if reason == "" && ms < mutationWarn.Milliseconds() {
			continue
		}
		item := driver.HealthItem{Schema: deref(r[0]), Name: deref(r[1]), Bytes: -1}
		if reason != "" {
			failed++
			reason = failReason(reason)
			item.Detail = "failing: " + reason
		} else {
			slow++
			item.Detail = fmt.Sprintf("running for %s, %s parts to go", hk.Duration(ms), deref(r[5]))
		}
		cmd := strings.TrimSpace(deref(r[3]))
		if strings.HasPrefix(cmd, "(") && strings.HasSuffix(cmd, ")") {
			cmd = cmd[1 : len(cmd)-1]
		}
		item.Detail += "; " + cmd
		ch.Items = append(ch.Items, item)
		fmt.Fprintf(&sql, "KILL MUTATION WHERE database = %s AND table = %s AND mutation_id = %s; -- %s\n",
			quote(deref(r[0])), quote(deref(r[1])), quote(deref(r[2])), d.table(deref(r[0]), deref(r[1])))
	}
	switch {
	case failed > 0:
		ch.Status = driver.HealthFail
		ch.Detail = fmt.Sprintf("%s failing", hk.Many(failed, "mutation is", "mutations are"))
	case slow > 0:
		ch.Status = driver.HealthWarning
		ch.Detail = fmt.Sprintf("%s for over an hour", hk.Many(slow, "mutation has run", "mutations have run"))
	default:
		ch.Detail = fmt.Sprintf("No mutation has failed; %s", hk.Many(len(rows), "is running", "are running"))
		if len(rows) == 0 {
			ch.Detail = "No mutations waiting"
		}
		return ch, nil
	}
	ch.Items = hk.Limit(ch.Items)
	ch.Action, ch.ActionLabel, ch.SQL = driver.HealthActionSQL, "Review", sql.String()
	return ch, nil
}

// replicationCheck reads the replicated tables' state.
func (c *chConn) replicationCheck(ctx context.Context) (driver.HealthCheck, error) {
	ch := hk.Check("replication", "Replication", aboutReplication)
	rows, err := c.all(ctx, `SELECT database, table, is_readonly, absolute_delay, queue_size FROM system.replicas
		WHERE database NOT IN (`+system+`) ORDER BY is_readonly DESC, absolute_delay DESC LIMIT 200`)
	if err != nil {
		return ch, err
	}
	if len(rows) == 0 {
		ch.Status, ch.Detail = driver.HealthSkipped, "No replicated tables"
		return ch, nil
	}
	var readOnly, behind int
	var worst int64
	for _, r := range rows {
		if len(r) != 5 {
			continue
		}
		delay, _ := strconv.ParseInt(deref(r[3]), 10, 64)
		ms := delay * 1000
		item := driver.HealthItem{Schema: deref(r[0]), Name: deref(r[1]), Bytes: -1}
		switch {
		case deref(r[2]) == "1":
			readOnly++
			ch.Status = driver.HealthFail
			item.Detail = "read-only: it lost its connection to ClickHouse Keeper"
		case ms >= lagWarn.Milliseconds():
			behind++
			worst = max(worst, ms)
			item.Detail = fmt.Sprintf("%s behind, %s queued", hk.Duration(ms), deref(r[4]))
		default:
			continue
		}
		ch.Items = append(ch.Items, item)
	}
	if ch.Status != driver.HealthFail && worst >= lagFail.Milliseconds() {
		ch.Status = driver.HealthFail
	} else if ch.Status == driver.HealthPass && behind > 0 {
		ch.Status = driver.HealthWarning
	}
	switch {
	case readOnly > 0:
		ch.Detail = fmt.Sprintf("%s read-only", hk.Many(readOnly, "replicated table is", "replicated tables are"))
	case behind > 0:
		ch.Detail = fmt.Sprintf("%s behind; the most, %s", hk.Many(behind, "table is", "tables are"), hk.Duration(worst))
	default:
		ch.Detail = fmt.Sprintf("%s up to date", hk.Many(len(rows), "replicated table", "replicated tables"))
	}
	ch.Items = hk.Limit(ch.Items)
	return ch, nil
}

// disksCheck weighs how full each disk is.
func (c *chConn) disksCheck(ctx context.Context) (driver.HealthCheck, error) {
	ch := hk.Check("disks", "Disk space", aboutDisks)
	rows, err := c.all(ctx, `SELECT name, free_space, total_space FROM system.disks WHERE total_space > 0`)
	if err != nil {
		return ch, err
	}
	type disk struct {
		name        string
		free, total int64
	}
	var disks []disk
	for _, r := range rows {
		if len(r) == 3 {
			f, _ := strconv.ParseInt(deref(r[1]), 10, 64)
			t, _ := strconv.ParseInt(deref(r[2]), 10, 64)
			disks = append(disks, disk{deref(r[0]), f, t})
		}
	}
	if len(disks) == 0 {
		ch.Status, ch.Detail = driver.HealthSkipped, "The server reports no disk sizes"
		return ch, nil
	}
	used := func(d disk) float64 { return 1 - float64(d.free)/float64(d.total) }
	sort.Slice(disks, func(i, j int) bool { return used(disks[i]) > used(disks[j]) })
	top := disks[0]
	ch.Detail = fmt.Sprintf("%s used on %s; %s free", hk.Percent(used(top)), top.name, hk.ByteSize(top.free))
	switch {
	case used(top) >= diskFail:
		ch.Status = driver.HealthFail
	case used(top) >= diskWarn:
		ch.Status = driver.HealthWarning
	}
	for _, d := range disks {
		ch.Items = append(ch.Items, driver.HealthItem{Name: d.name, Bytes: d.total - d.free,
			Detail: fmt.Sprintf("%s used, %s of %s free", hk.Percent(used(d)), hk.ByteSize(d.free), hk.ByteSize(d.total))})
	}
	return ch, nil
}

// detachedCheck finds parts ClickHouse set aside.
func (c *chConn) detachedCheck(ctx context.Context) (driver.HealthCheck, error) {
	ch := hk.Check("detached-parts", "Detached parts", aboutDetached)
	rows, err := c.all(ctx, `SELECT database, table, count(), sum(bytes_on_disk), any(reason) FROM system.detached_parts
		WHERE database NOT IN (`+system+`) AND reason != '' GROUP BY database, table ORDER BY count() DESC LIMIT 200`)
	if err != nil {
		return ch, err
	}
	var total int
	for _, r := range rows {
		if len(r) != 5 {
			continue
		}
		n, _ := strconv.Atoi(deref(r[2]))
		b, _ := strconv.ParseInt(deref(r[3]), 10, 64)
		total += n
		ch.Items = append(ch.Items, driver.HealthItem{Schema: deref(r[0]), Name: deref(r[1]), Bytes: b,
			Detail: fmt.Sprintf("%s, %s; %s", hk.Many(n, "part", "parts"), hk.ByteSize(b), deref(r[4]))})
	}
	if total == 0 {
		ch.Detail = "None"
		return ch, nil
	}
	ch.Status = driver.HealthWarning
	ch.Detail = fmt.Sprintf("%s set aside in %s", hk.Many(total, "part", "parts"), hk.Many(len(ch.Items), "table", "tables"))
	ch.Items = hk.Limit(ch.Items)
	ch.Action, ch.ActionLabel = driver.HealthActionTables, "Open tables"
	return ch, nil
}

// failReason is a mutation's error without ClickHouse's code and the
// function it was evaluating.
func failReason(s string) string {
	if _, rest, ok := strings.Cut(s, "DB::Exception: "); ok {
		s = rest
	}
	for _, cut := range []string{": while executing", ". (", " (version "} {
		if i := strings.Index(s, cut); i > 0 {
			s = s[:i]
		}
	}
	return strings.TrimSpace(s)
}

// connectionUse weighs the connections open against the server's limit.
func connectionUse(n, max int) driver.HealthCheck {
	ch := hk.Check("connections", "Connection usage", aboutConnections)
	if n < 0 || max <= 0 {
		ch.Status, ch.Detail = driver.HealthSkipped, "The server's connections or its limit are unknown"
		return ch
	}
	ch.Detail = fmt.Sprintf("%d of %d in use", n, max)
	switch share := float64(n) / float64(max); {
	case share >= hk.ConnFail:
		ch.Status = driver.HealthFail
	case share >= hk.ConnWarn:
		ch.Status = driver.HealthWarning
	}
	return ch
}

var _ driver.HealthConn = (*chConn)(nil)
