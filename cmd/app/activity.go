package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
)

// ActivityEntry is one line of Rida's own log. Like every log line, it
// holds IDs, states and timings, never SQL, values or passwords.
type ActivityEntry struct {
	Seq     int64     `json:"seq"`
	Time    time.Time `json:"time"`
	Level   string    `json:"level"`
	Message string    `json:"message"`
	// Attrs are the line's key=value pairs, in order.
	Attrs []string `json:"attrs"`
}

// activityLog keeps the latest lines of Rida's log in memory, for the log
// viewer, as a slog handler in front of another.
type activityLog struct {
	mu    sync.Mutex
	lines []ActivityEntry
	max   int
	seq   int64
}

func newActivityLog(max int) *activityLog { return &activityLog{max: max} }

// since returns the lines after seq, oldest first.
func (a *activityLog) since(seq int64) []ActivityEntry {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []ActivityEntry{}
	for _, e := range a.lines {
		if e.Seq > seq {
			out = append(out, e)
		}
	}
	return out
}

func (a *activityLog) add(r slog.Record, attrs []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seq++
	a.lines = append(a.lines, ActivityEntry{Seq: a.seq, Time: r.Time.UTC(), Level: r.Level.String(), Message: r.Message, Attrs: attrs})
	if len(a.lines) > a.max+a.max/4 {
		a.lines = append([]ActivityEntry(nil), a.lines[len(a.lines)-a.max:]...)
	}
}

// handler wraps next so every record it handles is also kept.
func (a *activityLog) handler(next slog.Handler) slog.Handler {
	return &teeHandler{log: a, next: next}
}

type teeHandler struct {
	log    *activityLog
	next   slog.Handler
	attrs  []string
	prefix string
}

func (h *teeHandler) Enabled(ctx context.Context, l slog.Level) bool { return h.next.Enabled(ctx, l) }

func (h *teeHandler) Handle(ctx context.Context, r slog.Record) error {
	attrs := append([]string(nil), h.attrs...)
	r.Attrs(func(a slog.Attr) bool {
		attrs = append(attrs, h.prefix+a.Key+"="+trimAttr(a.Value.String()))
		return true
	})
	h.log.add(r, attrs)
	return h.next.Handle(ctx, r)
}

func (h *teeHandler) WithAttrs(as []slog.Attr) slog.Handler {
	c := *h
	c.attrs = append([]string(nil), h.attrs...)
	for _, a := range as {
		c.attrs = append(c.attrs, h.prefix+a.Key+"="+trimAttr(a.Value.String()))
	}
	c.next = h.next.WithAttrs(as)
	return &c
}

func (h *teeHandler) WithGroup(name string) slog.Handler {
	c := *h
	c.prefix = h.prefix + name + "."
	c.next = h.next.WithGroup(name)
	return &c
}

// LogService serves the log viewer: the server's log, read over a
// session, and Rida's own activity.
type LogService struct {
	mgr      *core.Manager
	activity *activityLog
}

// ServerLogResult is a read of the server log, or why there is none.
type ServerLogResult struct {
	Chunk driver.LogChunk `json:"chunk"`
	// Unavailable is "no-file" when the server keeps no log file, or
	// "no-access" when the user may not read it; Reason says more.
	Unavailable string `json:"unavailable"`
	Reason      string `json:"reason"`
}

// ServerLog reads the server's log from cur. A log that cannot be read is
// a result, not an error, so the viewer can say why.
func (s *LogService) ServerLog(ctx context.Context, sessionID string, cur driver.LogCursor) (ServerLogResult, error) {
	chunk, err := s.mgr.ServerLog(ctx, sessionID, cur)
	switch {
	case errors.Is(err, driver.ErrNoServerLog):
		return ServerLogResult{Unavailable: "no-file", Reason: err.Error()}, nil
	case errors.Is(err, driver.ErrLogAccess):
		return ServerLogResult{Unavailable: "no-access", Reason: err.Error()}, nil
	case errors.Is(err, errors.ErrUnsupported):
		return ServerLogResult{Unavailable: "unsupported", Reason: "this database has no server log to read"}, nil
	case err != nil:
		return ServerLogResult{}, err
	}
	if chunk.Lines == nil {
		chunk.Lines = []driver.LogLine{}
	}
	return ServerLogResult{Chunk: chunk}, nil
}

// Activity returns Rida's log lines after seq, oldest first.
func (s *LogService) Activity(seq int64) []ActivityEntry {
	return s.activity.since(seq)
}

// trimAttr keeps long attribute values readable in the viewer.
func trimAttr(s string) string {
	if len(s) > 500 {
		return strings.ToValidUTF8(s[:500], "") + "…"
	}
	return s
}
