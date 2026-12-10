package mysql

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/suberahq/rida/internal/driver"
)

func TestHealth(t *testing.T) {
	c, db := shop(t)
	ctx := context.Background()
	for _, q := range []string{
		"CREATE TABLE tiny (id TINYINT AUTO_INCREMENT PRIMARY KEY, v INT) AUTO_INCREMENT = 120",
		"INSERT INTO tiny (v) VALUES (1)",
		"CREATE TABLE big (id INT AUTO_INCREMENT PRIMARY KEY, v INT NOT NULL)",
		"SET SESSION cte_max_recursion_depth = 20000",
		"INSERT INTO big (v) WITH RECURSIVE n (i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 12000) SELECT i FROM n",
		"ANALYZE TABLE big",
	} {
		all(t, c, q)
	}
	for i := 0; i < 60; i++ {
		all(t, c, fmt.Sprintf("SELECT id FROM big WHERE v = %d", i))
	}
	h, err := c.Health(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h.Engine != "MySQL" && h.Engine != "MariaDB" || h.DatabaseBytes <= 0 || h.MaxConnections <= 0 || h.StatsSinceMs <= 0 ||
		h.CacheHit < 0 || h.CacheHit > 1 || h.Connections < 0 {
		t.Errorf("figures %+v", h)
	}
	checks := map[string]driver.HealthCheck{}
	for _, ch := range h.Checks {
		checks[ch.ID] = ch
		if ch.Status == "" || ch.Detail == "" || ch.About == "" {
			t.Errorf("check %+v", ch)
		}
	}
	for _, id := range []string{"slow-queries", "idle-transactions", "unused-indexes", "missing-indexes", "auto-increment", "replication", "connections"} {
		if _, ok := checks[id]; !ok {
			t.Errorf("no %s check", id)
		}
	}
	for id, ch := range checks {
		if ch.Status == driver.HealthSkipped && strings.HasPrefix(ch.Detail, "Could not run") {
			t.Errorf("%s: %s", id, ch.Detail)
		}
	}
	ai := checks["auto-increment"]
	if ai.Status != driver.HealthFail || len(ai.Items) == 0 || ai.Items[0].Name != "tiny" || ai.Items[0].Schema != db ||
		!strings.Contains(ai.SQL, "MODIFY `id` SMALLINT UNSIGNED NOT NULL AUTO_INCREMENT") {
		t.Errorf("auto-increment %+v", ai)
	}
	mi := checks["missing-indexes"]
	var found bool
	for _, it := range mi.Items {
		found = found || it.Schema == db && it.Name == "big"
	}
	if mi.Status != driver.HealthWarning || !found {
		t.Errorf("missing indexes %+v", mi)
	}
	if ui := checks["unused-indexes"]; ui.Status == driver.HealthWarning {
		for _, it := range ui.Items {
			if it.Schema == db && (it.Name == "PRIMARY" || it.Name == "email") {
				t.Errorf("a key as unused: %+v", it)
			}
		}
	}
	var biggest bool
	for _, l := range h.Largest {
		biggest = biggest || l.Schema == db && l.Name == "big" && l.Bytes > 0
	}
	if !biggest {
		t.Errorf("largest %+v", h.Largest)
	}
}
