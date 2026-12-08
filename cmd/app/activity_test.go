package main

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
)

func TestActivityLog(t *testing.T) {
	a := newActivityLog(4)
	var out strings.Builder
	log := slog.New(a.handler(slog.NewTextHandler(&out, nil)))
	log.Info("query ended", "query", "q1", "state", "done")
	log.With("session", "s1").WithGroup("db").Warn("slow", "ms", 1200)
	if !strings.Contains(out.String(), "query ended") {
		t.Error("lines no longer reach the wrapped handler")
	}
	got := a.since(0)
	if len(got) != 2 || got[0].Message != "query ended" || got[0].Level != "INFO" ||
		strings.Join(got[0].Attrs, " ") != "query=q1 state=done" || strings.Join(got[1].Attrs, " ") != "session=s1 db.ms=1200" || got[1].Level != "WARN" {
		t.Fatalf("kept %+v", got)
	}
	if next := a.since(got[1].Seq); len(next) != 0 {
		t.Errorf("since the last line: %+v", next)
	}
	for i := 0; i < 10; i++ {
		log.Info("x")
	}
	all := a.since(0)
	if len(all) > 5 || all[len(all)-1].Seq != 12 {
		t.Errorf("kept %d lines, last seq %d; want at most 5, last 12", len(all), all[len(all)-1].Seq)
	}
	log.Info("long", "v", strings.Repeat("é", 400))
	last := a.since(12)[0].Attrs[0]
	if !strings.HasSuffix(last, "…") || !strings.HasPrefix(last, "v=é") || strings.ContainsRune(last, '�') {
		t.Errorf("long value kept as %d bytes, %q…", len(last), last[:10])
	}
}

func TestLogServiceServerLog(t *testing.T) {
	mgr := core.NewManager(core.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	s := &LogService{mgr: mgr, activity: newActivityLog(10)}
	if _, err := s.ServerLog(context.Background(), "nope", driver.LogCursor{}); err == nil {
		t.Error("ServerLog on an unknown session succeeded")
	}
}
