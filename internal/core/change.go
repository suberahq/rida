package core

import (
	"context"
	"errors"
	"time"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/policy"
)

// ErrNoChangeReview is returned when the engine cannot review schema
// changes.
var ErrNoChangeReview = errors.New("this database cannot review schema changes")

// changeLockWait is how long a change waits for a table lock before it
// gives up, so queries never queue behind it for long.
const changeLockWait = 5 * time.Second

// ReviewChange reads what a schema change would do, on the session's
// monitor connection, so it answers while the session runs a statement.
func (m *Manager) ReviewChange(ctx context.Context, sessionID, sql string, opts driver.ChangeOptions) (driver.ChangeReview, error) {
	var rv driver.ChangeReview
	err := m.withMonitor(ctx, sessionID, func(c driver.ActivityConn) (err error) {
		cc, ok := c.(driver.ChangeConn)
		if !ok {
			return ErrNoChangeReview
		}
		rv, err = cc.ReviewChange(ctx, sql, opts)
		return err
	})
	if errors.Is(err, ErrNoActivity) {
		err = ErrNoChangeReview
	}
	return rv, err
}

// RunChange makes a reviewed schema change on a connection of its own,
// so the session stays free while an index builds. Cancelling ctx stops
// it. When a concurrent build fails, the invalid index it left is named.
func (m *Manager) RunChange(ctx context.Context, sessionID, statement string) (driver.ChangeRun, error) {
	if err := m.ChangeAllowed(sessionID, statement); err != nil {
		return driver.ChangeRun{}, err
	}
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if !ok {
		return driver.ChangeRun{}, ErrNoSession
	}
	run, err := runChange(ctx, s.drv, s.cfg, statement)
	if err != nil && run.Invalid == "" {
		// The build's own connection may be gone after a cancel; the
		// monitor looks instead.
		_ = m.withMonitor(context.WithoutCancel(ctx), sessionID, func(c driver.ActivityConn) error {
			if cc, ok := c.(driver.ChangeConn); ok {
				run.Invalid, _ = cc.LeftInvalid(context.WithoutCancel(ctx), statement)
			}
			return nil
		})
	}
	return run, err
}

// RunChangeOn reviews a statement on another database, such as staging,
// and makes it there as written, when pol, that database's policy, lets
// it; nil is none. The connection, and cfg.Tunnel, are closed afterwards. Once it is made,
// a policy that asks for a staging run first lets it run elsewhere.
func (m *Manager) RunChangeOn(ctx context.Context, driverName string, cfg driver.ConnConfig, statement string, pol *policy.Policy) (driver.ChangeReview, driver.ChangeRun, error) {
	if pol != nil {
		if err := changeAllowed(*pol, ClassifyFor(driverName, statement), true); err != nil {
			return driver.ChangeReview{}, driver.ChangeRun{}, err
		}
	}
	if cfg.Tunnel != nil {
		defer cfg.Tunnel.Close()
	}
	drv, err := driver.Lookup(driverName)
	if err != nil {
		return driver.ChangeReview{}, driver.ChangeRun{}, err
	}
	conn, err := drv.Open(ctx, cfg)
	if err != nil {
		return driver.ChangeReview{}, driver.ChangeRun{}, err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	cc, ok := conn.(driver.ChangeConn)
	if !ok {
		return driver.ChangeReview{}, driver.ChangeRun{}, ErrNoChangeReview
	}
	rv, err := cc.ReviewChange(ctx, statement, driver.ChangeOptions{AsWritten: true})
	if err != nil {
		return rv, driver.ChangeRun{}, err
	}
	if rv.Blocked != "" {
		return rv, driver.ChangeRun{}, errors.New(rv.Blocked)
	}
	run, err := cc.RunChange(ctx, statement, changeLockWait)
	if err != nil && !conn.IsClosed() {
		run.Invalid, _ = cc.LeftInvalid(context.WithoutCancel(ctx), statement)
	}
	if err == nil {
		m.Staged(statement)
	}
	return rv, run, err
}

func runChange(ctx context.Context, drv driver.Driver, cfg driver.ConnConfig, statement string) (driver.ChangeRun, error) {
	conn, err := drv.Open(ctx, cfg)
	if err != nil {
		return driver.ChangeRun{}, err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	cc, ok := conn.(driver.ChangeConn)
	if !ok {
		return driver.ChangeRun{}, ErrNoChangeReview
	}
	run, err := cc.RunChange(ctx, statement, changeLockWait)
	if err != nil && !conn.IsClosed() && ctx.Err() == nil {
		run.Invalid, _ = cc.LeftInvalid(ctx, statement)
	}
	return run, err
}

// ChangeProgress reads how far an index build on a table is.
func (m *Manager) ChangeProgress(ctx context.Context, sessionID, schema, table string) (driver.ChangeProgress, error) {
	var p driver.ChangeProgress
	err := m.withMonitor(ctx, sessionID, func(c driver.ActivityConn) (err error) {
		cc, ok := c.(driver.ChangeConn)
		if !ok {
			return ErrNoChangeReview
		}
		p, err = cc.ChangeProgress(ctx, schema, table)
		return err
	})
	return p, err
}

// LeftInvalid names the invalid index a failed or stopped concurrent
// build of statement left behind, or "" when there is none.
func (m *Manager) LeftInvalid(ctx context.Context, sessionID, statement string) (string, error) {
	var name string
	err := m.withMonitor(ctx, sessionID, func(c driver.ActivityConn) (err error) {
		cc, ok := c.(driver.ChangeConn)
		if !ok {
			return ErrNoChangeReview
		}
		name, err = cc.LeftInvalid(ctx, statement)
		return err
	})
	return name, err
}
