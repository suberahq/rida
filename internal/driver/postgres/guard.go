package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/suberahq/rida/internal/driver"
)

var _ driver.GuardConn = (*pgConn)(nil)

// InTransaction says whether the session is inside a transaction.
func (c *pgConn) InTransaction() bool { return c.conn.PgConn().TxStatus() != 'I' }

// SetReadOnly sets default_transaction_read_only for the session, so the
// server itself refuses writes, even from functions a SELECT calls.
func (c *pgConn) SetReadOnly(ctx context.Context, on bool) error {
	v := "off"
	if on {
		v = "on"
	}
	_, err := c.conn.Exec(ctx, "SET default_transaction_read_only = "+v, pgx.QueryExecModeSimpleProtocol)
	return err
}

// guardSavepoint is the savepoint a write runs after inside the user's
// own transaction.
const guardSavepoint = "rida_policy"

type pgGuard struct {
	c   *pgConn
	own bool
	// ended is true once committed or rolled back: ending twice does
	// nothing, so a savepoint is never rolled back after its release.
	ended bool
}

// Guard begins a transaction for a write, with statement_timeout set for
// it alone, or a savepoint inside the session's own transaction.
func (c *pgConn) Guard(ctx context.Context, timeout time.Duration) (driver.Guarded, error) {
	if c.InTransaction() {
		if _, err := c.conn.Exec(ctx, "SAVEPOINT "+guardSavepoint, pgx.QueryExecModeSimpleProtocol); err != nil {
			return nil, err
		}
		return &pgGuard{c: c}, nil
	}
	sql := "BEGIN"
	if timeout > 0 {
		sql += fmt.Sprintf("; SET LOCAL statement_timeout = %d", timeout.Milliseconds())
	}
	if _, err := c.conn.Exec(ctx, sql, pgx.QueryExecModeSimpleProtocol); err != nil {
		if c.InTransaction() {
			_, _ = c.conn.Exec(context.WithoutCancel(ctx), "ROLLBACK", pgx.QueryExecModeSimpleProtocol)
		}
		return nil, err
	}
	return &pgGuard{c: c, own: true}, nil
}

func (g *pgGuard) Commit(ctx context.Context) error {
	if g.ended {
		return errors.New("the write already ended")
	}
	g.ended = true
	sql := "COMMIT"
	if !g.own {
		sql = "RELEASE SAVEPOINT " + guardSavepoint
	}
	tag, err := g.c.conn.Exec(ctx, sql, pgx.QueryExecModeSimpleProtocol)
	if err == nil && g.own && tag.String() == "ROLLBACK" {
		// COMMIT of a failed transaction rolls it back.
		return fmt.Errorf("the transaction failed and was rolled back")
	}
	return err
}

func (g *pgGuard) Rollback(ctx context.Context) error {
	if g.ended {
		return nil
	}
	g.ended = true
	if g.c.conn.IsClosed() {
		return nil // the server rolled back when the connection ended
	}
	sql := "ROLLBACK"
	if !g.own {
		sql = "ROLLBACK TO SAVEPOINT " + guardSavepoint + "; RELEASE SAVEPOINT " + guardSavepoint
	}
	_, err := g.c.conn.Exec(context.WithoutCancel(ctx), sql, pgx.QueryExecModeSimpleProtocol)
	return err
}
