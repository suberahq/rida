package postgres

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func TestLockMode(t *testing.T) {
	for in, want := range map[string]string{
		"RowExclusiveLock":         "row exclusive",
		"AccessShareLock":          "access share",
		"ShareUpdateExclusiveLock": "share update exclusive",
		"ExclusiveLock":            "exclusive",
	} {
		if got := lockMode(in); got != want {
			t.Errorf("lockMode(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestActivity has one session hold a row in an open transaction and
// another wait for it, then has the monitor see both, stop the waiting
// statement and end the holding session.
func TestActivity(t *testing.T) {
	mon := open(t).(driver.ActivityConn)
	holder, waiter := open(t), open(t)
	ctx := context.Background()
	s := "rida_activity_test_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	run := func(c driver.Conn, sql string) {
		t.Helper()
		collect(t, mustQuery(t, c, strings.ReplaceAll(sql, "S.", s+".")))
	}
	run(mon, `CREATE SCHEMA `+s)
	t.Cleanup(func() { run(mon, `DROP SCHEMA `+s+` CASCADE`) })
	run(mon, `CREATE TABLE S.orders (id int PRIMARY KEY, status text)`)
	run(mon, `CREATE INDEX ON S.orders (status)`)
	run(mon, `INSERT INTO S.orders VALUES (1, 'new')`)

	run(holder, `BEGIN`)
	run(holder, `UPDATE S.orders SET status = 'paid' WHERE id = 1`)
	waited := make(chan error, 1)
	go func() {
		st, err := waiter.Query(ctx, `UPDATE `+s+`.orders SET status = 'sent' WHERE id = 1`)
		if err == nil {
			for st.Next() {
			}
			err = st.Err()
			st.Close()
		}
		waited <- err
	}()

	hp, wp := int32(holder.ProcessID()), int32(waiter.ProcessID())
	var a driver.Activity
	find := func(pid int32) *driver.ServerSession {
		i := slices.IndexFunc(a.Sessions, func(x driver.ServerSession) bool { return x.PID == pid })
		if i < 0 {
			return nil
		}
		return &a.Sessions[i]
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var err error
		if a, err = mon.Activity(ctx); err != nil {
			t.Fatal(err)
		}
		if w := find(wp); w != nil && w.WaitingLock {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the waiting session never showed as waiting")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if find(int32(mon.ProcessID())) != nil {
		t.Error("the monitor lists its own session")
	}
	h, w := find(hp), find(wp)
	if h == nil || h.State != "idle in transaction" || !h.ClientSession || h.XactMs < 0 {
		t.Fatalf("holder = %+v", h)
	}
	if !strings.Contains(h.Query, "status = 'paid'") || h.Application != "rida" {
		t.Errorf("holder query %q, application %q", h.Query, h.Application)
	}
	table := s + ".orders"
	if !slices.Contains(h.Locks, driver.SessionLock{Kind: "table", Relation: table, Mode: "row exclusive", Granted: true}) {
		t.Errorf("holder locks = %+v", h.Locks)
	}
	if w.State != "active" || !slices.Equal(w.BlockedBy, []int32{hp}) {
		t.Errorf("waiter = %+v", w)
	}
	if slices.ContainsFunc(h.Locks, func(l driver.SessionLock) bool { return l.Relation != table }) {
		t.Errorf("holder locks list an index: %+v", h.Locks)
	}
	if !slices.ContainsFunc(w.Locks, func(l driver.SessionLock) bool { return !l.Granted }) {
		t.Errorf("waiter waits for no lock: %+v", w.Locks)
	}

	if err := mon.CancelStatement(ctx, wp); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-waited:
		if err == nil || !strings.Contains(err.Error(), "canceling statement") {
			t.Errorf("the waiting statement ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the waiting statement was not stopped")
	}

	if err := mon.EndSession(ctx, hp); err != nil {
		t.Fatal(err)
	}
	for deadline = time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		err := mon.CancelStatement(ctx, hp)
		if errors.Is(err, driver.ErrSessionGone) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the ended session is still there: %v", err)
		}
	}
	if err := mon.EndSession(ctx, int32(mon.ProcessID())); err == nil {
		t.Error("the monitor could end its own session")
	}
	// The row the ended session held is free again.
	run(waiter, `UPDATE S.orders SET status = 'sent' WHERE id = 1`)
}
