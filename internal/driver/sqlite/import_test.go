package sqlite

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func str(v string) *string { return &v }

func TestImport(t *testing.T) {
	c := open(t, shop(t), nil)
	ctx := context.Background()
	for _, q := range []string{
		`CREATE TABLE people (id INTEGER PRIMARY KEY, email TEXT NOT NULL UNIQUE, name TEXT,
			joined TEXT NOT NULL DEFAULT (date('now')), country TEXT CHECK (length(country) = 2),
			customer_id INTEGER REFERENCES customers)`,
		`INSERT INTO people (email, name, country) VALUES ('k.saar@example.com', 'Kaja', 'EE')`,
	} {
		rows(t, c, q)
	}
	people := driver.Object{Name: "people", Kind: driver.KindTable}
	in := driver.ImportRows{
		Columns: []string{"email", "name", "country", "customer_id"},
		Rows: [][]*string{
			{str("t.lepp@example.com"), str("T. Lepp"), str("EE"), str("1")},
			{str("a.berg@example.com"), str("A. Berg"), str("SE"), nil},
			{str("t.lepp@example.com"), str("T. Lepp again"), str("EE"), nil},   // repeats row 0
			{str("k.saar@example.com"), str("K. Saar"), str("FI"), nil},         // already there
			{str("m.tamm@example.com"), str("M. Tamm"), str("EST"), nil},        // breaks the check
			{nil, str("Nobody"), nil, nil},                                      // NULL in NOT NULL
			{str("j.ozols@example.com"), str("J. Ozols"), str("LV"), str("99")}, // no such customer
		},
		OnMatch: driver.ImportSkip,
	}
	ch, err := c.CheckImport(ctx, people, in)
	if err != nil {
		t.Fatal(err)
	}
	var probs []string
	for _, p := range ch.Problems {
		probs = append(probs, fmt.Sprintf("%d %s: %s", p.Change, p.Column, p.Message))
	}
	want := []string{
		"4 : Breaks the check length(country) = 2.",
		"5 email: email cannot be NULL.",
		"6 customer_id: No row in customers has id 99.",
	}
	if strings.Join(probs, "\n") != strings.Join(want, "\n") {
		t.Errorf("problems:\n%s", strings.Join(probs, "\n"))
	}
	if strings.Join(ch.Match, ",") != "email" || ch.Duplicates[2] != 0 || ch.Existing[3] != "id 1" || len(ch.Missing) != 0 || ch.NoUndo != "" {
		t.Errorf("match %v dup %v existing %v missing %v", ch.Match, ch.Duplicates, ch.Existing, ch.Missing)
	}
	if len(ch.Preview) != 2 || *ch.Preview[0][0] != "t.lepp@example.com" || ch.Preview[1][3] != nil {
		t.Errorf("preview %v", ch.Preview)
	}
	// The check changed nothing.
	if got, _ := rows(t, c, "SELECT count(*) FROM people"); got[0][0] != "1" {
		t.Fatalf("check wrote rows: %v", got)
	}

	res, err := c.ApplyImport(ctx, people, in, driver.ImportOptions{LockWait: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(res.Added) != "[0 1]" || len(res.Updated) != 0 || len(res.Conflicts) != 0 {
		t.Errorf("added %v updated %v conflicts %v", res.Added, res.Updated, res.Conflicts)
	}
	if res.Statement != `INSERT INTO "people" ("email", "name", "country", "customer_id") VALUES (?1, ?2, ?3, ?4) ON CONFLICT ("email") DO NOTHING` {
		t.Errorf("statement %s", res.Statement)
	}
	got, _ := rows(t, c, "SELECT email, joined <> '' FROM people ORDER BY id")
	if len(got) != 3 || got[1][0] != "t.lepp@example.com" || got[2][1] != "1" {
		t.Errorf("rows %v", got)
	}

	// Updating rows already there, and undoing it.
	up := driver.ImportRows{Columns: []string{"email", "name"}, OnMatch: driver.ImportUpdate,
		Rows: [][]*string{{str("k.saar@example.com"), str("Kaja Saar")}, {str("new@example.com"), str("New")}}}
	res, err = c.ApplyImport(ctx, people, up, driver.ImportOptions{OneTransaction: true, LockWait: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(res.Added) != "[1]" || fmt.Sprint(res.Updated) != "[0]" || len(res.Undo) != 2 {
		t.Fatalf("added %v updated %v undo %q", res.Added, res.Updated, res.Undo)
	}
	if got, _ := rows(t, c, "SELECT name FROM people WHERE email = 'k.saar@example.com'"); got[0][0] != "Kaja Saar" {
		t.Errorf("updated %v", got)
	}
	for _, u := range res.Undo {
		rows(t, c, u)
	}
	got, _ = rows(t, c, "SELECT email, name FROM people ORDER BY id")
	if len(got) != 3 || got[0][1] != "Kaja" {
		t.Errorf("after undo %v", got)
	}

	// Stopping at rows already there writes nothing.
	stop := up
	stop.OnMatch = driver.ImportStop
	if _, err := c.ApplyImport(ctx, people, stop, driver.ImportOptions{LockWait: time.Second}); !errors.Is(err, driver.ErrImportMatches) {
		t.Errorf("stop: %v", err)
	}
	// A column every row needs.
	miss := driver.ImportRows{Columns: []string{"name"}, Rows: [][]*string{{str("x")}}}
	if ch, _ := c.CheckImport(ctx, people, miss); fmt.Sprint(ch.Missing) != "[email]" || len(ch.Problems) != 0 {
		t.Errorf("missing %v %v", ch.Missing, ch.Problems)
	}
	if _, err := c.ApplyImport(ctx, people, miss, driver.ImportOptions{LockWait: time.Second}); !errors.Is(err, driver.ErrImportMissing) {
		t.Errorf("apply missing: %v", err)
	}
}

func TestImportWithoutKey(t *testing.T) {
	c := open(t, shop(t), nil)
	ctx := context.Background()
	rows(t, c, `CREATE TABLE notes (body TEXT)`)
	in := driver.ImportRows{Columns: []string{"body"}, Rows: [][]*string{{str("a")}, {str("a")}}}
	ch, err := c.CheckImport(ctx, driver.Object{Name: "notes", Kind: driver.KindTable}, in)
	if err != nil || ch.NoUndo == "" || ch.Match != nil || len(ch.Duplicates) != 0 {
		t.Fatalf("%+v %v", ch, err)
	}
	res, err := c.ApplyImport(ctx, driver.Object{Name: "notes", Kind: driver.KindTable}, in, driver.ImportOptions{LockWait: time.Second})
	if err != nil || len(res.Added) != 2 || len(res.Undo) != 0 {
		t.Errorf("%+v %v", res, err)
	}
}
