package mssql

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/suberahq/rida/internal/driver"
)

// maxSessions caps how many sessions one Activity call reads.
const maxSessions = 2000

// activitySQL lists the users' sessions but this one, each with what it
// runs now, or ran last: the running statement of its batch, the wait it
// is in, who blocks it, and how long its transaction is open. Without
// VIEW SERVER STATE, a login sees only its own sessions.
const activitySQL = `
SELECT TOP (@p1) s.session_id, ISNULL(s.login_name, ''), ISNULL(s.program_name, ''), ISNULL(cn.client_net_address, ''),
       ISNULL(DB_NAME(s.database_id), ''), s.status, ISNULL(r.status, ''), ISNULL(r.wait_type, ''),
       ISNULL(r.blocking_session_id, 0), s.open_transaction_count,
       ISNULL(CASE WHEN r.session_id IS NOT NULL AND r.statement_start_offset >= 0
           THEN SUBSTRING(t.text, r.statement_start_offset / 2 + 1,
               (CASE r.statement_end_offset WHEN -1 THEN DATALENGTH(t.text) ELSE r.statement_end_offset END - r.statement_start_offset) / 2 + 1)
           ELSE t.text END, ''),
       ISNULL(DATEDIFF_BIG(millisecond, ISNULL(r.start_time, s.last_request_start_time), SYSDATETIME()), -1),
       ISNULL(DATEDIFF_BIG(millisecond, CASE WHEN r.session_id IS NOT NULL THEN r.start_time ELSE s.last_request_end_time END, SYSDATETIME()), -1),
       ISNULL((SELECT DATEDIFF_BIG(millisecond, MIN(at.transaction_begin_time), SYSDATETIME())
           FROM sys.dm_tran_session_transactions st JOIN sys.dm_tran_active_transactions at ON at.transaction_id = st.transaction_id
           WHERE st.session_id = s.session_id), -1)
FROM sys.dm_exec_sessions s
OUTER APPLY (SELECT TOP (1) * FROM sys.dm_exec_requests x WHERE x.session_id = s.session_id ORDER BY x.request_id) r
OUTER APPLY (SELECT TOP (1) client_net_address, most_recent_sql_handle FROM sys.dm_exec_connections x
    WHERE x.session_id = s.session_id ORDER BY x.connect_time) cn
OUTER APPLY sys.dm_exec_sql_text(ISNULL(r.sql_handle, cn.most_recent_sql_handle)) t
WHERE s.is_user_process = 1 AND s.session_id <> @@SPID
ORDER BY s.session_id`

// locksSQL lists the locks sessions hold or wait for on this database's
// tables and their rows, a table's row and page locks as one.
const locksSQL = `
SELECT DISTINCT TOP (20000) l.request_session_id,
       CASE l.resource_type WHEN 'OBJECT' THEN 'table' ELSE 'row' END,
       ISNULL(QUOTENAME(OBJECT_SCHEMA_NAME(ISNULL(p.object_id, l.resource_associated_entity_id))) + '.' +
           QUOTENAME(OBJECT_NAME(ISNULL(p.object_id, l.resource_associated_entity_id))), ''),
       l.request_mode, CAST(CASE l.request_status WHEN 'GRANT' THEN 1 ELSE 0 END AS bit)
FROM sys.dm_tran_locks l
LEFT JOIN sys.partitions p ON l.resource_type IN ('KEY', 'RID', 'PAGE') AND p.hobt_id = l.resource_associated_entity_id
WHERE l.resource_database_id = DB_ID()
  AND (l.resource_type IN ('OBJECT', 'KEY', 'RID') OR l.resource_type = 'PAGE' AND l.request_status <> 'GRANT')
  AND l.request_session_id <> @@SPID
  AND ISNULL(OBJECT_SCHEMA_NAME(ISNULL(p.object_id, l.resource_associated_entity_id)), 'sys') <> 'sys'
ORDER BY 1`

// Activity lists the users' sessions on the server.
func (c *msConn) Activity(ctx context.Context) (driver.Activity, error) {
	rows, err := c.queryRows(ctx, activitySQL, maxSessions+1)
	if err != nil {
		return driver.Activity{}, err
	}
	out := driver.Activity{NoCancel: cancelNote}
	byID := map[int32]int{}
	for rows.Next() {
		var s driver.ServerSession
		var status, reqStatus, wait string
		var pid int16
		var blocker int16
		var openTx int32
		if err := rows.Scan(&pid, &s.User, &s.Application, &s.Client, &s.Database, &status, &reqStatus, &wait, &blocker,
			&openTx, &s.Query, &s.QueryMs, &s.StateMs, &s.XactMs); err != nil {
			rows.Close()
			return driver.Activity{}, c.fail(ctx, err)
		}
		s.PID, s.Kind, s.ClientSession = int32(pid), "user session", true
		s.WaitEvent = strings.ToLower(wait)
		s.Query = strings.TrimSpace(s.Query)
		if s.Query == followSQL {
			// Rida's own check after a statement, not the user's.
			s.Query = ""
		}
		switch {
		case reqStatus != "" && reqStatus != "background" && reqStatus != "sleeping":
			s.State = "active"
			s.WaitingLock = strings.HasPrefix(wait, "LCK_")
		case openTx > 0:
			s.State = "idle in transaction"
		case status == "sleeping" || status == "dormant":
			s.State = "idle"
		default:
			s.State = status
		}
		if openTx == 0 {
			s.XactMs = -1
		}
		s.BlockedBy, s.Locks = []int32{}, []driver.SessionLock{}
		if blocker > 0 && int32(blocker) != s.PID {
			s.BlockedBy = append(s.BlockedBy, int32(blocker))
		}
		byID[s.PID] = len(out.Sessions)
		out.Sessions = append(out.Sessions, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return driver.Activity{}, c.fail(ctx, err)
	}
	if len(out.Sessions) > maxSessions {
		out.Sessions, out.Truncated = out.Sessions[:maxSessions], true
	}

	lrows, err := c.queryRows(ctx, locksSQL)
	if err != nil {
		// Locks need VIEW SERVER STATE too; the sessions stand without.
		return out, nil
	}
	defer lrows.Close()
	for lrows.Next() {
		var pid int16
		var l driver.SessionLock
		var mode string
		if err := lrows.Scan(&pid, &l.Kind, &l.Relation, &mode, &l.Granted); err != nil {
			return driver.Activity{}, c.fail(ctx, err)
		}
		i, ok := byID[int32(pid)]
		if !ok || i >= len(out.Sessions) {
			continue
		}
		l.Mode = lockMode(mode)
		out.Sessions[i].Locks = append(out.Sessions[i].Locks, l)
	}
	return out, c.fail(ctx, lrows.Err())
}

// lockMode puts a lock mode in words: "IX" is "intent exclusive".
func lockMode(m string) string {
	words := map[string]string{"S": "shared", "X": "exclusive", "U": "update", "IS": "intent shared", "IX": "intent exclusive",
		"IU": "intent update", "SIX": "shared with intent exclusive", "SIU": "shared with intent update",
		"UIX": "update with intent exclusive", "Sch-S": "schema stability", "Sch-M": "schema modification", "BU": "bulk update"}
	if w, ok := words[m]; ok {
		return w
	}
	return m
}

// CancelStatement cannot stop another session's statement: SQL Server
// stops one only from the session that sent it, or by ending the session.
func (c *msConn) CancelStatement(context.Context, int32) error {
	return errors.New(cancelNote)
}

const cancelNote = "SQL Server stops another session's statement only by ending the session; end it instead"

// EndSession ends a session with KILL, which rolls back its transaction.
func (c *msConn) EndSession(ctx context.Context, pid int32) error {
	if pid <= 0 {
		return driver.ErrSessionGone
	}
	if uint32(pid) == c.ProcessID() {
		return fmt.Errorf("that is the activity monitor's own session")
	}
	err := c.exec(ctx, fmt.Sprintf("KILL %d", pid))
	if number(err) == 6106 { // Process ID is not an active process ID
		return driver.ErrSessionGone
	}
	return err
}

var _ driver.ActivityConn = (*msConn)(nil)
