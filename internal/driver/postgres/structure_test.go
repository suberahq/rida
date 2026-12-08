package postgres

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func TestTypmodRewrites(t *testing.T) {
	num := func(p, s int32) pgType { return pgType{oid: oidNumeric, typmod: (p<<16 | s) + 4} }
	vc := func(n int32) pgType { return pgType{oid: oidVarchar, typmod: n + 4} }
	anyNum := pgType{oid: oidNumeric, typmod: -1}
	for _, c := range []struct {
		name     string
		from, to pgType
		want     bool
	}{
		{"varchar longer", vc(10), vc(20), false},
		{"varchar shorter", vc(20), vc(10), true},
		{"varchar unbounded", vc(20), pgType{oid: oidVarchar, typmod: -1}, false},
		{"numeric more precision", num(10, 2), num(12, 2), false},
		{"numeric less precision", num(12, 2), num(10, 2), true},
		{"numeric other scale", num(12, 2), num(12, 3), true},
		{"numeric to any", num(12, 2), anyNum, false},
		{"any to numeric", anyNum, num(12, 2), true},
		{"same", vc(5), vc(5), false},
	} {
		if got := typmodRewrites(c.from, c.to); got != c.want {
			t.Errorf("%s: rewrites = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestValidTypeName(t *testing.T) {
	for typ, want := range map[string]bool{
		"int": true, "numeric(12,2)": true, "timestamp with time zone": true, "text[]": true, "int[3]": true,
		"public.money_t": true, "": false, "int; DROP TABLE x": false, "text) --": false, `"Weird"`: false,
		"int DEFAULT 1": true, // a type the server then fails to find, not a second clause
	} {
		if got := driver.ValidTypeName(typ); got != want {
			t.Errorf("ValidTypeName(%q) = %v, want %v", typ, got, want)
		}
	}
}

func TestStructure(t *testing.T) {
	if os.Getenv("RIDA_TEST_PG") != "1" {
		t.Skip("set RIDA_TEST_PG=1 to test against PostgreSQL")
	}
	c := open(t)
	ctx := context.Background()
	s := "rida_structure_test_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	exec := func(sql string) { t.Helper(); collect(t, mustQuery(t, c, strings.ReplaceAll(sql, "S.", s+"."))) }
	exec(`CREATE SCHEMA ` + s)
	t.Cleanup(func() { exec(`DROP SCHEMA ` + s + ` CASCADE`) })
	exec(`CREATE TABLE S.customers (id bigint PRIMARY KEY)`)
	exec(`CREATE TABLE S.orders (
		id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		customer_id bigint NOT NULL REFERENCES S.customers,
		status text NOT NULL DEFAULT 'pending' CHECK (status <> ''),
		total numeric(12,2) NOT NULL CHECK (total >= 0),
		code varchar(10),
		qty text,
		notes text,
		"Odd Name" int)`)
	exec(`CREATE INDEX orders_status ON S.orders (status)`)
	exec(`CREATE FUNCTION S.noop() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$`)
	exec(`CREATE TRIGGER orders_noop BEFORE UPDATE ON S.orders FOR EACH ROW EXECUTE FUNCTION S.noop()`)
	exec(`CREATE VIEW S.open_orders AS SELECT id, status FROM S.orders`)
	exec(`INSERT INTO S.customers VALUES (1)`)
	exec(`INSERT INTO S.orders (customer_id, total, qty) VALUES (1, 5, '3')`)
	exec(`ANALYZE S.orders`)

	objs, err := c.Objects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(objs, func(o driver.Object) bool { return o.Schema == s && o.Name == "orders" })
	if i < 0 {
		t.Fatal("orders not listed")
	}
	orders := objs[i]

	st, err := c.Structure(ctx, orders)
	if err != nil {
		t.Fatal(err)
	}
	col := func(name string) driver.StructColumn {
		t.Helper()
		for _, c := range st.Columns {
			if c.Name == name {
				return c
			}
		}
		t.Fatalf("no column %s in %+v", name, st.Columns)
		return driver.StructColumn{}
	}
	if c := col("id"); c.Identity != "always" || !slices.Contains(c.Keys, "pk") || !slices.Contains(c.Views, s+".open_orders") {
		t.Errorf("id = %+v", c)
	}
	if c := col("customer_id"); !slices.Contains(c.Keys, "fk → "+s+".customers.id") || !c.NotNull {
		t.Errorf("customer_id = %+v", c)
	}
	if c := col("status"); c.Default != "'pending'::text" || !slices.Contains(c.Keys, "check") {
		t.Errorf("status = %+v", c)
	}
	if c := col("total"); c.Type != "numeric(12,2)" {
		t.Errorf("total = %+v", c)
	}
	if len(st.Indexes) != 2 || !st.Indexes[0].Primary || len(st.Triggers) != 1 || len(st.Views) != 1 || st.RowEstimate != 1 {
		t.Errorf("structure = %+v", st)
	}
	if len(st.Constraints) != 4 || st.Constraints[0].Kind != "primary key" {
		t.Errorf("constraints = %+v", st.Constraints)
	}

	plan := func(ch ...driver.ColumnChange) driver.StructurePlan {
		t.Helper()
		p, err := c.PlanStructure(ctx, orders, ch)
		if err != nil {
			t.Fatalf("plan %+v: %v", ch, err)
		}
		return p
	}
	same := func(name string) driver.ColumnChange {
		c := col(name)
		return driver.ColumnChange{Name: c.Name, Type: c.Type, Default: c.Default, NotNull: c.NotNull}
	}
	table := s + ".orders"

	// Nothing changed.
	if _, err := c.PlanStructure(ctx, orders, []driver.ColumnChange{same("status"), same("total")}); !errors.Is(err, driver.ErrNoChanges) {
		t.Errorf("unchanged plan err = %v", err)
	}
	// A nullable column: metadata only.
	p := plan(driver.ColumnChange{NewName: "archived_at", Type: "timestamptz"})
	if len(p.Statements) != 1 || p.Statements[0] != "ALTER TABLE "+table+"\n  ADD COLUMN archived_at timestamp with time zone;" ||
		p.Rewrites || p.Scans || p.Lock != "Brief, metadata only" || p.Summary != "1 column added" {
		t.Errorf("add plan = %+v", p)
	}
	// A volatile default fills every row.
	if p := plan(driver.ColumnChange{NewName: "token", Type: "uuid", Default: "gen_random_uuid()"}); !p.Rewrites {
		t.Errorf("volatile default plan = %+v", p)
	}
	// NOT NULL without a default on a table with rows warns.
	if p := plan(driver.ColumnChange{NewName: "must", Type: "int", NotNull: true}); len(p.Warnings) != 1 {
		t.Errorf("not null add plan = %+v", p)
	}
	// Loosening varchar and numeric keeps the table; tightening rewrites it.
	ch := same("code")
	ch.Type = "varchar(40)"
	if p := plan(ch); p.Rewrites {
		t.Errorf("varchar(40) plan = %+v", p)
	}
	ch.Type = "varchar(5)"
	if p := plan(ch); !p.Rewrites {
		t.Errorf("varchar(5) plan = %+v", p)
	}
	ch = same("total")
	ch.Type = "numeric(14,2)"
	if p := plan(ch); p.Rewrites {
		t.Errorf("numeric(14,2) plan = %+v", p)
	}
	// text to int has no automatic cast, so it needs USING.
	ch = same("qty")
	ch.Type = "int"
	p = plan(ch)
	if !p.Rewrites || !strings.Contains(p.Statements[0], "ALTER COLUMN qty TYPE integer USING qty::integer") {
		t.Errorf("qty int plan = %+v", p)
	}
	// Renames come before the changes that use the new name.
	ch = same("notes")
	ch.NewName, ch.Default = "remark", "''"
	p = plan(ch)
	if len(p.Statements) != 2 || !strings.Contains(p.Statements[0], "RENAME COLUMN notes TO remark") ||
		!strings.Contains(p.Statements[1], "ALTER COLUMN remark SET DEFAULT ''") || p.Summary != "1 column changed" {
		t.Errorf("rename plan = %+v", p)
	}
	// Quoted names stay quoted.
	ch = same("Odd Name")
	ch.Drop = true
	if p := plan(ch); !strings.Contains(p.Statements[0], `DROP COLUMN "Odd Name"`) {
		t.Errorf("odd drop plan = %+v", p)
	}
	// Dropping a column a view reads warns; so does setting NOT NULL.
	ch = same("status")
	ch.Drop = true
	if p := plan(ch); len(p.Warnings) == 0 {
		t.Errorf("drop status plan = %+v", p)
	}
	ch = same("notes")
	ch.NotNull = true
	if p := plan(ch); !p.Scans || p.Lock == "Brief, metadata only" {
		t.Errorf("set not null plan = %+v", p)
	}

	// Refused.
	for name, bad := range map[string][]driver.ColumnChange{
		"unknown type":       {{NewName: "x", Type: "no_such_type"}},
		"injected type":      {{NewName: "x", Type: "int; DROP TABLE x"}},
		"clashing name":      {{NewName: "status", Type: "int"}},
		"rename onto":        {{Name: "notes", NewName: "status", Type: "text"}},
		"unknown column":     {{Name: "nope", Type: "int"}},
		"identity type":      {{Name: "id", Type: "int"}},
		"pk nullable":        {{Name: "customer_id", Type: "bigint", NotNull: false}, {Name: "id", Type: "bigint", NotNull: false}},
		"new without a type": {{NewName: "x"}},
	} {
		if _, err := c.PlanStructure(ctx, orders, bad); err == nil {
			t.Errorf("%s: planned", name)
		}
	}

	// Applying runs it all or nothing.
	ch = same("qty")
	ch.Type = "int"
	add := driver.ColumnChange{NewName: "archived_at", Type: "timestamptz"}
	if _, err := c.ApplyStructure(ctx, orders, []driver.ColumnChange{ch, add}, time.Second); err != nil {
		t.Fatal(err)
	}
	st, _ = c.Structure(ctx, orders)
	if col("qty").Type != "integer" || col("archived_at").Type != "timestamp with time zone" {
		t.Errorf("after apply = %+v", st.Columns)
	}
	// A default that is not an expression fails and changes nothing.
	ch = same("notes")
	ch.Default = "not an expression ("
	bad := driver.ColumnChange{NewName: "never", Type: "int"}
	if _, err := c.ApplyStructure(ctx, orders, []driver.ColumnChange{bad, ch}, time.Second); err == nil {
		t.Fatal("applied a broken default")
	}
	st, _ = c.Structure(ctx, orders)
	if slices.ContainsFunc(st.Columns, func(c driver.StructColumn) bool { return c.Name == "never" }) {
		t.Error("half a failed change was kept")
	}
	// A default cannot carry a second statement.
	ch.Default = "1; DROP TABLE " + table
	if _, err := c.ApplyStructure(ctx, orders, []driver.ColumnChange{ch}, time.Second); err == nil {
		t.Fatal("applied two statements")
	}

	// Another session holding the table makes the change give up.
	other := open(t)
	collect(t, mustQuery(t, other, "BEGIN"))
	collect(t, mustQuery(t, other, "LOCK TABLE "+table+" IN ACCESS SHARE MODE"))
	start := time.Now()
	if _, err := c.ApplyStructure(ctx, orders, []driver.ColumnChange{{NewName: "late", Type: "int"}}, 300*time.Millisecond); !errors.Is(err, driver.ErrTableBusy) {
		t.Fatalf("busy apply = %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Error("waited too long for the lock")
	}
	collect(t, mustQuery(t, other, "ROLLBACK"))

	// Inside the user's transaction, nothing is planned or applied.
	collect(t, mustQuery(t, c, "BEGIN"))
	if _, err := c.ApplyStructure(ctx, orders, []driver.ColumnChange{add}, time.Second); !errors.Is(err, driver.ErrInTransaction) {
		t.Errorf("apply in transaction = %v", err)
	}
	collect(t, mustQuery(t, c, "ROLLBACK"))
}
