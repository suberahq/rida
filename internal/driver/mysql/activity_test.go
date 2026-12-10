package mysql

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
	holder, _ := shopConn(t, db)
	waiter, _ := shopConn(t, db)
	all(t, holder, "BEGIN")
	all(t, holder, "UPDATE orders SET total = total WHERE id = 1")
	// The waiter queues behind the holder's row lock.
	done := make(chan error, 1)
	go func() {
		_, err := waiter.Query(ctx, "UPDATE orders SET total = 2 WHERE id = 1")
		done <- err
	}()
	var a driver.Activity
	var h, w *driver.ServerSession
	for i := 0; i < 100; i++ {
		var err error
		if a, err = c.Activity(ctx); err != nil {
			t.Fatal(err)
		}
		h, w = nil, nil
		for i := range a.Sessions {
			switch uint32(a.Sessions[i].PID) {
			case holder.ProcessID():
				h = &a.Sessions[i]
			case waiter.ProcessID():
				w = &a.Sessions[i]
			}
		}
		if w != nil && w.WaitingLock && len(w.BlockedBy) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if h == nil || w == nil {
		t.Fatalf("sessions %+v", a.Sessions)
	}
	if h.State != "idle in transaction" || h.XactMs < 0 || !h.ClientSession || h.Database != db || h.User != "rida" {
		t.Errorf("holder %+v", *h)
	}
	if w.State != "active" || !w.WaitingLock || len(w.BlockedBy) != 1 || w.BlockedBy[0] != int32(holder.ProcessID()) ||
		!strings.Contains(w.Query, "UPDATE orders SET total = 2") {
		t.Errorf("waiter %+v", *w)
	}
	var holds, waits bool
	for _, l := range h.Locks {
		holds = holds || l.Kind == "row" && l.Granted && strings.Contains(l.Relation, "orders") && strings.Contains(l.Mode, "exclusive")
	}
	for _, l := range w.Locks {
		waits = waits || l.Kind == "row" && !l.Granted
	}
	if !holds || !waits {
		t.Errorf("locks: holder %+v, waiter %+v", h.Locks, w.Locks)
	}
	for _, s := range a.Sessions {
		if uint32(s.PID) == c.ProcessID() {
			t.Error("the monitor lists itself")
		}
	}

	// Cancelling the waiter's statement leaves its session.
	if err := c.CancelStatement(ctx, w.PID); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Error("the cancelled statement finished")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the statement was not cancelled")
	}
	if rows, _ := all(t, waiter, "SELECT 1"); rows[0][0] != "1" {
		t.Error("the waiter's session ended")
	}
	// Ending the holder rolls its transaction back.
	if err := c.EndSession(ctx, h.PID); err != nil {
		t.Fatal(err)
	}
	if err := c.EndSession(ctx, h.PID); !errors.Is(err, driver.ErrSessionGone) {
		t.Errorf("ended twice: %v", err)
	}
	if err := c.CancelStatement(ctx, int32(c.ProcessID())); err == nil {
		t.Error("cancelled its own")
	}
}
