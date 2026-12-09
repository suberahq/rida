package postgres

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func TestHealthSessions(t *testing.T) {
	min := time.Minute.Milliseconds()
	sessions := []healthSession{
		{pid: 1, app: "app_worker", user: "app", state: "active", queryMs: 12 * min, xactMs: 12 * min},
		{pid: 2, app: "psql", state: "active", queryMs: 2 * min},
		{pid: 3, state: "active", queryMs: 1000},
		{pid: 4, app: "web", state: "idle in transaction", stateMs: 40 * min, xactMs: 41 * min},
		{pid: 5, app: "web", state: "idle", stateMs: 90 * min},
	}
	slow := slowQueries(sessions)
	if slow.Status != driver.HealthFail || len(slow.Items) != 2 || slow.Items[0].PID != 1 || slow.Action != driver.HealthActionActivity {
		t.Errorf("slow %+v", slow)
	}
	if !strings.Contains(slow.Detail, "app_worker as app") || !strings.Contains(slow.Detail, "12 min") {
		t.Errorf("slow detail %q", slow.Detail)
	}
	if s := slowQueries(sessions[1:2]); s.Status != driver.HealthWarning {
		t.Errorf("2 min is a warning: %+v", s)
	}
	if s := slowQueries(nil); s.Status != driver.HealthPass {
		t.Errorf("none %+v", s)
	}
	idle := idleTransactions(sessions)
	if idle.Status != driver.HealthFail || len(idle.Items) != 1 || idle.Items[0].PID != 4 {
		t.Errorf("idle %+v", idle)
	}
	conn := connectionUse(sessions, 6)
	if conn.Status != driver.HealthWarning || conn.Detail != "5 of 6 in use" || conn.Items[0].Name != "web" || conn.Items[0].Detail != "2 sessions" {
		t.Errorf("connections %+v", conn)
	}
	if c := connectionUse(sessions, 100); c.Status != driver.HealthPass || c.Action != driver.HealthActionNone {
		t.Errorf("connections %+v", c)
	}
	if c := connectionUse(sessions, -1); c.Status != driver.HealthSkipped {
		t.Errorf("unknown limit %+v", c)
	}
}

func TestHealthIndexes(t *testing.T) {
	day := 24 * time.Hour.Milliseconds()
	rows := []indexStat{
		{schema: "public", name: "orders_note_idx", table: "orders", bytes: 150 << 20},
		{schema: "Shop", name: "Odd \"name\"", table: "items", bytes: 62 << 20},
		{schema: "public", name: "tiny_idx", table: "t", bytes: 16 << 10},
	}
	if u := unusedIndexes(rows, 2*day); u.Status != driver.HealthSkipped || !strings.Contains(u.Detail, "a week") {
		t.Errorf("too soon %+v", u)
	}
	u := unusedIndexes(rows, 41*day)
	if u.Status != driver.HealthWarning || len(u.Items) != 2 || u.Detail != "2 indexes, 212 MB, no scans in 41 days" {
		t.Errorf("unused %+v", u)
	}
	if !strings.Contains(u.SQL, `DROP INDEX CONCURRENTLY IF EXISTS "Shop"."Odd ""name""";`) || u.Action != driver.HealthActionSQL {
		t.Errorf("sql %s", u.SQL)
	}
	if u := unusedIndexes(rows[2:], 41*day); u.Status != driver.HealthPass || !strings.Contains(u.Detail, "1 smaller one is unused") {
		t.Errorf("small only %+v", u)
	}
	if u := unusedIndexes(rows, -1); !strings.Contains(u.Detail, "since the statistics began") {
		t.Errorf("unknown age %+v", u)
	}
	inv := invalidIndexes(rows[:1])
	if inv.Status != driver.HealthFail || !strings.Contains(inv.SQL, `REINDEX INDEX CONCURRENTLY "public"."orders_note_idx";`) {
		t.Errorf("invalid %+v", inv)
	}
	if inv := invalidIndexes(nil); inv.Status != driver.HealthPass || inv.Detail != "None found" {
		t.Errorf("no invalid %+v", inv)
	}
	m := missingIndexes([]seqScan{{schema: "public", name: "orders", scans: 1240, rows: 1240 * 52000, indexScans: 3, live: 52000}})
	if m.Status != driver.HealthWarning || m.Detail != "orders read whole 1,240 times, 52,000 rows each" || m.Action != driver.HealthActionTables {
		t.Errorf("missing %+v", m)
	}
}

func TestHealthTables(t *testing.T) {
	hour := time.Hour.Milliseconds()
	tables := []tableStat{
		{schema: "public", name: "order_items", live: 94000, dead: 6000, vacuumMs: 2 * hour},
		{schema: "public", name: "events", live: 40000, dead: 60000, vacuumMs: 72 * hour},
		{schema: "public", name: "tiny", live: 10, dead: 900, vacuumMs: -1},
	}
	b := deadRows(tables)
	if b.Status != driver.HealthFail || b.Detail != "Highest is events at 60% dead rows" || len(b.Items) != 1 || !strings.Contains(b.SQL, `VACUUM (ANALYZE) "public"."events";`) {
		t.Errorf("bloat %+v", b)
	}
	if b := deadRows(tables[:1]); b.Status != driver.HealthPass || b.Detail != "Highest is order_items at 6.0% dead rows" {
		t.Errorf("low bloat %+v", b)
	}
	v := vacuum(tables, true)
	if v.Status != driver.HealthWarning || len(v.Items) != 1 || v.Items[0].Name != "events" || !strings.Contains(v.Items[0].Detail, "vacuumed 3 days ago") {
		t.Errorf("vacuum %+v", v)
	}
	if v := vacuum(nil, false); v.Status != driver.HealthFail || v.Detail != "Autovacuum is off on this server" {
		t.Errorf("autovacuum off %+v", v)
	}
	if v := vacuum(tables[:1], true); v.Status != driver.HealthPass {
		t.Errorf("keeping up %+v", v)
	}
}

func TestHealthLimits(t *testing.T) {
	if w := wraparound(86_000_000, 1000); w.Status != driver.HealthPass || w.Detail != "4.0% of the limit used" {
		t.Errorf("wrap %+v", w)
	}
	if w := wraparound(1000, 0); w.Detail != "Under 0.01% of the limit used" {
		t.Errorf("wrap small %+v", w)
	}
	if w := wraparound(1_000_000_000, 0); w.Status != driver.HealthWarning || w.SQL == "" {
		t.Errorf("wrap warn %+v", w)
	}
	if w := wraparound(10, 1_600_000_000); w.Status != driver.HealthFail || !strings.Contains(w.Detail, "multixact") {
		t.Errorf("wrap mxid %+v", w)
	}
	seqs := []sequenceStat{
		{schema: "public", name: "orders_id_seq", last: 1_900_000_000, max: math.MaxInt64, column: "orders.id", colType: "integer"},
		{schema: "public", name: "big_seq", last: 5, max: math.MaxInt64, colType: "bigint"},
	}
	s := sequenceLimits(seqs)
	if s.Status != driver.HealthWarning || !strings.Contains(s.Detail, "orders_id_seq at 88% of its integer column") || len(s.Items) != 1 {
		t.Errorf("sequences %+v", s)
	}
	if s := sequenceLimits(nil); s.Status != driver.HealthPass {
		t.Errorf("no sequences %+v", s)
	}
	if r := replication(replicationState{replayMs: -1}); r.Status != driver.HealthSkipped {
		t.Errorf("no replicas %+v", r)
	}
	r := replication(replicationState{replicas: []replica{{name: "r1", lagMs: 400}, {name: "r2", lagMs: 6 * 60_000}}})
	if r.Status != driver.HealthFail || r.Detail != "At most 6 min behind on 2 replicas" {
		t.Errorf("lag %+v", r)
	}
	r = replication(replicationState{slots: []slot{{name: "old's", retained: 3 << 30}}})
	if r.Status != driver.HealthWarning || !strings.Contains(r.SQL, "pg_drop_replication_slot('old''s')") {
		t.Errorf("slot %+v", r)
	}
	if r := replication(replicationState{recovery: true, caughtUp: true}); r.Status != driver.HealthPass {
		t.Errorf("replica %+v", r)
	}
}

func TestHealthWords(t *testing.T) {
	for in, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 1234567: "1,234,567", -4500: "-4,500"} {
		if got := number(in); got != want {
			t.Errorf("number(%d) = %q", in, got)
		}
	}
	for in, want := range map[float64]string{0: "0%", 0.00001: "under 0.01%", 0.0042: "0.42%", 0.062: "6.2%", 0.992: "99%"} {
		if got := percent(in); got != want {
			t.Errorf("percent(%v) = %q", in, got)
		}
	}
	for in, want := range map[int64]string{400: "400 ms", 40_000: "40 s", 12 * 60_000: "12 min", 5 * 3600_000: "5 h", 41 * 86400_000: "41 days"} {
		if got := duration(in); got != want {
			t.Errorf("duration(%d) = %q", in, got)
		}
	}
	if byteSize(212<<20) != "212 MB" || byteSize(1600<<20) != "1.6 GB" || byteSize(512) != "512 B" {
		t.Error("byteSize")
	}
	if got := checkError(errors.New("ERROR: canceling statement due to lock timeout (SQLSTATE 55P03)")); got != "a table it reads is locked by another session" {
		t.Errorf("lock %q", got)
	}
}

// Health runs every check against a real server.
func TestHealthPostgres(t *testing.T) {
	ctx := context.Background()
	c := open(t)
	h, err := c.(driver.HealthConn).Health(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h.DatabaseBytes <= 0 || h.MaxConnections <= 0 || h.Connections < 0 || h.StatsSinceMs < 0 {
		t.Errorf("figures %+v", h)
	}
	if len(h.Checks) != 11 {
		t.Fatalf("%d checks", len(h.Checks))
	}
	for _, ch := range h.Checks {
		if ch.Name == "" || ch.Detail == "" || ch.About == "" || ch.Status == "" {
			t.Errorf("check %+v", ch)
		}
		if strings.HasPrefix(ch.Detail, "Could not run") {
			t.Errorf("%s did not run: %s", ch.Name, ch.Detail)
		}
	}
}
