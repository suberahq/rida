package redis

import (
	"context"
	"errors"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/suberahq/rida/internal/driver"
)

// other opens a second client, named, as another program would.
func other(t *testing.T, name string) *goredis.Client {
	t.Helper()
	o := goredis.NewClient(&goredis.Options{Addr: "127.0.0.1:6379", Username: "rida", Password: "rida", ClientName: name, PoolSize: 1,
		DisableIdentity: true})
	t.Cleanup(func() { _ = o.Close() })
	if err := o.Ping(context.Background()).Err(); err != nil {
		t.Fatal(err)
	}
	return o
}

func find(a driver.Activity, app string) *driver.ServerSession {
	for i := range a.Sessions {
		if a.Sessions[i].Application == app {
			return &a.Sessions[i]
		}
	}
	return nil
}

func TestActivity(t *testing.T) {
	c := connect(t)
	ctx := context.Background()
	blocker := other(t, "rida-test-blocker")
	done := make(chan error, 1)
	go func() { done <- blocker.BLPop(ctx, 30*time.Second, "rida:test:never").Err() }()
	idle := other(t, "rida-test-multi")
	// MULTI on a pinned connection, left open.
	conn := idle.Conn()
	defer conn.Close()
	if err := conn.Process(ctx, goredis.NewStatusCmd(ctx, "MULTI")); err != nil {
		t.Fatal(err)
	}

	var a driver.Activity
	var b, m *driver.ServerSession
	for i := 0; i < 50 && (b == nil || b.State != "blocked"); i++ {
		time.Sleep(20 * time.Millisecond)
		var err error
		if a, err = c.Activity(ctx); err != nil {
			t.Fatal(err)
		}
		b, m = find(a, "rida-test-blocker"), find(a, "rida-test-multi")
	}
	if b == nil || b.State != "blocked" || b.Query != "BLPOP" || b.User != "rida" || b.Database != "db0" {
		t.Fatalf("blocker %+v", b)
	}
	if m == nil || m.State != "idle in transaction" {
		t.Fatalf("multi %+v", m)
	}
	for _, s := range a.Sessions {
		if s.Query == "CLIENT LIST" {
			t.Errorf("Rida's own client is listed: %+v", s)
		}
	}

	// Stopping the wait ends the command, not the client.
	if err := c.CancelStatement(ctx, m.PID); !errors.Is(err, errNotBlocked) {
		t.Errorf("cancel idle: %v", err)
	}
	if err := c.CancelStatement(ctx, b.PID); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || !goredis.HasErrorPrefix(err, "UNBLOCKED") {
		t.Errorf("blpop ended with %v", err)
	}
	if err := c.EndSession(ctx, m.PID); err != nil {
		t.Fatal(err)
	}
	if err := c.EndSession(ctx, m.PID); !errors.Is(err, driver.ErrSessionGone) {
		t.Errorf("second end: %v", err)
	}
	if err := c.CancelStatement(ctx, m.PID); !errors.Is(err, driver.ErrSessionGone) {
		t.Errorf("cancel gone: %v", err)
	}
}

func TestHealth(t *testing.T) {
	c := connect(t)
	h, err := c.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if h.Engine != "Redis" || h.SizeLabel != "Memory in use" || len(h.Largest) == 0 || h.DatabaseBytes <= 0 || h.MaxConnections <= 0 || h.StatsSinceMs <= 0 || h.Connections < 0 {
		t.Errorf("figures %+v", h)
	}
	got := map[string]driver.HealthCheck{}
	for _, ch := range h.Checks {
		got[ch.ID] = ch
		if ch.Detail == "" {
			t.Errorf("%s says nothing", ch.ID)
		}
	}
	for _, id := range []string{"memory", "evictions", "persistence", "fragmentation", "slow-commands", "replication", "connections"} {
		if _, ok := got[id]; !ok {
			t.Errorf("no %s check", id)
		}
	}
	if p := got["persistence"]; p.Status != driver.HealthPass || p.Detail != "Every write goes to the append-only file, and the last writes worked." {
		t.Errorf("persistence %+v", p)
	}
	if r := got["replication"]; r.Status != driver.HealthSkipped {
		t.Errorf("replication %+v", r)
	}
	if s := got["slow-commands"]; s.Status == driver.HealthSkipped {
		t.Errorf("slow log %+v", s)
	}
}
