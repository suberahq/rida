package postgres

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func TestImport(t *testing.T) {
	if os.Getenv("RIDA_TEST_PG") != "1" {
		t.Skip("set RIDA_TEST_PG=1 to test against PostgreSQL")
	}
	c := open(t)
	ctx := context.Background()
	s := "rida_import_test_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	exec := func(sql string) [][]string {
		t.Helper()
		return collect(t, mustQuery(t, c, strings.ReplaceAll(sql, "S.", s+".")))
	}
	exec(`CREATE SCHEMA ` + s)
	t.Cleanup(func() { exec(`DROP SCHEMA ` + s + ` CASCADE`) })
	exec(`CREATE TABLE S.customers (id bigserial PRIMARY KEY, email text NOT NULL UNIQUE, name text,
		created_at timestamptz NOT NULL DEFAULT now(), country text CHECK (length(country) = 2))`)
	exec(`INSERT INTO S.customers (email, name, country) VALUES ('k.saar@example.com', 'Kaja', 'EE')`)
	objs, err := c.Objects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cust := objs[slices.IndexFunc(objs, func(o driver.Object) bool { return o.Schema == s && o.Name == "customers" })]
	ic := c.(driver.ImportConn)
	str := func(v string) *string { return &v }
	in := driver.ImportRows{
		Columns: []string{"email", "name", "created_at", "country"},
		Rows: [][]*string{
			{str("t.lepp@example.com"), str("T. Lepp"), str("2026-12-01"), str("EE")},
			{str("a.berg@example.com"), str("A. Berg"), str("2026-12-01"), str("SE")},
			{str("t.lepp@example.com"), str("T. Lepp again"), str("2026-12-02"), str("EE")}, // repeats row 0
			{str("k.saar@example.com"), str("K. Saar"), str("2026-12-02"), str("EE")},       // already there
			{str("j.ozols@example.com"), str("J. Ozols"), str("13.13.2026"), str("LV")},     // not a date
			{str("m.tamm@example.com"), str("M. Tamm"), str("2026-12-03"), str("EST")},      // breaks the check
			{str("x@example.com"), nil, nil, nil},                                           // NULL in NOT NULL
		},
		OnMatch: driver.ImportSkip,
	}
	ch, err := ic.CheckImport(ctx, cust, in)
	if err != nil {
		t.Fatal(err)
	}
	var probs []string
	for _, p := range ch.Problems {
		probs = append(probs, fmt.Sprintf("%d %s", p.Change, p.Column))
	}
	if fmt.Sprint(probs) != "[4 created_at 5 country 6 created_at]" {
		t.Errorf("problems %v: %+v", probs, ch.Problems)
	}
	if fmt.Sprint(ch.Match) != "[email]" || fmt.Sprint(ch.Duplicates) != "map[2:0]" || fmt.Sprint(ch.Existing) != "map[3:id 1]" {
		t.Errorf("match %v duplicates %v existing %v", ch.Match, ch.Duplicates, ch.Existing)
	}
	if len(ch.Preview) != 3 || !strings.HasPrefix(*ch.Preview[0][2], "2026-12-01 00:00:00") {
		t.Errorf("preview %d rows, first created_at %v", len(ch.Preview), *ch.Preview[0][2])
	}

	// A column that needs a value and is left out.
	exec(`ALTER TABLE S.customers ALTER COLUMN name SET NOT NULL`)
	ch, err = ic.CheckImport(ctx, cust, driver.ImportRows{Columns: []string{"email"}, Rows: [][]*string{{str("n@x")}}, OnMatch: driver.ImportSkip})
	if err != nil || fmt.Sprint(ch.Missing) != "[name]" || len(ch.Problems) != 0 {
		t.Errorf("missing: %v %v %+v", err, ch.Missing, ch.Problems)
	}
	exec(`ALTER TABLE S.customers ALTER COLUMN name DROP NOT NULL`)

	// Stop: there is a row already there.
	in.OnMatch = driver.ImportStop
	if _, err := ic.ApplyImport(ctx, cust, in, driver.ImportOptions{OneTransaction: true, LockWait: time.Second}); !errors.Is(err, driver.ErrImportMatches) {
		t.Errorf("stop = %v, want ErrImportMatches", err)
	}

	// Skip: rows 0 and 1 are added; the rest are left out.
	in.OnMatch = driver.ImportSkip
	res, err := ic.ApplyImport(ctx, cust, in, driver.ImportOptions{OneTransaction: true, LockWait: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(res.Added, res.Updated, res.Conflicts) != "[0 1] [] []" || len(res.Undo) != 1 {
		t.Errorf("skip: added %v updated %v conflicts %v undo %q", res.Added, res.Updated, res.Conflicts, res.Undo)
	}
	if got := exec(`SELECT count(*) FROM S.customers`); got[0][0] != "3" {
		t.Errorf("rows after import = %s", got[0][0])
	}
	for _, u := range res.Undo {
		exec(u)
	}
	if got := exec(`SELECT string_agg(email, ',') FROM S.customers`); got[0][0] != "k.saar@example.com" {
		t.Errorf("after undo: %s", got[0][0])
	}

	// Update: row 3 changes the row there, and undo puts it back.
	in.OnMatch = driver.ImportUpdate
	res, err = ic.ApplyImport(ctx, cust, in, driver.ImportOptions{OneTransaction: true, LockWait: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(res.Added, res.Updated) != "[0 1] [3]" {
		t.Errorf("update: added %v updated %v", res.Added, res.Updated)
	}
	if got := exec(`SELECT name FROM S.customers WHERE email = 'k.saar@example.com'`); got[0][0] != "K. Saar" {
		t.Errorf("updated name = %s", got[0][0])
	}
	for _, u := range res.Undo {
		exec(u)
	}
	if got := exec(`SELECT count(*), max(name) FROM S.customers`); got[0][0] != "1" || got[0][1] != "Kaja" {
		t.Errorf("after undo: %v", got)
	}

	// No unique key imported: rows are added as they are, across batches.
	many := driver.ImportRows{Columns: []string{"name", "email"}, OnMatch: driver.ImportSkip}
	for i := range 4500 {
		many.Rows = append(many.Rows, []*string{str(fmt.Sprint("n", i)), str(fmt.Sprintf("e%d@x", i))})
	}
	many.Columns = []string{"name", "country"}
	for _, r := range many.Rows {
		r[1] = str("EE")
	}
	exec(`ALTER TABLE S.customers ALTER COLUMN email DROP NOT NULL`)
	started := time.Now()
	res, err = ic.ApplyImport(ctx, cust, many, driver.ImportOptions{OneTransaction: true, LockWait: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Added) != 4500 || res.Check.Match != nil || len(res.Undo) != 9 {
		t.Errorf("plain: added %d match %v undo %d", len(res.Added), res.Check.Match, len(res.Undo))
	}
	if d := time.Since(started); d > 5*time.Second {
		t.Errorf("4,500 rows took %v", d)
	}
	if got := exec(`SELECT count(*) FROM S.customers`); got[0][0] != "4501" {
		t.Errorf("rows = %s", got[0][0])
	}

	// Each batch alone: a failure keeps the batches before it.
	exec(`CREATE FUNCTION S.boom() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		IF NEW.name = 'boom' THEN RAISE EXCEPTION 'boom'; END IF; RETURN NEW; END $$`)
	exec(`CREATE TRIGGER boom BEFORE INSERT ON S.customers FOR EACH ROW EXECUTE FUNCTION S.boom()`)
	many.Rows[3000][0] = str("boom")
	res, err = ic.ApplyImport(ctx, cust, many, driver.ImportOptions{OneTransaction: false, LockWait: time.Second})
	if err == nil || len(res.Added) != 2000 || len(res.FailedRows) != 2500 || len(res.Undo) != 4 {
		t.Errorf("batches: err %v added %d failed %d undo %d", err, len(res.Added), len(res.FailedRows), len(res.Undo))
	}
	if !slices.Contains(res.Check.Triggers, "boom (before insert)") {
		t.Errorf("triggers %v", res.Check.Triggers)
	}
	res, err = ic.ApplyImport(ctx, cust, many, driver.ImportOptions{OneTransaction: true, LockWait: time.Second})
	if err == nil || len(res.Added) != 0 || len(res.FailedRows) != 4500 {
		t.Errorf("one transaction: err %v added %d failed %d", err, len(res.Added), len(res.FailedRows))
	}
}
