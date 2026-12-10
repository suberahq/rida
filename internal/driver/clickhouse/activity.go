package clickhouse

import (
	"context"
	"strconv"
	"strings"

	"github.com/suberahq/rida/internal/driver"
)

// maxSessions caps how many queries one Activity call reads.
const maxSessions = 2000

// ClickHouse has sessions without transactions or locks, and lists only
// the queries running. The monitor lists those, each numbered by Rida
// while it runs, with its query ID as its Ref.

const activitySQL = `
SELECT query_id, user, toString(address), current_database, client_name, http_user_agent,
       toInt64(elapsed * 1000), query, is_cancelled, read_rows, memory_usage
FROM system.processes
WHERE is_initial_query AND query_id != queryID()
ORDER BY elapsed DESC
LIMIT ?`

const endNote = "ClickHouse has no sessions to end: a statement ends on its own, and a query is stopped by cancelling it."

// Activity lists the queries running on the server, this one aside.
func (c *chConn) Activity(ctx context.Context) (driver.Activity, error) {
	out := driver.Activity{Sessions: []driver.ServerSession{}, NoEnd: endNote}
	rows, err := c.all(ctx, activitySQL, maxSessions+1)
	if err != nil {
		return out, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.queryNumbers == nil {
		c.queryNumbers = map[string]int32{}
	}
	seen := map[string]int32{}
	for _, r := range rows {
		if len(r) < 11 {
			continue
		}
		id := deref(r[0])
		n, ok := c.queryNumbers[id]
		if !ok {
			c.lastNumber++
			n = c.lastNumber
		}
		seen[id] = n
		ms, _ := strconv.ParseInt(deref(r[6]), 10, 64)
		s := driver.ServerSession{PID: n, Ref: id, User: deref(r[1]), Client: strings.TrimPrefix(deref(r[2]), "::ffff:"),
			Database: deref(r[3]), Application: deref(r[4]), Kind: "query", ClientSession: true, State: "active",
			Query: deref(r[7]), QueryMs: ms, StateMs: ms, XactMs: -1, BlockedBy: []int32{}, Locks: []driver.SessionLock{}}
		if s.Application == "" {
			s.Application = deref(r[5])
		}
		if deref(r[8]) == "1" {
			s.WaitEvent = "cancelling"
		} else if read, _ := strconv.ParseFloat(deref(r[9]), 64); read > 0 {
			mem, _ := strconv.ParseFloat(deref(r[10]), 64)
			s.WaitEvent = count(read) + " rows read, " + byteSize(mem) + " of memory"
		}
		out.Sessions = append(out.Sessions, s)
	}
	// Numbers of queries that ended are forgotten.
	c.queryNumbers = seen
	if len(out.Sessions) > maxSessions {
		out.Sessions, out.Truncated = out.Sessions[:maxSessions], true
	}
	return out, nil
}

// CancelStatement stops a running query with KILL QUERY.
func (c *chConn) CancelStatement(ctx context.Context, pid int32) error {
	c.mu.Lock()
	var id string
	for q, n := range c.queryNumbers {
		if n == pid {
			id = q
		}
	}
	c.mu.Unlock()
	if id == "" {
		return driver.ErrSessionGone
	}
	rows, err := c.all(ctx, "KILL QUERY WHERE query_id = ? ASYNC", id)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return driver.ErrSessionGone
	}
	return nil
}

// EndSession cannot end a session: ClickHouse has none to end.
func (c *chConn) EndSession(context.Context, int32) error {
	return driverError(endNote)
}

type driverError string

func (e driverError) Error() string { return string(e) }

func byteSize(f float64) string {
	units := []string{"B", "kB", "MB", "GB", "TB"}
	i := 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	if i == 0 || f >= 10 {
		return strconv.FormatFloat(f, 'f', 0, 64) + " " + units[i]
	}
	return strconv.FormatFloat(f, 'f', 1, 64) + " " + units[i]
}

var _ driver.ActivityConn = (*chConn)(nil)
