// Package healthkit holds what engines' health checks share: the checks
// on sessions, which read the same on any server, the check on unused
// indexes, and the words checks are written in. Each engine reads its own
// statistics and decides what to check; the marks are the same everywhere.
package healthkit

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// Marks the checks use. They are fixed, so the same database gets the
// same result each time.
const (
	SlowQueryWarn  = time.Minute
	SlowQueryFail  = 5 * time.Minute
	IdleXactWarn   = 5 * time.Minute
	IdleXactFail   = 30 * time.Minute
	LongXact       = 5 * time.Minute
	UnusedMinStats = 7 * 24 * time.Hour
	UnusedMinBytes = 1 << 20
	ConnWarn       = 0.75
	ConnFail       = 0.90
	LimitWarn      = 0.75
	LimitFail      = 0.90
	MaxItems       = 50
)

// About says what each shared check looks at.
const (
	AboutSlow        = "Statements running for more than a minute. They hold their locks, and others may wait for them."
	AboutIdle        = "Sessions that began a transaction and then stopped sending statements. They hold their locks until they commit or roll back."
	AboutUnused      = "Indexes no statement has used since the statistics began, leaving out primary keys and unique indexes. Each one slows writes and takes space."
	AboutConnections = "Client sessions open on the server, against the number it allows."
)

// New is a report with every figure unknown.
func New(engine string) driver.Health {
	return driver.Health{Engine: engine, DatabaseBytes: -1, Connections: -1, MaxConnections: -1, CacheHit: -1,
		OldestXactMs: -1, StatsSinceMs: -1, Checks: []driver.HealthCheck{}, Largest: []driver.LargeTable{}}
}

// Check is a check that passed, until its findings say otherwise.
func Check(id, name, about string) driver.HealthCheck {
	return driver.HealthCheck{ID: id, Name: name, About: about, Status: driver.HealthPass, Items: []driver.HealthItem{}}
}

// Skipped is a check that could not run, with why in words.
func Skipped(id, name, about, why string) driver.HealthCheck {
	ch := Check(id, name, about)
	ch.Status, ch.Detail = driver.HealthSkipped, why
	return ch
}

// Session is a client's session, as the session checks read it.
// Durations are in milliseconds, -1 when unknown.
type Session struct {
	PID       int32
	User, App string
	// State is "active", "idle", or "idle in transaction".
	State                    string
	QueryMs, StateMs, XactMs int64
}

// Name is how a check names a session: its program as its user.
func (s Session) Name() string {
	var parts []string
	if s.App != "" {
		parts = append(parts, s.App)
	}
	if s.User != "" {
		parts = append(parts, s.User)
	}
	if len(parts) == 0 {
		return "session " + strconv.Itoa(int(s.PID))
	}
	return strings.Join(parts, " as ")
}

// Sessions are the client sessions of an activity listing, as the
// session checks read them.
func Sessions(a driver.Activity) []Session {
	out := []Session{}
	for _, s := range a.Sessions {
		if s.ClientSession {
			out = append(out, Session{PID: s.PID, User: s.User, App: s.Application, State: s.State,
				QueryMs: s.QueryMs, StateMs: s.StateMs, XactMs: s.XactMs})
		}
	}
	return out
}

// Figures sets the report's figures on transactions from its sessions.
func Figures(h *driver.Health, sessions []Session) {
	h.Connections = len(sessions)
	for _, s := range sessions {
		if s.XactMs > h.OldestXactMs {
			h.OldestXactMs = s.XactMs
		}
		if s.XactMs >= LongXact.Milliseconds() {
			h.LongXacts++
		}
	}
}

// SlowQueries finds statements that have run for over a minute.
// actionLabel says what the activity monitor can do about them.
func SlowQueries(sessions []Session, actionLabel string) driver.HealthCheck {
	ch := Check("slow-queries", "Long-running queries", AboutSlow)
	var slow []Session
	for _, s := range sessions {
		if s.State == "active" && s.QueryMs >= SlowQueryWarn.Milliseconds() {
			slow = append(slow, s)
		}
	}
	sort.Slice(slow, func(i, j int) bool { return slow[i].QueryMs > slow[j].QueryMs })
	if len(slow) == 0 {
		ch.Detail = "No statement has run for more than a minute"
		return ch
	}
	ch.Status = driver.HealthWarning
	if slow[0].QueryMs >= SlowQueryFail.Milliseconds() {
		ch.Status = driver.HealthFail
	}
	ch.Detail = fmt.Sprintf("%s from %s has run for %s", Many(len(slow), "query", "queries"), slow[0].Name(), Duration(slow[0].QueryMs))
	if len(slow) > 1 {
		ch.Detail = fmt.Sprintf("%s; the longest, from %s, for %s", Many(len(slow), "query has", "queries have")+" run for over a minute",
			slow[0].Name(), Duration(slow[0].QueryMs))
	}
	for _, s := range Limit(slow) {
		ch.Items = append(ch.Items, driver.HealthItem{PID: s.PID, Name: s.Name(), Bytes: -1, Detail: "running for " + Duration(s.QueryMs)})
	}
	ch.Action, ch.ActionLabel = driver.HealthActionActivity, actionLabel
	return ch
}

// IdleTransactions finds sessions idle in a transaction for over five
// minutes.
func IdleTransactions(sessions []Session) driver.HealthCheck {
	ch := Check("idle-transactions", "Idle transactions", AboutIdle)
	var idle []Session
	for _, s := range sessions {
		if strings.HasPrefix(s.State, "idle in transaction") && s.StateMs >= IdleXactWarn.Milliseconds() {
			idle = append(idle, s)
		}
	}
	sort.Slice(idle, func(i, j int) bool { return idle[i].StateMs > idle[j].StateMs })
	if len(idle) == 0 {
		ch.Detail = "No transaction has waited idle for more than 5 min"
		return ch
	}
	ch.Status = driver.HealthWarning
	if idle[0].StateMs >= IdleXactFail.Milliseconds() {
		ch.Status = driver.HealthFail
	}
	ch.Detail = fmt.Sprintf("%s idle in a transaction; the longest, %s, for %s",
		Many(len(idle), "session", "sessions"), idle[0].Name(), Duration(idle[0].StateMs))
	for _, s := range Limit(idle) {
		detail := "idle for " + Duration(s.StateMs)
		if s.XactMs >= 0 {
			detail += ", transaction open " + Duration(s.XactMs)
		}
		ch.Items = append(ch.Items, driver.HealthItem{PID: s.PID, Name: s.Name(), Bytes: -1, Detail: detail})
	}
	ch.Action, ch.ActionLabel = driver.HealthActionActivity, "View and end"
	return ch
}

// ConnectionUse weighs the sessions open against the server's limit, and
// lists them by program.
func ConnectionUse(sessions []Session, max int) driver.HealthCheck {
	return ConnectionCount(sessions, len(sessions), max)
}

// ConnectionCount is ConnectionUse for a server that counts its
// connections, n, beyond the sessions the login may list.
func ConnectionCount(sessions []Session, n, max int) driver.HealthCheck {
	ch := Check("connections", "Connection usage", AboutConnections)
	if max <= 0 {
		ch.Status, ch.Detail = driver.HealthSkipped, fmt.Sprintf("%s open; the server's limit is unknown", Many(n, "session", "sessions"))
		return ch
	}
	share := float64(n) / float64(max)
	ch.Detail = fmt.Sprintf("%d of %d in use", n, max)
	switch {
	case share >= ConnFail:
		ch.Status = driver.HealthFail
	case share >= ConnWarn:
		ch.Status = driver.HealthWarning
	}
	byApp := map[string]int{}
	for _, s := range sessions {
		name := s.App
		if name == "" {
			name = "no application name"
		}
		byApp[name]++
	}
	apps := make([]string, 0, len(byApp))
	for a := range byApp {
		apps = append(apps, a)
	}
	sort.Slice(apps, func(i, j int) bool {
		if byApp[apps[i]] != byApp[apps[j]] {
			return byApp[apps[i]] > byApp[apps[j]]
		}
		return apps[i] < apps[j]
	})
	for _, a := range Limit(apps) {
		ch.Items = append(ch.Items, driver.HealthItem{Name: a, Bytes: -1, Detail: Many(byApp[a], "session", "sessions")})
	}
	if ch.Status != driver.HealthPass {
		ch.Action, ch.ActionLabel = driver.HealthActionActivity, "View sessions"
	}
	return ch
}

// Index is an index, with its size, -1 when unknown. An index of unknown
// size is listed as unused whatever its size.
type Index struct {
	Schema, Name, Table string
	Bytes               int64
}

// UnusedIndexes weighs indexes no statement has used. statsMs is how long
// the statistics have been gathered; drop writes the statement that drops
// one, and note opens the script.
func UnusedIndexes(rows []Index, statsMs int64, note string, drop func(Index) string) driver.HealthCheck {
	ch := Check("unused-indexes", "Unused indexes", AboutUnused)
	since := "since the statistics began"
	if statsMs >= 0 {
		since = "in " + Duration(statsMs)
	}
	if statsMs >= 0 && statsMs < UnusedMinStats.Milliseconds() {
		ch.Status = driver.HealthSkipped
		ch.Detail = fmt.Sprintf("The statistics are %s old; a week is needed to tell", Duration(statsMs))
		return ch
	}
	var big []Index
	var small int
	var total int64
	for _, r := range rows {
		if r.Bytes >= UnusedMinBytes || r.Bytes < 0 {
			big = append(big, r)
			total += max(r.Bytes, 0)
		} else {
			small++
		}
	}
	sort.SliceStable(big, func(i, j int) bool { return big[i].Bytes > big[j].Bytes })
	if len(big) == 0 {
		ch.Detail = "Every index over 1 MB has been used"
		if small > 0 {
			ch.Detail += fmt.Sprintf("; %s unused", Many(small, "smaller one is", "smaller ones are"))
		}
		return ch
	}
	ch.Status = driver.HealthWarning
	size := func(n int64) string {
		if n < 0 {
			return "size unknown"
		}
		return ByteSize(n)
	}
	if total == 0 {
		total = -1
	}
	ch.Detail = fmt.Sprintf("%s, %s, no scans %s", Many(len(big), "index", "indexes"), size(total), since)
	var sql strings.Builder
	fmt.Fprintf(&sql, "-- %s with no scans %s, %s in all.\n", Many(len(big), "index", "indexes"), since, size(total))
	sql.WriteString("-- Check that no replica or monthly job uses them before dropping.\n")
	if note != "" {
		fmt.Fprintf(&sql, "-- %s\n", note)
	}
	for _, r := range Limit(big) {
		ch.Items = append(ch.Items, driver.HealthItem{Schema: r.Schema, Name: r.Name, Table: r.Table, Bytes: r.Bytes,
			Detail: "on " + r.Table + ", " + size(r.Bytes)})
		fmt.Fprintf(&sql, "%s -- %s\n", drop(r), size(r.Bytes))
	}
	ch.Action, ch.ActionLabel, ch.SQL = driver.HealthActionSQL, "Review", sql.String()
	return ch
}

// Counter is a value counting up toward the most it may hold, such as
// an identity or auto-increment column.
type Counter struct {
	Schema, Table, Column, Type string
	Value, Max                  float64
}

// Share is how much of its range the counter has used.
func (c Counter) Share() float64 {
	if c.Max <= 0 {
		return 0
	}
	return c.Value / c.Max
}

// CounterLimits finds counters past three quarters of their type's range.
func CounterLimits(id, name, about string, rows []Counter, fix func(Counter) string) driver.HealthCheck {
	ch := Check(id, name, about)
	var near []Counter
	for _, r := range rows {
		if r.Share() >= LimitWarn {
			near = append(near, r)
		}
	}
	sort.Slice(near, func(i, j int) bool { return near[i].Share() > near[j].Share() })
	if len(near) == 0 {
		ch.Detail = fmt.Sprintf("%s checked; none past %s of its range", Many(len(rows), "column", "columns"), Percent(LimitWarn))
		return ch
	}
	ch.Status = driver.HealthWarning
	if near[0].Share() >= LimitFail {
		ch.Status = driver.HealthFail
	}
	top := near[0]
	ch.Detail = fmt.Sprintf("%s.%s has used %s of its %s range", top.Table, top.Column, Percent(top.Share()), top.Type)
	if len(near) > 1 {
		ch.Detail = fmt.Sprintf("%s past %s of their range; the most, %s.%s, at %s",
			Many(len(near), "column", "columns"), Percent(LimitWarn), top.Table, top.Column, Percent(top.Share()))
	}
	var sql strings.Builder
	sql.WriteString("-- Widening the column rewrites the table and blocks writes while it runs.\n")
	for _, r := range Limit(near) {
		ch.Items = append(ch.Items, driver.HealthItem{Schema: r.Schema, Name: r.Table, Bytes: -1,
			Detail: fmt.Sprintf("%s %s at %s of %s, %s used", r.Column, r.Type, Number(int64(r.Value)), Number(int64(r.Max)), Percent(r.Share()))})
		fmt.Fprintln(&sql, fix(r))
	}
	ch.Action, ch.ActionLabel, ch.SQL = driver.HealthActionSQL, "Review", sql.String()
	return ch
}

// Limit keeps the first MaxItems of a check's findings.
func Limit[T any](s []T) []T {
	if len(s) > MaxItems {
		return s[:MaxItems]
	}
	return s
}

// Many writes a count with its noun: "1 index", "3 indexes".
func Many(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return Number(int64(n)) + " " + many
}

// Number writes n with thousands separated by commas.
func Number(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// Percent writes a share, with a decimal only when it is small.
func Percent(f float64) string {
	p := f * 100
	switch {
	case p == 0:
		return "0%"
	case p < 0.01:
		return "under 0.01%"
	case p < 1:
		return strconv.FormatFloat(p, 'f', 2, 64) + "%"
	case p < 10:
		return strconv.FormatFloat(p, 'f', 1, 64) + "%"
	}
	return strconv.FormatFloat(math.Floor(p), 'f', 0, 64) + "%"
}

// Duration writes milliseconds in the largest unit that fits.
func Duration(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	switch {
	case d < time.Second:
		return strconv.FormatInt(ms, 10) + " ms"
	case d < time.Minute:
		return strconv.FormatFloat(d.Seconds(), 'f', 0, 64) + " s"
	case d < time.Hour:
		return strconv.Itoa(int(d.Minutes())) + " min"
	case d < 48*time.Hour:
		return strconv.Itoa(int(d.Hours())) + " h"
	}
	return strconv.Itoa(int(d.Hours()/24)) + " days"
}

// ByteSize writes a size in bytes in the largest unit that fits.
func ByteSize(n int64) string {
	const unit = 1024
	if n < unit {
		return strconv.FormatInt(n, 10) + " B"
	}
	units := []string{"kB", "MB", "GB", "TB", "PB"}
	f := float64(n) / unit
	i := 0
	for f >= unit && i < len(units)-1 {
		f /= unit
		i++
	}
	if f < 10 {
		return strconv.FormatFloat(f, 'f', 1, 64) + " " + units[i]
	}
	return strconv.FormatFloat(f, 'f', 0, 64) + " " + units[i]
}
