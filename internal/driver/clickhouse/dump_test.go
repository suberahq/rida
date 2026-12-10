package clickhouse

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/suberahq/rida/internal/driver"
)

var (
	_ driver.DumpConn      = (*chConn)(nil)
	_ driver.DatabaseMaker = (*chConn)(nil)
)

func TestUnqualify(t *testing.T) {
	def := "CREATE MATERIALIZED VIEW shop.mv TO shop.agg\n(\n    `id` UInt32\n)\nAS SELECT id, 'shop.x' FROM `shop`.t JOIN shopping.t2 USING id"
	want := "CREATE MATERIALIZED VIEW mv TO agg\n(\n    `id` UInt32\n)\nAS SELECT id, 'shop.x' FROM t JOIN shopping.t2 USING id"
	if got := unqualify(def, "shop"); got != want {
		t.Errorf("got\n%s", got)
	}
	if got := unqualify("CREATE VIEW `my-db`.v AS SELECT 1 FROM `my-db`.`t`", "my-db"); got != "CREATE VIEW v AS SELECT 1 FROM `t`" {
		t.Errorf("got %s", got)
	}
}

func TestStatementOf(t *testing.T) {
	for st, want := range map[string]string{
		"CREATE TABLE `a b` (x UInt8) ENGINE = Memory":   "CREATE TABLE a b",
		"DROP TABLE IF EXISTS t":                         "DROP  t",
		"INSERT INTO `t` (`x`) VALUES (1)":               "INSERT  t",
		"CREATE MATERIALIZED VIEW mv TO agg AS SELECT 1": "CREATE MATERIALIZED VIEW mv",
		"DROP DICTIONARY IF EXISTS d":                    "DROP  d",
		"SET session_timezone = 'UTC'":                   "SET  ",
	} {
		verb, kind, name, why := statementOf(st)
		if got := verb + " " + kind + " " + name; got != want || why != "" {
			t.Errorf("%s: %q %s", st, got, why)
		}
	}
	for _, st := range []string{"DROP DATABASE x", "INSERT INTO other.t VALUES (1)", "CREATE TABLE other.t (x UInt8) ENGINE = Memory",
		"USE other", "SYSTEM SHUTDOWN", "SET readonly = 0", "ALTER TABLE t DELETE WHERE 1", "TRUNCATE TABLE t"} {
		if _, _, _, why := statementOf(st); why == "" {
			t.Errorf("%s was allowed", st)
		}
	}
}

func TestDumpAndLoad(t *testing.T) {
	src, db := shop(t)
	ctx := context.Background()
	for _, q := range []string{
		`CREATE TABLE odd (id UInt32, s String, at DateTime, at64 DateTime64(3, 'Asia/Dhaka'), f Float64, n Nullable(Int8),
			a Array(Nullable(String)), m Map(String, UInt8), tp Tuple(UInt8, String), d Decimal(10, 2), u UUID, ip IPv6,
			e Enum8('a' = 1, 'b''c' = 2), lc LowCardinality(String), mat UInt32 MATERIALIZED id * 2, al UInt32 ALIAS id + 1)
			ENGINE = ReplacingMergeTree ORDER BY id`,
		`INSERT INTO odd (id, s, at, at64, f, n, a, m, tp, d, u, ip, e, lc) VALUES
			(1, 'a''b\\c\nd (x),(y) [z] {w}', '2026-12-10 10:00:00', '2026-12-10 10:00:00.123', nan, NULL, ['x', NULL], {'k': 1}, (1, ')'), 12.50, generateUUIDv4(), '::1', 'b''c', 'lo'),
			(2, '', 0, 0, -inf, -3, [], {}, (0, ''), 0, '00000000-0000-0000-0000-000000000000', '2001:db8::1', 'a', ''),
			(3, '😀', '2106-02-07 06:28:15', '1900-01-01 00:00:00', 0.1, 127, ['('], {'a': 2, 'b': 3}, (255, ','), -99999999.99, generateUUIDv4(), '::ffff:1.2.3.4', 'a', 'x')`,
		`CREATE TABLE mem (k String) ENGINE = Memory`,
		`INSERT INTO mem SELECT toString(number) FROM numbers(20000)`,
		`CREATE VIEW big_orders AS SELECT id, amount FROM orders WHERE amount > 10`,
		`CREATE MATERIALIZED VIEW counts ENGINE = SummingMergeTree ORDER BY kind AS SELECT kind, count() AS n FROM events GROUP BY kind`,
		`INSERT INTO events (id, customer_id, kind, amount, tags, at) VALUES (99, 1, 'order', 50, [], '2026-01-01 00:00:00')`,
		`CREATE DICTIONARY names (id UInt64, name Nullable(String)) PRIMARY KEY id SOURCE(CLICKHOUSE(TABLE 'customers')) LIFETIME(0) LAYOUT(FLAT())`,
	} {
		all(t, src, q)
	}

	defer func(n int) { insertBytes = n }(insertBytes)
	insertBytes = 16 << 10
	var buf bytes.Buffer
	if err := src.Dump(ctx, &buf, driver.DumpOptions{Data: true}, func(driver.DumpProgress) {}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), db+".") {
		t.Errorf("the dump names %s", db)
	}
	sum, err := src.ReadDump(ctx, bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if !sum.Complete || sum.Problem != "" || sum.Counts["TABLE"] != 5 || sum.Counts["VIEW"] != 4 || sum.Counts["DICTIONARY"] != 1 {
		t.Fatalf("summary %+v", sum)
	}
	rowsOf := map[string]int64{}
	for _, tb := range sum.Tables {
		rowsOf[tb.Name] = tb.Rows
	}
	if rowsOf["odd"] != 3 || rowsOf["mem"] != 20000 {
		t.Errorf("rows %v", rowsOf)
	}
	if n := strings.Count(buf.String(), "INSERT INTO `mem`"); n < 5 {
		t.Errorf("%d inserts into mem", n)
	}

	dst := db + "_r"
	if err := src.CreateDatabase(ctx, dst); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.DropDatabase(context.Background(), dst) })
	cfg := testConfig(t)
	cfg.Database = dst
	dc, err := chDriver{}.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer dc.Close(ctx)
	d := dc.(*chConn)
	if err := d.Load(ctx, bytes.NewReader(buf.Bytes()), func(driver.LoadProgress) {}); err != nil {
		t.Fatal(err)
	}
	// Loading again over itself works: views go before their tables.
	if err := d.Load(ctx, bytes.NewReader(buf.Bytes()), func(driver.LoadProgress) {}); err != nil {
		t.Fatal(err)
	}

	dump := func(c *chConn, q string) string {
		r, err := c.allWith(ctx, q, map[string][]string{"session_timezone": {"UTC"}})
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		var b strings.Builder
		for _, row := range r {
			for _, v := range row {
				if v == nil {
					b.WriteString("NULL\t")
				} else {
					b.WriteString(*v + "\t")
				}
			}
			b.WriteString("\n")
		}
		return b.String()
	}
	for _, q := range []string{
		"SELECT *, mat, al FROM odd ORDER BY id", "SELECT * FROM mem ORDER BY k", "SELECT * FROM customers ORDER BY id",
		"SELECT * FROM events ORDER BY id", "SELECT * FROM totals FINAL ORDER BY customer_id", "SELECT * FROM big_orders ORDER BY id",
		"SELECT * FROM counts FINAL ORDER BY kind",
	} {
		a, b := dump(src, q), dump(d, q)
		if a != b || a == "" {
			t.Errorf("%s:\n%s\n%s", q, a, b)
		}
	}
	for _, name := range []string{"odd", "events", "totals_mv", "counts", "big_orders", "names"} {
		q := "SELECT create_table_query FROM system.tables WHERE database = currentDatabase() AND name = '" + name + "'"
		a := strings.ReplaceAll(dump(src, q), db+".", "")
		if b := strings.ReplaceAll(dump(d, q), dst+".", ""); a != b {
			t.Errorf("%s:\n%s\n%s", name, a, b)
		}
	}

	all(t, src, `CREATE DICTIONARY secret (id UInt64) PRIMARY KEY id SOURCE(CLICKHOUSE(TABLE 'customers' USER 'rida' PASSWORD 'rida')) LIFETIME(0) LAYOUT(FLAT())`)
	if err := src.Dump(ctx, io.Discard, driver.DumpOptions{}, func(driver.DumpProgress) {}); err == nil || !strings.Contains(err.Error(), "secret") {
		t.Errorf("a hidden password: %v", err)
	}
	if err := d.Load(ctx, strings.NewReader("DROP DATABASE "+db+";\n"), func(driver.LoadProgress) {}); err == nil {
		t.Error("DROP DATABASE ran")
	}
	if dbs, _ := src.Databases(ctx); !strings.Contains(strings.Join(dbs, " "), dst) {
		t.Errorf("databases %v", dbs)
	}
}
