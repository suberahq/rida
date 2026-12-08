package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/suberahq/rida/internal/driver"
)

// lookupTimeout bounds one Lookup, so a search never holds the session.
const lookupTimeout = "2s"

func (c *pgConn) Lookup(ctx context.Context, sel driver.Select) ([]driver.Column, [][]*string, error) {
	sql, args, err := dialect{}.SelectRows(sel)
	if err != nil {
		return nil, nil, err
	}
	cols, rows, _, err := c.readOnly(ctx, lookupTimeout, sql, args, sel.Limit)
	return cols, rows, err
}

// QueryReadOnly runs one statement through the extended protocol, which
// takes a single statement only: sql cannot end the read-only transaction
// and go on.
func (c *pgConn) QueryReadOnly(ctx context.Context, sql string, args []any, maxRows int, timeout time.Duration) ([]driver.Column, [][]*string, bool, error) {
	return c.readOnly(ctx, fmt.Sprintf("%dms", timeout.Milliseconds()), sql, args, maxRows)
}

// readOnly runs sql in a read-only transaction limited to timeout, keeping
// at most maxRows rows (all when maxRows is 0).
func (c *pgConn) readOnly(ctx context.Context, timeout, sql string, args []any, maxRows int) (cols []driver.Column, out [][]*string, truncated bool, err error) {
	if c.conn.PgConn().TxStatus() != 'I' {
		return nil, nil, false, driver.ErrInTransaction
	}
	if _, err := c.conn.Exec(ctx, "BEGIN READ ONLY", pgx.QueryExecModeSimpleProtocol); err != nil {
		return nil, nil, false, err
	}
	defer func() {
		if _, rbErr := c.conn.Exec(context.WithoutCancel(ctx), "ROLLBACK", pgx.QueryExecModeSimpleProtocol); rbErr != nil && err == nil {
			err = rbErr
		}
	}()
	if _, err := c.conn.Exec(ctx, "SET LOCAL statement_timeout = '"+timeout+"'", pgx.QueryExecModeSimpleProtocol); err != nil {
		return nil, nil, false, err
	}
	rows, err := c.conn.Query(ctx, sql, append([]any{textResults}, args...)...)
	if err != nil {
		return nil, nil, false, err
	}
	defer rows.Close()
	cols = columns(c.conn, rows.FieldDescriptions())
	out = [][]*string{}
	for rows.Next() {
		if maxRows > 0 && len(out) == maxRows {
			truncated = true
			break
		}
		raw := rows.RawValues()
		row := make([]*string, len(raw))
		for i, v := range raw {
			if v != nil {
				s := string(v)
				row[i] = &s
			}
		}
		out = append(out, row)
	}
	if truncated {
		rows.Close()
		return cols, out, true, nil
	}
	return cols, out, false, rows.Err()
}
