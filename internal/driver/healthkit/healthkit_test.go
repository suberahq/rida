package healthkit

import (
	"strings"
	"testing"

	"github.com/suberahq/rida/internal/driver"
)

func TestSessionChecks(t *testing.T) {
	a := driver.Activity{Sessions: []driver.ServerSession{
		{PID: 1, User: "app", Application: "api", ClientSession: true, State: "active", QueryMs: 6 * 60_000, StateMs: 6 * 60_000, XactMs: 6 * 60_000},
		{PID: 2, User: "app", Application: "api", ClientSession: true, State: "active", QueryMs: 90_000, XactMs: -1},
		{PID: 3, User: "bob", ClientSession: true, State: "idle in transaction", StateMs: 10 * 60_000, XactMs: -1},
		{PID: 4, User: "system user", State: "active", QueryMs: 99 * 60_000},
	}}
	s := Sessions(a)
	if len(s) != 3 {
		t.Fatalf("sessions %+v", s)
	}
	h := New("Test")
	Figures(&h, s)
	if h.Connections != 3 || h.OldestXactMs != 6*60_000 || h.LongXacts != 1 {
		t.Errorf("figures %+v", h)
	}
	slow := SlowQueries(s, "View and end")
	if slow.Status != driver.HealthFail || len(slow.Items) != 2 || slow.Items[0].PID != 1 || slow.ActionLabel != "View and end" ||
		slow.Detail != "2 queries have run for over a minute; the longest, from api as app, for 6 min" {
		t.Errorf("slow %+v", slow)
	}
	idle := IdleTransactions(s)
	if idle.Status != driver.HealthWarning || len(idle.Items) != 1 || idle.Items[0].Detail != "idle for 10 min" {
		t.Errorf("idle %+v", idle)
	}
	conn := ConnectionUse(s, 4)
	if conn.Status != driver.HealthWarning || conn.Items[0].Name != "api" || conn.Items[0].Detail != "2 sessions" {
		t.Errorf("connections %+v", conn)
	}
	if ConnectionUse(s, 0).Status != driver.HealthSkipped {
		t.Error("no limit")
	}
}

func TestUnusedIndexes(t *testing.T) {
	drop := func(i Index) string { return "DROP " + i.Name + ";" }
	week := UnusedMinStats.Milliseconds()
	if ch := UnusedIndexes(nil, week/2, "", drop); ch.Status != driver.HealthSkipped {
		t.Errorf("young statistics %+v", ch)
	}
	rows := []Index{{Schema: "s", Name: "small", Table: "t", Bytes: 1000}, {Schema: "s", Name: "big", Table: "t", Bytes: 5 << 20},
		{Schema: "s", Name: "unknown", Table: "t", Bytes: -1}}
	ch := UnusedIndexes(rows, week, "A note.", drop)
	if ch.Status != driver.HealthWarning || len(ch.Items) != 2 || ch.Items[0].Name != "big" || ch.Items[1].Detail != "on t, size unknown" ||
		!strings.Contains(ch.SQL, "-- A note.\n") || !strings.Contains(ch.SQL, "DROP big; -- 5.0 MB\n") || strings.Contains(ch.SQL, "small") {
		t.Errorf("unused %+v", ch)
	}
	if ch := UnusedIndexes(rows[:1], week, "", drop); ch.Status != driver.HealthPass || ch.Detail != "Every index over 1 MB has been used; 1 smaller one is unused" {
		t.Errorf("small only %+v", ch)
	}
}

func TestCounterLimits(t *testing.T) {
	fix := func(c Counter) string { return "WIDEN " + c.Table + ";" }
	rows := []Counter{{Schema: "s", Table: "a", Column: "id", Type: "int", Value: 2_000_000_000, Max: 2147483647},
		{Schema: "s", Table: "b", Column: "id", Type: "smallint", Value: 25000, Max: 32767},
		{Schema: "s", Table: "c", Column: "id", Type: "int", Value: 5, Max: 2147483647}}
	ch := CounterLimits("x", "X", "about", rows, fix)
	if ch.Status != driver.HealthFail || len(ch.Items) != 2 || ch.Items[0].Name != "a" || !strings.Contains(ch.SQL, "WIDEN a;\nWIDEN b;\n") ||
		ch.Detail != "2 columns past 75% of their range; the most, a.id, at 93%" {
		t.Errorf("counters %+v", ch)
	}
	if ch := CounterLimits("x", "X", "about", rows[2:], fix); ch.Status != driver.HealthPass || ch.Detail != "1 column checked; none past 75% of its range" {
		t.Errorf("fine %+v", ch)
	}
}
