package main

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

type fakeMonitor struct{ ended, cancelled []int32 }

func (f *fakeMonitor) Activity(context.Context, string) (driver.Activity, error) {
	return driver.Activity{}, nil
}

func (f *fakeMonitor) CancelStatement(_ context.Context, _ string, pid int32) error {
	f.cancelled = append(f.cancelled, pid)
	return nil
}

func (f *fakeMonitor) EndSession(_ context.Context, _ string, pid int32) error {
	f.ended = append(f.ended, pid)
	return nil
}

func TestMonitorService(t *testing.T) {
	f := &fakeMonitor{}
	r := newHistoryRecorder(nil, nil, nil)
	r.track("staging", store.Connection{Name: "shop", Environment: store.EnvStaging})
	r.track("prod", store.Connection{Name: "shop", Environment: store.EnvProduction})
	s := &MonitorService{mgr: f, history: r, log: slog.New(slog.DiscardHandler)}
	ctx := context.Background()

	a, err := s.Activity(ctx, "staging")
	if err != nil || a.Sessions == nil {
		t.Fatalf("activity = %+v, %v", a, err)
	}
	if err := s.CancelStatement(ctx, "prod", 7); err != nil {
		t.Fatal(err)
	}
	if err := s.EndSession(ctx, "staging", 8, ""); err != nil {
		t.Fatal(err)
	}
	// Production, and a connection Rida does not know, need the number typed.
	for _, id := range []string{"prod", "unknown"} {
		if err := s.EndSession(ctx, id, 9, ""); !errors.Is(err, ErrConfirmEnd) {
			t.Errorf("%s without confirming: %v", id, err)
		}
		if err := s.EndSession(ctx, id, 9, "90"); !errors.Is(err, ErrConfirmEnd) {
			t.Errorf("%s with the wrong number: %v", id, err)
		}
	}
	if err := s.EndSession(ctx, "prod", 9, " 9 "); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.cancelled, []int32{7}) || !slices.Equal(f.ended, []int32{8, 9}) {
		t.Errorf("cancelled %v, ended %v", f.cancelled, f.ended)
	}
}
