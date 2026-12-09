package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

// HealthManager is the part of the core the health page uses.
type HealthManager interface {
	Health(ctx context.Context, sessionID string) (driver.Health, error)
}

// HealthService serves the health page: fixed checks against the
// database's statistics, and how its size changed.
type HealthService struct {
	mgr     HealthManager
	history *historyRecorder
	sizes   *store.DatabaseSizes
	log     *slog.Logger
}

// healthTimeout bounds a run of every check.
const healthTimeout = 60 * time.Second

// HealthReport is a run of the checks.
type HealthReport struct {
	driver.Health
	CheckedAt time.Time `json:"checkedAt"`
	// SizeChange is how much the database grew since SizeSince, the
	// earliest check this past week; SizeSince is nil before there is one.
	SizeChange int64      `json:"sizeChange"`
	SizeSince  *time.Time `json:"sizeSince"`
	// Problem says why there are no checks, such as an engine without any.
	Problem string `json:"problem"`
}

// Check runs every check on the session's database.
func (s *HealthService) Check(ctx context.Context, sessionID string) (HealthReport, error) {
	ctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	now := time.Now().UTC()
	h, err := s.mgr.Health(ctx, sessionID)
	if errors.Is(err, core.ErrNoHealth) {
		return HealthReport{CheckedAt: now, Problem: err.Error(), Health: emptyHealth()}, nil
	}
	if err != nil {
		return HealthReport{}, err
	}
	r := HealthReport{Health: h, CheckedAt: now}
	if r.Checks == nil {
		r.Checks = []driver.HealthCheck{}
	}
	if r.Largest == nil {
		r.Largest = []driver.LargeTable{}
	}
	if c, ok := s.history.connection(sessionID); ok && s.sizes != nil && h.DatabaseBytes >= 0 {
		base, err := s.sizes.Add(c.ID, now, h.DatabaseBytes)
		if err != nil {
			s.log.Error("keep database size", "err", err)
		}
		if base != nil {
			r.SizeChange, r.SizeSince = h.DatabaseBytes-base.Bytes, &base.At
		}
	}
	return r, nil
}

func emptyHealth() driver.Health {
	return driver.Health{DatabaseBytes: -1, Connections: -1, MaxConnections: -1, CacheHit: -1, OldestXactMs: -1,
		StatsSinceMs: -1, Checks: []driver.HealthCheck{}, Largest: []driver.LargeTable{}}
}
