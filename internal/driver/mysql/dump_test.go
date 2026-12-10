package mysql

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/suberahq/rida/internal/driver"
)

var (
	_ driver.DumpConn      = (*mysqlConn)(nil)
	_ driver.DatabaseMaker = (*mysqlConn)(nil)
)

func statements(t *testing.T, src string) []string {
	t.Helper()
	sc := newScript(strings.NewReader(src))
	var out []string
	for {
		st, err := sc.next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, st)
	}
}

func TestScript(t *testing.T) {
	got := statements(t, `-- a comment; with a semicolon
/*!40101 SET NAMES utf8mb4 */;
INSERT INTO t VALUES ('a;b', 'it\'s', "x;y", `+"`c;d`"+`); # trailing; comment
/* plain; comment */ SELECT 1;
DELIMITER ;;
CREATE PROCEDURE p() BEGIN SELECT 1; SELECT 'two
lines;'; END;;
DELIMITER ;
SELECT 2 -- end
;`)
	want := []string{
		"/*!40101 SET NAMES utf8mb4 */",
		"INSERT INTO t VALUES ('a;b', 'it\\'s', \"x;y\", `c;d`)",
		"SELECT 1",
		"CREATE PROCEDURE p() BEGIN SELECT 1; SELECT 'two\nlines;'; END",
		"SELECT 2",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d statements: %q", len(got), got)
	}
	for i := range want {
		if strings.TrimSpace(got[i]) != want[i] {
			t.Errorf("statement %d = %q, want %q", i, got[i], want[i])
		}
	}
	if _, err := newScript(strings.NewReader("SELECT 'open")).next(); err != errScriptOpen {
		t.Errorf("an open quote: %v", err)
	}
}

func TestReadDumpRefusesSwitches(t *testing.T) {
	c := &mysqlConn{}
	sum, err := c.ReadDump(context.Background(), strings.NewReader("CREATE DATABASE x;\nUSE x;\nCREATE TABLE a (id int);\n-- Dump completed on 2026-01-01\n"))
	if err != nil {
		t.Fatal(err)
	}
	if sum.Problem == "" || !sum.Complete || len(sum.Tables) != 1 {
		t.Errorf("summary %+v", sum)
	}
	if n := tuples("INSERT INTO t VALUES (1,'a)'),(2,'(b'),\n(3,NULL)"); n != 3 {
		t.Errorf("tuples = %d", n)
	}
	if !excluded("audit_tmp_1", []string{" sessions", "audit_tmp_*"}) || excluded("audit", []string{"audit_tmp_*"}) {
		t.Error("excluded")
	}
}

// TestDumpAndLoad dumps a database with awkward values and objects, and
// loads it into a new database, which must then hold the same.
func TestDumpAndLoad(t *testing.T) {
	c, db := shop(t)
	ctx := context.Background()
	for _, q := range []string{
		`CREATE TABLE odd (
			id INT PRIMARY KEY,
			txt TEXT,
			bin VARBINARY(16),
			flags BIT(4),
			at TIMESTAMP NULL,
			doc JSON,
			twice INT AS (id * 2) VIRTUAL)`,
		"INSERT INTO odd (id, txt, bin, flags, at, doc) VALUES " +
			"(1, 'it''s a \\\\ back\\nslash; and\\0nul \\Z 😀', X'00FF0A27', b'1010', '2026-12-10 10:00:00', '{\"a\": [1, \"x;y\"]}'), " +
			"(2, NULL, '', b'0', NULL, NULL), (3, '', NULL, NULL, '1999-01-01 00:00:01', 'null')",
		`CREATE VIEW v_ids AS SELECT id FROM odd`,
		`CREATE VIEW v_more AS SELECT id FROM v_ids WHERE id > 1`,
		`CREATE TRIGGER odd_txt BEFORE INSERT ON odd FOR EACH ROW SET NEW.txt = IFNULL(NEW.txt, 'none')`,
		"CREATE PROCEDURE count_odd() BEGIN SELECT COUNT(*) FROM odd; SELECT 'a;\nb'; END",
		`CREATE FUNCTION times_two(x INT) RETURNS INT DETERMINISTIC NO SQL RETURN x * 2`,
	} {
		if err := c.exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	var buf bytes.Buffer
	var seen []string
	if err := c.Dump(ctx, &buf, driver.DumpOptions{Data: true, ExcludeData: []string{"customer*"}}, func(p driver.DumpProgress) {
		if !slices.Contains(seen, p.Table) {
			seen = append(seen, p.Table)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "DEFINER=") {
		t.Error("the dump names a DEFINER")
	}
	if len(seen) < 3 {
		t.Errorf("progress tables %v", seen)
	}
	sum, err := c.ReadDump(ctx, bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if !sum.Complete || sum.Problem != "" || sum.From == "" || sum.Counts["VIEW"] < 3 || sum.Counts["TRIGGER"] < 1 ||
		sum.Counts["PROCEDURE"] < 2 || sum.Counts["FUNCTION"] < 2 {
		t.Errorf("summary %+v", sum)
	}
	for _, tb := range sum.Tables {
		if tb.Name == "odd" && tb.Rows != 3 {
			t.Errorf("odd rows %d", tb.Rows)
		}
		if tb.Name == "customers" && tb.Rows != 0 {
			t.Errorf("customers' rows were left in: %d", tb.Rows)
		}
	}
	// A dump cut short is not whole.
	if cut, _ := c.ReadDump(ctx, bytes.NewReader(buf.Bytes()[:buf.Len()/2])); cut.Complete {
		t.Error("half a dump is complete")
	}

	target := db + "_restored"
	if err := c.CreateDatabase(ctx, target); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.DropDatabase(context.Background(), target) })
	if dbs, _ := c.Databases(ctx); !slices.Contains(dbs, target) {
		t.Fatalf("databases %v", dbs)
	}
	cfg := testConfig(t)
	cfg.Database = target
	rc, err := mysqlDriver{}.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close(ctx)
	r := rc.(*mysqlConn)
	var last driver.LoadProgress
	if err := r.Load(ctx, bytes.NewReader(buf.Bytes()), func(p driver.LoadProgress) { last = p }); err != nil {
		t.Fatal(err)
	}
	if last.Statements != sum.Statements {
		t.Errorf("ran %d of %d statements", last.Statements, sum.Statements)
	}
	read := func(conn *mysqlConn, q string) string {
		rows, err := conn.queryRows(ctx, q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		defer rows.Close()
		cols, _ := rows.Columns()
		var out strings.Builder
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		for rows.Next() {
			_ = rows.Scan(ptrs...)
			for _, v := range vals {
				fmt.Fprintf(&out, "%q|", v)
			}
			out.WriteString("\n")
		}
		return out.String()
	}
	for _, q := range []string{
		"SELECT id, txt, HEX(bin), flags+0, at, doc, twice FROM odd ORDER BY id",
		"SELECT * FROM orders ORDER BY id",
		"SELECT * FROM v_more ORDER BY id",
		"SELECT times_two(21)",
	} {
		if a, b := read(c, q), read(r, q); a != b {
			t.Errorf("%s:\n before %s\n after  %s", q, a, b)
		}
	}
	if n := read(r, "SELECT COUNT(*) FROM customers"); n != "\"0\"|\n" && n != "'\\x00'|\n" && !strings.Contains(n, "0") {
		t.Errorf("customers' rows were restored: %s", n)
	}
	if got := read(r, "SELECT TRIGGER_NAME FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA = DATABASE()"); !strings.Contains(got, "odd_txt") {
		t.Errorf("trigger not restored: %s", got)
	}
	if err := r.exec(ctx, "CALL count_odd()"); err != nil && !strings.Contains(err.Error(), "result") {
		t.Errorf("procedure: %v", err)
	}

	// Stopped part way, a load says so.
	stop, cancel := context.WithCancel(ctx)
	cancel()
	if err := r.Load(stop, bytes.NewReader(buf.Bytes()), func(driver.LoadProgress) {}); err == nil {
		t.Error("a stopped load succeeded")
	}
}
