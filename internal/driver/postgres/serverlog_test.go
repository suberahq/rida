package postgres

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func TestParseJSONLog(t *testing.T) {
	data := `{"timestamp":"2026-12-08 14:01:52.118 UTC","user":"app_worker","dbname":"shop","pid":8812,"error_severity":"ERROR","state_code":"40P01","message":"deadlock detected","detail":"Process 8812 waits for ShareLock on transaction 99412; blocked by process 8790.","statement":"UPDATE orders SET status = $1 WHERE id = $2","application_name":"worker"}
{"timestamp":"2026-12-08 14:01:53.000 UTC","pid":1,"error_severity":"LOG","message":"checkpoint starting: time"}
not json
{"timestamp":"2026-12-08 14:01:54.000 UTC","pid":2,"error_sev`
	lines, used := parseJSONLog([]byte(data))
	if len(lines) != 3 || used != strings.LastIndex(data, "\n")+1 {
		t.Fatalf("got %d lines, used %d of %d bytes", len(lines), used, len(data))
	}
	d := lines[0]
	if d.Level != "ERROR" || d.PID != 8812 || d.User != "app_worker" || d.Database != "shop" || d.SQLState != "40P01" ||
		d.Message != "deadlock detected" || !strings.Contains(d.Detail, "8790") || d.Statement != "UPDATE orders SET status = $1 WHERE id = $2" ||
		d.Application != "worker" || d.Time != "2026-12-08 14:01:52.118 UTC" {
		t.Errorf("deadlock line = %+v", d)
	}
	if lines[2].Message != "not json" || lines[2].Level != "" {
		t.Errorf("unparsed line = %+v", lines[2])
	}
}

func TestParseCSVLog(t *testing.T) {
	rec := func(sev, msg, stmt string) string {
		f := make([]string, 26)
		f[0], f[1], f[2], f[3] = "2026-12-08 14:01:52.118 UTC", "app", "shop", "8812"
		f[11], f[12], f[13], f[19], f[22] = sev, "42P01", msg, stmt, "psql"
		for i, v := range f {
			if v != "" {
				f[i] = `"` + strings.ReplaceAll(v, `"`, `""`) + `"`
			}
		}
		return strings.Join(f, ",") + "\n"
	}
	full := rec("ERROR", `relation "nope" does not exist`, "SELECT *\nFROM nope") + rec("LOG", "ok", "")
	cut := rec("LOG", "spans\nlines and is cut", "")
	cut = cut[:strings.Index(cut, "\n")+1] // ends mid-record, after a newline inside quotes
	lines, used := parseCSVLog([]byte(full + cut))
	if len(lines) != 2 || used != len(full) {
		t.Fatalf("got %d lines, used %d, want 2 and %d", len(lines), used, len(full))
	}
	e := lines[0]
	if e.Level != "ERROR" || e.PID != 8812 || e.Message != `relation "nope" does not exist` || e.Statement != "SELECT *\nFROM nope" || e.Application != "psql" || e.SQLState != "42P01" {
		t.Errorf("csv line = %+v", e)
	}
}

func TestParseTextLog(t *testing.T) {
	data := "2026-12-08 14:01:52.118 UTC [8812] ERROR:  deadlock detected\n" +
		"2026-12-08 14:01:52.118 UTC [8812] DETAIL:  Process 8812 waits for ShareLock on transaction 99412; blocked by process 8790.\n" +
		"\tProcess 8790 waits for ShareLock on transaction 99411.\n" +
		"2026-12-08 14:01:52.118 UTC [8812] HINT:  See server log for query details.\n" +
		"2026-12-08 14:01:52.118 UTC [8812] STATEMENT:  UPDATE orders\n" +
		"\tSET status = 'x'\n" +
		"2026-12-08 14:01:53 UTC [1] LOG:  checkpoint starting: time\n" +
		"some line without a prefix\n" +
		"2026-12-08 14:01:54 UTC [2] WARNING:  cut"
	lines, used := parseTextLog([]byte(data))
	if len(lines) != 3 || used != strings.LastIndex(data, "\n")+1 {
		t.Fatalf("got %d lines %+v, used %d", len(lines), lines, used)
	}
	d := lines[0]
	if d.Level != "ERROR" || d.PID != 8812 || d.Time != "2026-12-08 14:01:52.118 UTC" || d.Message != "deadlock detected" ||
		d.Detail != "Process 8812 waits for ShareLock on transaction 99412; blocked by process 8790.\nProcess 8790 waits for ShareLock on transaction 99411." ||
		d.Hint != "See server log for query details." || d.Statement != "UPDATE orders\nSET status = 'x'" {
		t.Errorf("deadlock = %+v", d)
	}
	if lines[1].Level != "LOG" || lines[1].PID != 1 || lines[2].Message != "some line without a prefix" {
		t.Errorf("others = %+v", lines[1:])
	}
}

// TestServerLog reads the compose database's log, which docker-compose.yml
// writes as JSON, and finds an error this test causes.
func TestServerLog(t *testing.T) {
	if os.Getenv("RIDA_TEST_PG") != "1" {
		t.Skip("set RIDA_TEST_PG=1 to test against PostgreSQL")
	}
	ctx := context.Background()
	c := open(t)
	first, err := c.ServerLog(ctx, driver.LogCursor{}, 1<<20)
	if errors.Is(err, driver.ErrNoServerLog) {
		t.Skip("the server keeps no log file; recreate it with docker compose up -d")
	}
	if err != nil {
		t.Fatal(err)
	}
	if first.Format != "json" || first.Next.File == "" || first.Rotated {
		t.Fatalf("first read = format %q, next %+v, rotated %v", first.Format, first.Next, first.Rotated)
	}

	marker := fmt.Sprintf("rida_log_test_%d", time.Now().UnixNano())
	rows, err := c.Query(ctx, "SELECT * FROM "+marker)
	if err == nil {
		for rows.Next() {
		}
		err = rows.Err()
		rows.Close()
	}
	if err == nil {
		t.Fatal("selecting from a missing table succeeded")
	}
	// The logging collector writes asynchronously.
	var found *driver.LogLine
	cur := first.Next
	for deadline := time.Now().Add(5 * time.Second); found == nil && time.Now().Before(deadline); {
		next, err := c.ServerLog(ctx, cur, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		for i := range next.Lines {
			if strings.Contains(next.Lines[i].Message, marker) {
				found = &next.Lines[i]
			}
		}
		cur = next.Next
		time.Sleep(100 * time.Millisecond)
	}
	if found == nil {
		t.Fatal("the error never reached the log")
	}
	if found.Level != "ERROR" || found.SQLState != "42P01" || found.PID != int64(c.ProcessID()) || found.Statement != "SELECT * FROM "+marker {
		t.Errorf("logged = %+v", found)
	}
	// Reading again from the end gives nothing new.
	again, err := c.ServerLog(ctx, cur, 1<<20)
	if err != nil || again.Next != cur {
		t.Errorf("read at the end = %+v, %v", again, err)
	}
}
