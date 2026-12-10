package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/suberahq/rida/internal/driver"
)

// maxSessions caps how many sessions one Activity call reads.
const maxSessions = 2000

// activitySQL lists the server's threads but this connection's, with the
// InnoDB transaction each has open. The server's own threads are listed,
// as not a client's.
const activitySQL = `
SELECT p.ID, IFNULL(p.USER, ''), IFNULL(p.HOST, ''), IFNULL(p.DB, ''), IFNULL(p.COMMAND, ''), IFNULL(p.TIME, -1),
       IFNULL(p.STATE, ''), p.INFO,
       IFNULL(TIMESTAMPDIFF(MICROSECOND, t.trx_started, NOW(6)) DIV 1000, -1),
       IFNULL(t.trx_state, '')
FROM information_schema.PROCESSLIST p
LEFT JOIN information_schema.INNODB_TRX t ON t.trx_mysql_thread_id = p.ID
WHERE p.ID <> CONNECTION_ID()
ORDER BY p.ID
LIMIT ?`

// locksSQL lists the InnoDB locks sessions hold or wait for, by the
// process list's id. Row locks of a table are one lock here: the monitor
// says which tables a session holds rows of, not which rows.
const locksSQL = `
SELECT DISTINCT t.PROCESSLIST_ID, l.LOCK_TYPE, IFNULL(l.OBJECT_SCHEMA, ''), IFNULL(l.OBJECT_NAME, ''), l.LOCK_MODE, l.LOCK_STATUS
FROM performance_schema.data_locks l
JOIN performance_schema.threads t ON t.THREAD_ID = l.THREAD_ID
WHERE t.PROCESSLIST_ID IS NOT NULL AND t.PROCESSLIST_ID <> CONNECTION_ID()
ORDER BY t.PROCESSLIST_ID, l.LOCK_STATUS DESC
LIMIT 20000`

// waitsSQL lists which session holds the lock each session waits for.
const waitsSQL = `
SELECT DISTINCT r.PROCESSLIST_ID, b.PROCESSLIST_ID
FROM performance_schema.data_lock_waits w
JOIN performance_schema.threads r ON r.THREAD_ID = w.REQUESTING_THREAD_ID
JOIN performance_schema.threads b ON b.THREAD_ID = w.BLOCKING_THREAD_ID
WHERE r.PROCESSLIST_ID IS NOT NULL AND b.PROCESSLIST_ID IS NOT NULL`

// appsSQL names the program each session connected from, when the client
// said it.
const appsSQL = `
SELECT PROCESSLIST_ID, ATTR_VALUE FROM performance_schema.session_connect_attrs
WHERE ATTR_NAME = 'program_name'`

// Activity lists the server's sessions. The process list needs the
// PROCESS privilege to show others' sessions; locks, what blocks what and
// programs come from performance_schema, and are left out when it is off.
func (c *mysqlConn) Activity(ctx context.Context) (driver.Activity, error) {
	rows, err := c.queryRows(ctx, activitySQL, maxSessions+1)
	if err != nil {
		return driver.Activity{}, err
	}
	var out driver.Activity
	byID := map[int32]int{}
	for rows.Next() {
		var s driver.ServerSession
		var command, state, trxState string
		var secs int64
		var info sql.NullString
		if err := rows.Scan(&s.PID, &s.User, &s.Client, &s.Database, &command, &secs, &state, &info, &s.XactMs, &trxState); err != nil {
			rows.Close()
			return driver.Activity{}, err
		}
		if host, _, ok := strings.Cut(s.Client, ":"); ok {
			s.Client = host
		}
		s.Query = info.String
		s.Kind, s.ClientSession = threadKind(s.User, command)
		s.StateMs, s.QueryMs = -1, -1
		if secs >= 0 {
			s.StateMs = secs * 1000
		}
		s.WaitEvent = state
		switch {
		case command == "Query" || command == "Execute":
			s.State, s.QueryMs = "active", s.StateMs
			s.WaitingLock = trxState == "LOCK WAIT" || strings.HasPrefix(state, "Waiting for") && strings.HasSuffix(state, "lock")
		case command == "Sleep" && s.XactMs >= 0:
			s.State = "idle in transaction"
		case command == "Sleep":
			s.State = "idle"
		default:
			s.State = strings.ToLower(command)
		}
		s.BlockedBy, s.Locks = []int32{}, []driver.SessionLock{}
		byID[s.PID] = len(out.Sessions)
		out.Sessions = append(out.Sessions, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return driver.Activity{}, err
	}
	if len(out.Sessions) > maxSessions {
		out.Sessions, out.Truncated = out.Sessions[:maxSessions], true
	}
	c.addLocks(ctx, &out, byID)
	return out, nil
}

// threadKind names what a thread is, and whether a client opened it.
func threadKind(user, command string) (string, bool) {
	switch {
	case user == "event_scheduler":
		return "event scheduler", false
	case user == "system user" || command == "Daemon":
		return "server thread", false
	case strings.HasPrefix(command, "Binlog Dump"):
		return "replica connection", false
	}
	return "connection", true
}

// addLocks adds what performance_schema says of locks, waits and
// programs. Each is left out when it cannot be read.
func (c *mysqlConn) addLocks(ctx context.Context, out *driver.Activity, byID map[int32]int) {
	at := func(id int32) *driver.ServerSession {
		if i, ok := byID[id]; ok && i < len(out.Sessions) {
			return &out.Sessions[i]
		}
		return nil
	}
	if rows, err := c.queryRows(ctx, locksSQL); err == nil {
		seen := map[string]bool{}
		for rows.Next() {
			var id int32
			var kind, schema, table, mode, status string
			if rows.Scan(&id, &kind, &schema, &table, &mode, &status) != nil {
				break
			}
			s := at(id)
			if s == nil {
				continue
			}
			l := driver.SessionLock{Kind: "table", Mode: innodbMode(mode), Granted: status == "GRANTED"}
			if kind == "RECORD" {
				l.Kind = "row"
			}
			if table != "" {
				l.Relation = dialect{}.QuoteIdent(schema) + "." + dialect{}.QuoteIdent(table)
			}
			if key := fmt.Sprint(id, l); !seen[key] {
				seen[key] = true
				s.Locks = append(s.Locks, l)
			}
		}
		rows.Close()
	}
	if rows, err := c.queryRows(ctx, waitsSQL); err == nil {
		for rows.Next() {
			var waiting, holding int32
			if rows.Scan(&waiting, &holding) != nil {
				break
			}
			if s := at(waiting); s != nil {
				s.WaitingLock = true
				s.BlockedBy = append(s.BlockedBy, holding)
			}
		}
		rows.Close()
	}
	if rows, err := c.queryRows(ctx, appsSQL); err == nil {
		for rows.Next() {
			var id int32
			var app string
			if rows.Scan(&id, &app) != nil {
				break
			}
			if s := at(id); s != nil {
				s.Application = app
			}
		}
		rows.Close()
	}
}

// innodbMode puts an InnoDB lock mode in words: "X,REC_NOT_GAP" is
// "exclusive, not gap".
func innodbMode(m string) string {
	words := map[string]string{"X": "exclusive", "S": "shared", "IX": "intention exclusive", "IS": "intention shared",
		"AUTO_INC": "auto-increment", "GAP": "gap", "REC_NOT_GAP": "not gap", "INSERT_INTENTION": "insert intention"}
	parts := strings.Split(m, ",")
	for i, p := range parts {
		if w, ok := words[p]; ok {
			parts[i] = w
		}
	}
	return strings.Join(parts, ", ")
}

func (c *mysqlConn) CancelStatement(ctx context.Context, pid int32) error {
	return c.killSession(ctx, "KILL QUERY", pid)
}

func (c *mysqlConn) EndSession(ctx context.Context, pid int32) error {
	return c.killSession(ctx, "KILL", pid)
}

// killSession runs KILL or KILL QUERY on a session, which MySQL refuses for one
// that does not exist.
func (c *mysqlConn) killSession(ctx context.Context, verb string, pid int32) error {
	if pid <= 0 {
		return driver.ErrSessionGone
	}
	if uint32(pid) == c.ProcessID() {
		return fmt.Errorf("that is the activity monitor's own session")
	}
	err := c.exec(ctx, fmt.Sprintf("%s %d", verb, pid))
	if errNumber(err) == 1094 { // Unknown thread id
		return driver.ErrSessionGone
	}
	return err
}

var _ driver.ActivityConn = (*mysqlConn)(nil)
