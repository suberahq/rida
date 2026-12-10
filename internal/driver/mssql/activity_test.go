package mssql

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
	holder, waiter := otherSession(t, c), otherSession(t, c)
	all(t, holder, "BEGIN TRANSACTION")
	all(t, holder, "UPDATE sales.orders SET total = total WHERE id = 1")
	done := make(chan error, 1)
	go func() {
		st, err := waiter.Query(ctx, "UPDATE sales.orders SET total = 2 WHERE id = 1")
		if err == nil {
			for st.Next() {
			}
			err = st.Err()
			st.Close()
		}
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
		if w != nil && w.WaitingLock {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if h == nil || w == nil {
		t.Fatalf("sessions %+v", a.Sessions)
	}
	// Rida's own check after the holder's statement is not shown.
	if h.State != "idle in transaction" || h.XactMs < 0 || h.Database != db || h.User != "rida" || h.Query != "" {
		t.Errorf("holder %+v", *h)
	}
	if w.State != "active" || !w.WaitingLock || len(w.BlockedBy) != 1 || w.BlockedBy[0] != int32(holder.ProcessID()) ||
		!strings.Contains(w.Query, "[sales].[orders]") || !strings.HasPrefix(w.WaitEvent, "lck_") {
		t.Errorf("waiter %+v", *w)
	}
	var holds, waits bool
	for _, l := range h.Locks {
		if l.Kind == "row" && strings.HasPrefix(l.Mode, "intent") {
			t.Errorf("a page's intent lock as a row's: %+v", l)
		}
		holds = holds || l.Kind == "row" && l.Granted && l.Relation == "[sales].[orders]" && l.Mode == "exclusive"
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
	if err := c.CancelStatement(ctx, w.PID); err == nil || !strings.Contains(err.Error(), "end it instead") {
		t.Errorf("cancel: %v", err)
	}
	// Ending the holder rolls it back, and the waiter goes on.
	if err := c.EndSession(ctx, h.PID); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("the waiter: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the waiter still waits")
	}
	// A session still closing may take a second KILL; once gone, it is gone.
	var err error
	for i := 0; i < 50; i++ {
		if err = c.EndSession(ctx, h.PID); errors.Is(err, driver.ErrSessionGone) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !errors.Is(err, driver.ErrSessionGone) {
		t.Errorf("ended twice: %v", err)
	}
	if err := c.EndSession(ctx, int32(c.ProcessID())); err == nil {
		t.Error("ended its own")
	}
}
