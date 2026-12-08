package postgres

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"github.com/suberahq/rida/internal/driver"
)

// maxSessions caps how many sessions one Activity call reads.
const maxSessions = 2000

// activitySQL lists the server's sessions, leaving out its own workers
// that have no state (the checkpointer and the like) and this connection.
// pg_blocking_pids takes the lock manager's locks, so it is only asked
// about sessions that wait for a lock.
const activitySQL = `
SELECT a.pid,
       coalesce(a.usename, ''),
       coalesce(a.application_name, ''),
       coalesce(host(a.client_addr), CASE WHEN a.client_port = -1 THEN 'local socket' ELSE '' END),
       coalesce(a.datname, ''),
       coalesce(a.backend_type, ''),
       coalesce(a.state, ''),
       coalesce(a.wait_event_type, ''),
       coalesce(a.wait_event, ''),
       coalesce(a.query, ''),
       coalesce((extract(epoch FROM clock_timestamp() - a.query_start) * 1000)::bigint, -1),
       coalesce((extract(epoch FROM clock_timestamp() - a.state_change) * 1000)::bigint, -1),
       coalesce((extract(epoch FROM clock_timestamp() - a.xact_start) * 1000)::bigint, -1),
       CASE WHEN a.wait_event_type = 'Lock' THEN pg_catalog.pg_blocking_pids(a.pid) ELSE '{}' END
FROM pg_catalog.pg_stat_activity a
WHERE a.state IS NOT NULL AND a.pid <> pg_catalog.pg_backend_pid()
ORDER BY a.pid
LIMIT $1`

// locksSQL lists the locks sessions hold or wait for on tables, rows and
// transactions. Table names are only known for this database; the
// catalogs are left out, since every statement takes locks on them, and so
// are indexes and sequences, which go with their tables.
const locksSQL = `
SELECT l.pid,
       l.locktype,
       CASE WHEN c.oid IS NOT NULL THEN pg_catalog.quote_ident(n.nspname) || '.' || pg_catalog.quote_ident(c.relname) ELSE '' END,
       l.mode,
       l.granted
FROM pg_catalog.pg_locks l
LEFT JOIN pg_catalog.pg_class c
       ON c.oid = l.relation
      AND l.database = (SELECT oid FROM pg_catalog.pg_database WHERE datname = pg_catalog.current_database())
LEFT JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE l.pid IS NOT NULL
  AND l.pid <> pg_catalog.pg_backend_pid()
  AND (l.locktype IN ('relation', 'tuple') OR (l.locktype = 'transactionid' AND NOT l.granted))
  AND (n.nspname IS NULL OR (n.nspname NOT LIKE 'pg\_%' AND n.nspname <> 'information_schema'))
  AND (c.oid IS NULL OR c.relkind NOT IN ('i', 'I', 'S'))
  AND (l.relation IS NULL OR c.oid IS NOT NULL OR l.database <> (SELECT oid FROM pg_catalog.pg_database WHERE datname = pg_catalog.current_database()))
ORDER BY l.pid, l.granted, c.relname
LIMIT 20000`

func (c *pgConn) Activity(ctx context.Context) (driver.Activity, error) {
	rows, err := c.conn.Query(ctx, activitySQL, maxSessions+1)
	if err != nil {
		return driver.Activity{}, err
	}
	var out driver.Activity
	byPID := map[int32]int{}
	for rows.Next() {
		var s driver.ServerSession
		var waitType string
		if err := rows.Scan(&s.PID, &s.User, &s.Application, &s.Client, &s.Database, &s.Kind, &s.State,
			&waitType, &s.WaitEvent, &s.Query, &s.QueryMs, &s.StateMs, &s.XactMs, &s.BlockedBy); err != nil {
			rows.Close()
			return driver.Activity{}, err
		}
		s.ClientSession = s.Kind == "client backend"
		s.WaitingLock = waitType == "Lock"
		if s.Query == "<insufficient privilege>" {
			s.Query, s.Hidden = "", true
		}
		if s.BlockedBy == nil {
			s.BlockedBy = []int32{}
		}
		s.Locks = []driver.SessionLock{}
		byPID[s.PID] = len(out.Sessions)
		out.Sessions = append(out.Sessions, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return driver.Activity{}, err
	}
	if len(out.Sessions) > maxSessions {
		out.Sessions, out.Truncated = out.Sessions[:maxSessions], true
	}

	lrows, err := c.conn.Query(ctx, locksSQL)
	if err != nil {
		return driver.Activity{}, err
	}
	defer lrows.Close()
	seen := map[string]bool{}
	for lrows.Next() {
		var pid int32
		var kind, rel, mode string
		var granted bool
		if err := lrows.Scan(&pid, &kind, &rel, &mode, &granted); err != nil {
			return driver.Activity{}, err
		}
		i, ok := byPID[pid]
		if !ok || i >= len(out.Sessions) {
			continue
		}
		l := driver.SessionLock{Kind: lockKind(kind), Relation: rel, Mode: lockMode(mode), Granted: granted}
		// A session takes the same lock on a table more than once; once is enough.
		key := fmt.Sprint(pid, l)
		if seen[key] {
			continue
		}
		seen[key] = true
		out.Sessions[i].Locks = append(out.Sessions[i].Locks, l)
	}
	return out, lrows.Err()
}

func lockKind(t string) string {
	switch t {
	case "relation":
		return "table"
	case "tuple":
		return "row"
	case "transactionid":
		return "transaction"
	}
	return t
}

// lockMode puts a lock mode in words: "RowExclusiveLock" is "row exclusive".
func lockMode(m string) string {
	m = strings.TrimSuffix(m, "Lock")
	var b strings.Builder
	for i, r := range m {
		if unicode.IsUpper(r) {
			if i > 0 {
				b.WriteByte(' ')
			}
			r = unicode.ToLower(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (c *pgConn) CancelStatement(ctx context.Context, pid int32) error {
	return c.signal(ctx, "pg_cancel_backend", pid)
}

func (c *pgConn) EndSession(ctx context.Context, pid int32) error {
	return c.signal(ctx, "pg_terminate_backend", pid)
}

// signal calls pg_cancel_backend or pg_terminate_backend, which are false
// when there is no such session. The server refuses with an error when
// the user may not signal it.
func (c *pgConn) signal(ctx context.Context, fn string, pid int32) error {
	if pid <= 0 {
		return driver.ErrSessionGone
	}
	if uint32(pid) == c.ProcessID() {
		return fmt.Errorf("that is the activity monitor's own session")
	}
	var ok bool
	if err := c.conn.QueryRow(ctx, "SELECT pg_catalog."+fn+"($1)", pid).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return driver.ErrSessionGone
	}
	return nil
}
