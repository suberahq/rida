package postgres

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func TestSchema(t *testing.T) {
	c := open(t)
	ctx := context.Background()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	schema, other, copySchema := "rida_schema_test_"+suffix, "rida_schema_other_"+suffix, "rida_schema_copy_"+suffix
	exec := func(sql string) { t.Helper(); collect(t, mustQuery(t, c, sql)) }
	exec(`CREATE SCHEMA ` + schema)
	exec(`CREATE SCHEMA ` + other)
	t.Cleanup(func() {
		exec(`DROP SCHEMA IF EXISTS ` + copySchema + ` CASCADE`)
		exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		exec(`DROP SCHEMA ` + other + ` CASCADE`)
	})
	exec(`CREATE TABLE ` + other + `.currencies (code text PRIMARY KEY)`)
	exec(`CREATE TABLE ` + schema + `.customers (
		id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		email text NOT NULL UNIQUE,
		created_at timestamptz NOT NULL DEFAULT now())`)
	exec(`CREATE TABLE ` + schema + `.orders (
		id bigint, n int,
		customer_id bigint NOT NULL REFERENCES ` + schema + `.customers (id),
		currency text REFERENCES ` + other + `.currencies (code),
		total numeric(12,2) CHECK (total >= 0),
		total_cents bigint GENERATED ALWAYS AS ((total * 100)::bigint) STORED,
		note text,
		PRIMARY KEY (id, n))`)
	exec(`CREATE INDEX orders_note_lower ON ` + schema + `.orders (lower(note))`)
	exec(`CREATE TABLE ` + schema + `.lines (order_id bigint, order_n int, qty int DEFAULT 1,
		FOREIGN KEY (order_id, order_n) REFERENCES ` + schema + `.orders (id, n))`)
	exec(`CREATE TABLE ` + schema + `.events (at date NOT NULL, body text) PARTITION BY RANGE (at)`)
	exec(`CREATE TABLE ` + schema + `.events_2026 PARTITION OF ` + schema + `.events FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`)
	exec(`CREATE INDEX ON ` + schema + `.events (at)`)
	exec(`INSERT INTO ` + schema + `.events SELECT '2026-03-01'::date + (g % 200), repeat('x', 3000) || g FROM generate_series(1, 300) g`)
	exec(`CREATE VIEW ` + schema + `.v AS SELECT 1 AS x`)

	info, err := c.Schema(ctx, schema)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	byName := map[string]driver.TableInfo{}
	for _, tb := range info.Tables {
		names = append(names, tb.Object.Name)
		byName[tb.Object.Name] = tb
	}
	// Tables only, the partition folded into its parent, sorted.
	if got := strings.Join(names, ","); got != "customers,events,lines,orders" {
		t.Fatalf("tables = %s", got)
	}

	orders := byName["orders"]
	var cols []string
	for _, col := range orders.Columns {
		s := col.Name + " " + col.Type
		if col.PrimaryKey {
			s += " pk"
		}
		if col.References != nil {
			s += " -> " + col.References.Table
		}
		cols = append(cols, s)
	}
	if got, want := strings.Join(cols, "; "), "id int8 pk; n int4 pk; customer_id int8 -> customers; currency text -> currencies; total numeric(12,2); total_cents int8; note text"; got != want {
		t.Errorf("orders columns:\n got %s\nwant %s", got, want)
	}
	var ixs []string
	for _, ix := range orders.Indexes {
		ixs = append(ixs, fmt.Sprintf("%s(%s) primary=%v", ix.Name, strings.Join(ix.Columns, ","), ix.Primary))
	}
	if got, want := strings.Join(ixs, " "), "orders_pkey(id,n) primary=true orders_note_lower(lower(note)) primary=false"; got != want {
		t.Errorf("orders indexes: got %s, want %s", got, want)
	}

	var fks []string
	for _, fk := range info.ForeignKeys {
		fks = append(fks, fmt.Sprintf("%s(%s)->%s.%s(%s)", fk.Table, strings.Join(fk.Columns, ","),
			strings.TrimPrefix(fk.RefSchema, "rida_schema_"), fk.RefTable, strings.Join(fk.RefColumns, ",")))
	}
	if got, want := strings.Join(fks, " "), "lines(order_id,order_n)->test_"+suffix+".orders(id,n) orders(currency)->other_"+suffix+".currencies(code) orders(customer_id)->test_"+suffix+".customers(id)"; got != want {
		t.Errorf("foreign keys:\n got %s\nwant %s", got, want)
	}

	// The partitioned table's size is its partition's: 300 rows of 3 kB
	// values go to TOAST.
	ev := byName["events"].Size
	if ev.TotalBytes <= 0 || ev.ToastBytes <= 0 || ev.IndexBytes <= 0 || ev.DataBytes+ev.IndexBytes+ev.ToastBytes != ev.TotalBytes {
		t.Errorf("events size = %+v", ev)
	}
	if !strings.Contains(byName["events"].DDL, "PARTITION BY RANGE (at)") {
		t.Errorf("events DDL lacks the partition key:\n%s", byName["events"].DDL)
	}
	for _, want := range []string{
		"id bigint GENERATED ALWAYS AS IDENTITY NOT NULL",
		"created_at timestamp with time zone DEFAULT now() NOT NULL",
		`CONSTRAINT customers_email_key UNIQUE (email)`,
	} {
		if !strings.Contains(byName["customers"].DDL, want) {
			t.Errorf("customers DDL lacks %q:\n%s", want, byName["customers"].DDL)
		}
	}
	for _, want := range []string{"total_cents bigint GENERATED ALWAYS AS (((total * (100)::numeric))::bigint) STORED", "CHECK (total >= 0::numeric)", "CREATE INDEX orders_note_lower"} {
		if !strings.Contains(orders.DDL, want) {
			t.Errorf("orders DDL lacks %q:\n%s", want, orders.DDL)
		}
	}
	if strings.Contains(orders.DDL, "CREATE UNIQUE INDEX orders_pkey") {
		t.Errorf("orders DDL creates the primary key's index again:\n%s", orders.DDL)
	}

	// The DDL recreates the tables: run it in another schema and compare.
	exec(`CREATE SCHEMA ` + copySchema)
	for _, name := range []string{"customers", "orders", "lines", "events"} {
		ddl := strings.ReplaceAll(byName[name].DDL, schema+".", copySchema+".")
		for _, stmt := range strings.Split(strings.TrimSpace(ddl), ";\n") {
			exec(strings.TrimSuffix(stmt, ";"))
		}
	}
	copied, err := c.Schema(ctx, copySchema)
	if err != nil {
		t.Fatal(err)
	}
	if len(copied.Tables) != 4 || len(copied.ForeignKeys) != 3 {
		t.Fatalf("copy has %d tables, %d foreign keys", len(copied.Tables), len(copied.ForeignKeys))
	}
	describe := func(cols []driver.TableColumn) string {
		var out []string
		for _, col := range cols {
			s := fmt.Sprintf("%s %s notnull=%v pk=%v", col.Name, col.Type, col.NotNull, col.PrimaryKey)
			if r := col.References; r != nil {
				s += " -> " + r.Schema + "." + r.Table + "." + r.Column
			}
			out = append(out, s)
		}
		return strings.Join(out, "; ")
	}
	for i, tb := range copied.Tables {
		a, b := describe(tb.Columns), describe(info.Tables[i].Columns)
		a = strings.ReplaceAll(a, copySchema, schema)
		if a != b {
			t.Errorf("%s columns differ after DDL:\n got %s\nwant %s", tb.Object.Name, a, b)
		}
	}

	empty, err := c.Schema(ctx, "rida_no_such_schema")
	if err != nil || len(empty.Tables) != 0 {
		t.Errorf("Schema(missing) = %+v, %v", empty, err)
	}
}
