package mssql

import (
	"context"
	"strings"
	"testing"

	"github.com/suberahq/rida/internal/driver"
)

func TestHealth(t *testing.T) {
	c, db := shop(t)
	ctx := context.Background()
	for _, q := range []string{
		"CREATE TABLE dbo.tiny (id TINYINT IDENTITY(240, 1) PRIMARY KEY, v INT)",
		"INSERT INTO dbo.tiny (v) VALUES (1)",
		"CREATE TABLE dbo.big (id INT IDENTITY PRIMARY KEY, v INT NOT NULL, w INT NOT NULL)",
		"INSERT INTO dbo.big (v, w) SELECT TOP (20000) ROW_NUMBER() OVER (ORDER BY (SELECT NULL)), 1 FROM sys.all_objects a CROSS JOIN sys.all_objects b",
	} {
		all(t, c, q)
	}
	// A trivial plan records no missing index; a join is planned in full.
	for i := 0; i < 15; i++ {
		all(t, c, "SELECT b.w, t.id FROM dbo.big b JOIN dbo.tiny t ON t.v = b.w WHERE b.v = @p1", i)
	}
	h, err := c.Health(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h.Engine != "SQL Server" || h.DatabaseBytes <= 0 || h.MaxConnections <= 0 || h.StatsSinceMs <= 0 ||
		h.CacheHit < 0 || h.CacheHit > 1 || h.Connections < 0 {
		t.Errorf("figures %+v", h)
	}
	checks := map[string]driver.HealthCheck{}
	for _, ch := range h.Checks {
		checks[ch.ID] = ch
		if ch.Status == "" || ch.Detail == "" || ch.About == "" {
			t.Errorf("check %+v", ch)
		}
		if ch.Status == driver.HealthSkipped && strings.HasPrefix(ch.Detail, "Could not run") {
			t.Errorf("%s: %s", ch.ID, ch.Detail)
		}
	}
	for _, id := range []string{"slow-queries", "idle-transactions", "unused-indexes", "missing-indexes", "identity", "log-space", "connections"} {
		if _, ok := checks[id]; !ok {
			t.Errorf("no %s check", id)
		}
	}
	id := checks["identity"]
	if id.Status != driver.HealthFail || len(id.Items) == 0 || id.Items[0].Name != "tiny" || id.Items[0].Schema != "dbo" ||
		!strings.Contains(id.SQL, "ALTER TABLE [dbo].[tiny] ALTER COLUMN [id] SMALLINT NOT NULL") {
		t.Errorf("identity %+v", id)
	}
	mi := checks["missing-indexes"]
	// SQL Server also wants an index on v alone, which the one on v and w covers.
	if mi.Status != driver.HealthWarning || len(mi.Items) != 1 || mi.Items[0].Name != "big" ||
		!strings.Contains(mi.SQL, "CREATE INDEX [big_v_w] ON [dbo].[big] ([v], [w]);") || strings.Contains(mi.SQL, "[big_v]") {
		t.Errorf("missing indexes %+v", mi)
	}
	if ui := checks["unused-indexes"]; ui.Status == driver.HealthWarning {
		for _, it := range ui.Items {
			if strings.Contains(it.Name, "PK") || it.Name == "customers_email" {
				t.Errorf("a key as unused: %+v", it)
			}
		}
	}
	if len(h.Largest) == 0 || h.Largest[0].Name != "big" {
		t.Errorf("largest %+v in %s", h.Largest, db)
	}
}

func TestBracketList(t *testing.T) {
	got := bracketList("[a], [b c], [d]]e]")
	if strings.Join(got, "|") != "a|b c|d]e" {
		t.Errorf("%q", got)
	}
	if bracketList("") != nil {
		t.Error("empty")
	}
}
