package clickhouse

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func TestActivity(t *testing.T) {
	c, db := shop(t)
	ctx := context.Background()
	other, err := chDriver{}.Open(ctx, testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close(ctx)
	done := make(chan error, 1)
	go func() {
		st, err := other.Query(ctx, "SELECT count() FROM numbers(100000000000) WHERE rand() = 0 SETTINGS max_execution_time = 60")
		if err == nil {
			for st.Next() {
			}
			err = st.Err()
			st.Close()
		}
		done <- err
	}()
	var s *driver.ServerSession
	var a driver.Activity
	for i := 0; i < 100 && s == nil; i++ {
		if a, err = c.Activity(ctx); err != nil {
			t.Fatal(err)
		}
		for i := range a.Sessions {
			if strings.Contains(a.Sessions[i].Query, "numbers(100000000000)") {
				s = &a.Sessions[i]
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if s == nil {
		t.Fatalf("not listed: %+v", a.Sessions)
	}
	if s.PID <= 0 || len(s.Ref) < 10 || s.State != "active" || s.User != "rida" || s.Application != "Rida" || !s.ClientSession ||
		s.XactMs != -1 || a.NoEnd == "" || a.NoCancel != "" {
		t.Errorf("session %+v", *s)
	}
	_ = db
	// The same query keeps its number.
	again, _ := c.Activity(ctx)
	for _, x := range again.Sessions {
		if x.Ref == s.Ref && x.PID != s.PID {
			t.Errorf("renumbered: %d then %d", s.PID, x.PID)
		}
		if strings.Contains(x.Query, "system.processes") {
			t.Error("the monitor lists itself")
		}
	}
	if err := c.EndSession(ctx, s.PID); err == nil {
		t.Error("ended a session")
	}
	if err := c.CancelStatement(ctx, s.PID); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "cancel") {
			t.Errorf("the query: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the query still runs")
	}
	if _, err := c.Activity(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.CancelStatement(ctx, s.PID); !errors.Is(err, driver.ErrSessionGone) {
		t.Errorf("cancelled twice: %v", err)
	}
}

func TestHealth(t *testing.T) {
	c, db := shop(t)
	ctx := context.Background()
	all(t, c, "CREATE TABLE stuck (id UInt32, v UInt32) ENGINE = MergeTree ORDER BY id")
	all(t, c, "INSERT INTO stuck VALUES (1, 1)")
	all(t, c, "ALTER TABLE stuck UPDATE v = throwIf(id = 1, 'no') WHERE 1")
	var h driver.Health
	var err error
	for i := 0; i < 50; i++ {
		if h, err = c.Health(ctx); err != nil {
			t.Fatal(err)
		}
		if m := find(h, "mutations"); m.Status == driver.HealthFail {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Cleanup(func() {
		all(t, c, "KILL MUTATION WHERE database = '"+db+"' AND table = 'stuck' SYNC")
	})
	if h.Engine != "ClickHouse" || h.DatabaseBytes <= 0 || h.StatsSinceMs <= 0 || h.MaxConnections <= 0 || h.Connections < 0 ||
		h.CacheHit < 0 || h.CacheHit > 1 {
		t.Errorf("figures %+v", h)
	}
	for _, id := range []string{"slow-queries", "parts", "mutations", "replication", "disks", "detached-parts", "connections"} {
		ch := find(h, id)
		if ch.ID == "" || ch.Detail == "" || ch.About == "" || strings.HasPrefix(ch.Detail, "Could not run") {
			t.Errorf("%s: %+v", id, ch)
		}
	}
	m := find(h, "mutations")
	if m.Status != driver.HealthFail || len(m.Items) != 1 || m.Items[0].Name != "stuck" || m.Items[0].Schema != db ||
		!strings.HasPrefix(m.Items[0].Detail, "failing: no; UPDATE") || !strings.Contains(m.SQL, "KILL MUTATION WHERE database = '"+db+"'") {
		t.Errorf("mutations %+v", m)
	}
	if r := find(h, "replication"); r.Status != driver.HealthSkipped {
		t.Errorf("replication %+v", r)
	}
	var listed bool
	for _, l := range h.Largest {
		listed = listed || l.Schema == db
	}
	if !listed {
		t.Errorf("largest %+v", h.Largest)
	}
}

func find(h driver.Health, id string) driver.HealthCheck {
	for _, ch := range h.Checks {
		if ch.ID == id {
			return ch
		}
	}
	return driver.HealthCheck{}
}
