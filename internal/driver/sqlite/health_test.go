package sqlite

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/suberahq/rida/internal/driver"
)

func healthCheck(h driver.Health, id string) driver.HealthCheck {
	for _, c := range h.Checks {
		if c.ID == id {
			return c
		}
	}
	return driver.HealthCheck{}
}

func TestHealth(t *testing.T) {
	c := open(t, shop(t), nil)
	ctx := context.Background()
	h, err := c.Health(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h.DatabaseBytes <= 0 || len(h.Figures) != 4 || h.Figures[0].Label != "File size" || len(h.Largest) == 0 {
		t.Errorf("figures %+v largest %+v", h.Figures, h.Largest)
	}
	for id, want := range map[string]driver.HealthStatus{"integrity": driver.HealthPass, "foreign-keys": driver.HealthPass,
		"free-space": driver.HealthPass, "statistics": driver.HealthPass, "fk-indexes": driver.HealthPass, "wal": driver.HealthSkipped} {
		if got := healthCheck(h, id); got.Status != want || got.Detail == "" || strings.HasSuffix(got.Detail, ".") {
			t.Errorf("%s: %s %q", id, got.Status, got.Detail)
		}
	}

	// A broken foreign key, a large table whose foreign key has no index,
	// lots of free pages and no statistics.
	for _, q := range []string{
		`PRAGMA foreign_keys = OFF`,
		`INSERT INTO orders (customer_id, total, created_at) VALUES (42, 1, 'x')`,
		`PRAGMA foreign_keys = ON`,
		`CREATE TABLE lines (id INTEGER PRIMARY KEY, order_id INTEGER REFERENCES orders, body TEXT)`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 4000) INSERT INTO lines (order_id, body) SELECT 1, hex(randomblob(300)) FROM n`,
		`CREATE TABLE scratch (b BLOB)`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 3000) INSERT INTO scratch SELECT randomblob(4000) FROM n`,
		`DROP TABLE scratch`,
		`DROP TABLE IF EXISTS sqlite_stat1`,
	} {
		rows(t, c, q)
	}
	h, err = c.Health(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fk := healthCheck(h, "foreign-keys")
	if fk.Status != driver.HealthFail || len(fk.Items) != 1 || fk.Items[0].Name != "orders" || fk.Items[0].Detail != "1 row points at no row of customers" {
		t.Errorf("foreign keys %+v", fk)
	}
	ix := healthCheck(h, "fk-indexes")
	if ix.Status != driver.HealthWarning || ix.SQL != `CREATE INDEX "lines_order_id_idx" ON "lines" ("order_id");` {
		t.Errorf("fk indexes %+v", ix)
	}
	free := healthCheck(h, "free-space")
	if free.Status != driver.HealthWarning || free.SQL != "VACUUM;" {
		t.Errorf("free %+v", free)
	}
	if st := healthCheck(h, "statistics"); st.Status != driver.HealthWarning || st.SQL != "ANALYZE;" {
		t.Errorf("stats %+v", st)
	}
	// The scripts fix what they say.
	for _, q := range []string{ix.SQL, "VACUUM", "ANALYZE"} {
		rows(t, c, q)
	}
	h, _ = c.Health(ctx)
	for _, id := range []string{"fk-indexes", "free-space", "statistics"} {
		if got := healthCheck(h, id); got.Status != driver.HealthPass {
			t.Errorf("after fixing, %s: %s %q", id, got.Status, got.Detail)
		}
	}
	if h.Largest[0].Name != "lines" {
		t.Errorf("largest %v", fmt.Sprint(h.Largest))
	}
}

func TestCovered(t *testing.T) {
	leads := [][]string{{"a", "b"}, {"c"}}
	for cols, want := range map[string]bool{"a": true, "b,a": true, "b": false, "c": true, "c,a": false} {
		if covered(strings.Split(cols, ","), leads) != want {
			t.Errorf("%s", cols)
		}
	}
}
