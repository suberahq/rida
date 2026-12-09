package sqlite

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func TestParseTable(t *testing.T) {
	def, err := parseTable(`CREATE TABLE "a b" (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		"na,me" VARCHAR(20) CONSTRAINT nn NOT NULL DEFAULT 'x, y' COLLATE NOCASE,
		ref INTEGER REFERENCES other(id) NOT DEFERRABLE, -- a comment, with a comma
		g TEXT GENERATED ALWAYS AS (upper("na,me")) STORED,
		CONSTRAINT two UNIQUE (ref, g),
		CHECK (length("na,me") > 0)
	) STRICT, WITHOUT ROWID`)
	if err != nil {
		t.Fatal(err)
	}
	var cols []string
	for _, p := range def.parts {
		cols = append(cols, p.column)
	}
	if !slices.Equal(cols, []string{"id", "na,me", "ref", "g", "", ""}) || def.tail != "STRICT, WITHOUT ROWID" {
		t.Fatalf("parts %q tail %q", cols, def.tail)
	}
	name := def.parts[1]
	var kinds []string
	for _, c := range name.clauses {
		kinds = append(kinds, c.kind)
	}
	if name.typ != "VARCHAR(20)" || !slices.Equal(kinds, []string{"NOT", "DEFAULT", "COLLATE"}) || name.clauses[0].raw != "CONSTRAINT nn NOT NULL" || name.clauses[1].raw != "DEFAULT 'x, y'" {
		t.Errorf("column %+v", name)
	}
	if c := def.parts[2].clauses; len(c) != 1 || c[0].raw != "REFERENCES other(id) NOT DEFERRABLE" {
		t.Errorf("references %+v", c)
	}
	if c := def.parts[3].clauses; len(c) != 1 || c[0].kind != "GENERATED" {
		t.Errorf("generated %+v", c)
	}
}

func TestPlanStructure(t *testing.T) {
	c := open(t, shop(t), nil)
	ctx := context.Background()
	orders := driver.Object{Schema: Main, Name: "orders", Kind: driver.KindTable}
	plan := func(changes ...driver.ColumnChange) (driver.StructurePlan, error) {
		return c.PlanStructure(ctx, orders, changes)
	}
	// Each change below starts from the column as it is.
	status := driver.ColumnChange{Name: "status", NewName: "status", Type: "text", Default: "'pending'", NotNull: true}

	if _, err := plan(status); !errors.Is(err, driver.ErrNoChanges) {
		t.Errorf("no change: %v", err)
	}

	// A rename, an add and a drop of a plain column are done in place.
	note := driver.ColumnChange{Name: "note", Drop: true}
	renamed := status
	renamed.NewName = "state"
	p, err := plan(renamed, note, driver.ColumnChange{NewName: "shipped", Type: "date", Default: "NULL"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`ALTER TABLE "orders" RENAME COLUMN "status" TO "state";`,
		`ALTER TABLE "orders" DROP COLUMN "note";`,
		`ALTER TABLE "orders" ADD COLUMN "shipped" date DEFAULT NULL;`,
	}
	if !slices.Equal(p.Statements, want) || p.Summary != "1 column added, 1 column changed, 1 column dropped" {
		t.Errorf("in place:\n%s\n%s", strings.Join(p.Statements, "\n"), p.Summary)
	}

	// A default that is an expression goes in parentheses, and needs the
	// table made again.
	dated := status
	dated.Default = "datetime('now')"
	p, err = plan(dated)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Rewrites || !strings.Contains(p.Statements[0], `status TEXT NOT NULL DEFAULT (datetime('now'))`) &&
		!strings.Contains(p.Statements[0], `status TEXT DEFAULT (datetime('now')) NOT NULL`) {
		t.Errorf("default:\n%s", strings.Join(p.Statements, "\n"))
	}
	if !slices.Contains(p.Statements, `CREATE INDEX orders_status_idx ON orders (status);`) || !slices.Contains(p.Statements, `DROP TABLE "orders";`) {
		t.Errorf("rebuild:\n%s", strings.Join(p.Statements, "\n"))
	}

	// Defaults are one expression SQLite understands.
	for _, d := range []string{"now()", "1); DROP TABLE orders; --", "1 /* x */", "(1"} {
		bad := status
		bad.Default = d
		if _, err := plan(bad); err == nil {
			t.Errorf("default %q was taken", d)
		}
	}

	// NOT NULL on a column with NULLs says how many.
	placed := driver.ColumnChange{Name: "placed", NewName: "placed", Type: "date", NotNull: true}
	p, err = plan(placed)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Warnings) != 1 || !strings.HasPrefix(p.Warnings[0], "2 rows of orders have no value in placed") {
		t.Errorf("warnings %q", p.Warnings)
	}

	// The key cannot go; a column a view reads is named.
	if _, err := plan(driver.ColumnChange{Name: "id", Drop: true}); err == nil {
		t.Error("dropped the primary key")
	}
	p, err = plan(driver.ColumnChange{Name: "total", Drop: true})
	if err != nil || len(p.Warnings) != 1 || !strings.HasPrefix(p.Warnings[0], "open_orders reads total") {
		t.Errorf("view: %v %q", err, p.Warnings)
	}
}

func TestApplyStructure(t *testing.T) {
	c := open(t, shop(t), nil)
	ctx := context.Background()
	orders := driver.Object{Schema: Main, Name: "orders", Kind: driver.KindTable}
	apply := func(changes ...driver.ColumnChange) error {
		_, err := c.ApplyStructure(ctx, orders, changes, time.Second)
		return err
	}
	schema := func() string {
		var s string
		if err := c.conn.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE name = 'orders'").Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := schema()

	// NOT NULL where rows have none stops, and changes nothing.
	err := apply(driver.ColumnChange{Name: "placed", NewName: "placed", Type: "date", NotNull: true})
	if err == nil || !strings.Contains(err.Error(), "have no value in placed") {
		t.Fatalf("not null: %v", err)
	}
	if schema() != before {
		t.Fatal("a failed change changed the table")
	}

	// A rename and a type change together: the rows, the index, the view
	// and the foreign key all survive the copy.
	if _, err := c.conn.ExecContext(ctx, "UPDATE orders SET placed = '2026-01-01' WHERE placed IS NULL"); err != nil {
		t.Fatal(err)
	}
	err = apply(
		driver.ColumnChange{Name: "status", NewName: "state", Type: "text", Default: "'new'", NotNull: true},
		driver.ColumnChange{Name: "placed", NewName: "placed", Type: "date", NotNull: true},
		driver.ColumnChange{Name: "note", Drop: true},
		driver.ColumnChange{NewName: "seen", Type: "integer", Default: "0", NotNull: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := rows(t, c, "SELECT id, state, placed, seen FROM orders ORDER BY id")
	if len(got) != 4 || got[0][1] != "paid" || got[2][2] != "2026-01-01" || got[3][3] != "0" {
		t.Errorf("rows %v", got)
	}
	if s := schema(); !strings.Contains(s, `"state" TEXT DEFAULT 'new' NOT NULL`) || !strings.Contains(s, `"seen" integer DEFAULT 0 NOT NULL`) || !strings.Contains(s, "REFERENCES customers") || strings.Contains(s, "note") {
		t.Errorf("schema %s", s)
	}
	var idx string
	if err := c.conn.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE name = 'orders_status_idx'").Scan(&idx); err != nil || !strings.Contains(idx, `("state")`) {
		t.Errorf("index %q %v", idx, err)
	}
	view, _ := rows(t, c, "SELECT count(*) FROM open_orders")
	if view[0][0] != "1" {
		t.Errorf("view %v", view)
	}
	var fk int
	if err := c.conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
		t.Errorf("foreign keys left %d %v", fk, err)
	}

	// Dropping a column a view reads stops, and changes nothing.
	before = schema()
	if err := apply(driver.ColumnChange{Name: "total", Drop: true}); err == nil {
		t.Error("dropped a column a view reads")
	}
	if schema() != before {
		t.Error("a failed drop changed the table")
	}
	// The same with the table made again: the view is checked before the
	// commit.
	err = apply(driver.ColumnChange{Name: "total", Drop: true}, driver.ColumnChange{Name: "created_at", NewName: "created_at", Type: "text", Default: "CURRENT_TIMESTAMP", NotNull: true})
	if err == nil || !strings.Contains(err.Error(), "open_orders would stop working") {
		t.Errorf("rebuild drop: %v", err)
	}
	if schema() != before {
		t.Error("a failed rebuild changed the table")
	}
}

func TestApplyStructureKeepsTheCount(t *testing.T) {
	c := open(t, shop(t), nil)
	ctx := context.Background()
	for _, q := range []string{
		"CREATE TABLE tags (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT)",
		"INSERT INTO tags (name) VALUES ('a'), ('b'), ('c')",
		"DELETE FROM tags WHERE id = 3",
	} {
		if _, err := c.conn.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	tags := driver.Object{Schema: Main, Name: "tags", Kind: driver.KindTable}
	if _, err := c.ApplyStructure(ctx, tags, []driver.ColumnChange{{Name: "name", NewName: "name", Type: "text", NotNull: true}}, time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := c.conn.ExecContext(ctx, "INSERT INTO tags (name) VALUES ('d')"); err != nil {
		t.Fatal(err)
	}
	got, _ := rows(t, c, "SELECT max(id) FROM tags")
	if got[0][0] != "4" {
		t.Errorf("AUTOINCREMENT started again: next id %s", got[0][0])
	}
}

func TestStructureLists(t *testing.T) {
	c := open(t, shop(t), nil)
	st, err := c.Structure(context.Background(), driver.Object{Schema: Main, Name: "orders", Kind: driver.KindTable})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(st.Views, []string{"open_orders"}) || st.Constraints == nil || st.Triggers == nil {
		t.Errorf("lists %+v", st)
	}
	for _, col := range st.Columns {
		if col.Name == "total" && !slices.Equal(col.Views, []string{"open_orders"}) {
			t.Errorf("total views %v", col.Views)
		}
	}
}
