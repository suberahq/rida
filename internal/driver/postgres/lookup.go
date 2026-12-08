package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/suberahq/rida/internal/driver"
)

// lookupTimeout bounds one Lookup, so a search never holds the session.
const lookupTimeout = "2s"

func (c *pgConn) Lookup(ctx context.Context, sel driver.Select) (cols []driver.Column, out [][]*string, err error) {
	if c.conn.PgConn().TxStatus() != 'I' {
		return nil, nil, driver.ErrInTransaction
	}
	sql, args, err := dialect{}.SelectRows(sel)
	if err != nil {
		return nil, nil, err
	}
	if _, err := c.conn.Exec(ctx, "BEGIN READ ONLY", pgx.QueryExecModeSimpleProtocol); err != nil {
		return nil, nil, err
	}
	defer func() {
		if _, rbErr := c.conn.Exec(context.WithoutCancel(ctx), "ROLLBACK", pgx.QueryExecModeSimpleProtocol); rbErr != nil && err == nil {
			err = rbErr
		}
	}()
	if _, err := c.conn.Exec(ctx, "SET LOCAL statement_timeout = '"+lookupTimeout+"'", pgx.QueryExecModeSimpleProtocol); err != nil {
		return nil, nil, err
	}
	rows, err := c.conn.Query(ctx, sql, append([]any{textResults}, args...)...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	cols = columns(c.conn, rows.FieldDescriptions())
	out = [][]*string{}
	for rows.Next() {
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
	return cols, out, rows.Err()
}
