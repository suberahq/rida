package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func TestWriteResult(t *testing.T) {
	s := func(v string) *string { return &v }
	cols := []driver.Column{{Name: "id", Type: "int8"}, {Name: "email", Type: "text"}, {Name: "paid", Type: "bool"}, {Name: "meta", Type: "jsonb"}, {Name: "id", Type: "numeric"}}
	rows := [][]*string{
		{s("1"), s("ann@x.io"), s("t"), s(`{"a":1}`), s("NaN")},
		{s("2"), nil, s("f"), nil, s("2.50")},
		{s("3"), s("a \"quoted\", comma"), nil, s("[1]"), s("-1e3")},
	}
	var reads int
	read := func(offset, limit int64) ([][]*string, error) {
		reads++
		return rows[offset:min(offset+limit, int64(len(rows)))], nil
	}
	dir := t.TempDir()

	n, err := writeResult(filepath.Join(dir, "r.csv"), cols, 3, read)
	if err != nil || n != 3 {
		t.Fatal(n, err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "r.csv"))
	want := "id,email,paid,meta,id\n1,ann@x.io,t,\"{\"\"a\"\":1}\",NaN\n2,,f,,2.50\n3,\"a \"\"quoted\"\", comma\",,[1],-1e3\n"
	if string(b) != want {
		t.Fatalf("csv\n%s", b)
	}

	if _, err := writeResult(filepath.Join(dir, "r.json"), cols, 3, read); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(dir, "r.json"))
	var got []map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	if len(got) != 3 || got[0]["id"] != 1.0 || got[0]["paid"] != true || got[0]["id_2"] != "NaN" || got[1]["email"] != nil || got[1]["id_2"] != 2.5 || got[2]["paid"] != nil {
		t.Fatalf("%v", got)
	}
	if m, ok := got[0]["meta"].(map[string]any); !ok || m["a"] != 1.0 {
		t.Fatalf("meta %v", got[0]["meta"])
	}

	// No rows is an empty array, and a header alone.
	if _, err := writeResult(filepath.Join(dir, "e.json"), cols, 0, read); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "e.json")); strings.TrimSpace(string(b)) != "[]" {
		t.Fatalf("%q", b)
	}
}

func TestExportName(t *testing.T) {
	at := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	for in, want := range map[string]string{"orders": "orders-2026-12-09", "Top customers / week": "Top-customers-week-2026-12-09", " ": "rida-result-2026-12-09", "../x": "x-2026-12-09"} {
		if got := exportName(in, at); got != want {
			t.Fatalf("%q: %q", in, got)
		}
	}
}
