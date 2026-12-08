package main

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

// MonitorManager is the part of the core the activity monitor uses.
type MonitorManager interface {
	Activity(ctx context.Context, sessionID string) (driver.Activity, error)
	CancelStatement(ctx context.Context, sessionID string, pid int32) error
	EndSession(ctx context.Context, sessionID string, pid int32) error
}

// MonitorService serves the activity monitor: the server's sessions, and
// stopping their statements or ending them.
type MonitorService struct {
	mgr     MonitorManager
	history *historyRecorder
	log     *slog.Logger
}

// ErrConfirmEnd is returned when ending a session on production, or on a
// connection Rida does not know, without its number typed to confirm.
var ErrConfirmEnd = errors.New("type the session's number to end it on production")

// Activity lists the server's sessions.
func (s *MonitorService) Activity(ctx context.Context, sessionID string) (driver.Activity, error) {
	a, err := s.mgr.Activity(ctx, sessionID)
	if err != nil {
		return driver.Activity{}, err
	}
	if a.Sessions == nil {
		a.Sessions = []driver.ServerSession{}
	}
	return a, nil
}

// CancelStatement stops the statement the server session pid runs. Its
// transaction, if any, stays open, failed.
func (s *MonitorService) CancelStatement(ctx context.Context, sessionID string, pid int32) error {
	if err := s.mgr.CancelStatement(ctx, sessionID, pid); err != nil {
		return err
	}
	s.log.Info("server statement cancelled", "session", sessionID, "pid", pid)
	return nil
}

// EndSession closes the server session pid, rolling back its open
// transaction. On production, or a connection Rida does not know, confirm
// must be the session's number, typed.
func (s *MonitorService) EndSession(ctx context.Context, sessionID string, pid int32, confirm string) error {
	if c, ok := s.history.connection(sessionID); !ok || c.Environment == store.EnvProduction {
		if strings.TrimSpace(confirm) != strconv.Itoa(int(pid)) {
			return ErrConfirmEnd
		}
	}
	if err := s.mgr.EndSession(ctx, sessionID, pid); err != nil {
		return err
	}
	s.log.Info("server session ended", "session", sessionID, "pid", pid)
	return nil
}
