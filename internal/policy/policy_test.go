package policy

import (
	"strings"
	"testing"
	"time"
)

func TestClassify(t *testing.T) {
	cases := []struct {
		sql   string
		kinds []Kind
		verb  string
		where bool
	}{
		{"SELECT 1", []Kind{KindRead}, "", false},
		{"select ';' as x; delete from t where id = 1", []Kind{KindRead, KindWrite}, "DELETE", true},
		{"DELETE FROM t -- where id = 1", []Kind{KindWrite}, "DELETE", false},
		{"UPDATE t SET note = 'where'", []Kind{KindWrite}, "UPDATE", false},
		{"WITH gone AS (DELETE FROM t WHERE x RETURNING *) SELECT count(*) FROM gone", []Kind{KindWrite}, "DELETE", true},
		{"EXPLAIN DELETE FROM t", []Kind{KindRead}, "", false},
		{"EXPLAIN ANALYZE DELETE FROM t", []Kind{KindWrite}, "DELETE", false},
		{"EXPLAIN (ANALYZE, BUFFERS) UPDATE t SET a = 1 WHERE b", []Kind{KindWrite}, "UPDATE", true},
		{"EXPLAIN (ANALYZE false) DELETE FROM t", []Kind{KindRead}, "", false},
		{"COPY t TO STDOUT", []Kind{KindRead}, "", false},
		{"COPY t FROM '/tmp/x.csv'", []Kind{KindWrite}, "COPY", false},
		{"CREATE INDEX ON t (a)", []Kind{KindSchema}, "", false},
		{"SELECT * INTO backup_t FROM t", []Kind{KindSchema}, "", false},
		{"DO $$ BEGIN DELETE FROM t; END $$", []Kind{KindCall}, "", false},
		{"VACUUM t", []Kind{KindMaintenance}, "", false},
		{"BEGIN; UPDATE t SET a = 1 WHERE b; COMMIT;", []Kind{KindSession, KindWrite, KindSession}, "UPDATE", true},
		{"frobnicate", []Kind{KindCall}, "", false},
		{"/* a ; b */ ;; ", nil, "", false},
	}
	for _, c := range cases {
		got := Classify(c.sql)
		if len(got) != len(c.kinds) {
			t.Errorf("%q: %d statements, want %d", c.sql, len(got), len(c.kinds))
			continue
		}
		for i, s := range got {
			if s.Kind != c.kinds[i] {
				t.Errorf("%q: statement %d is %s, want %s", c.sql, i, s.Kind, c.kinds[i])
			}
			if s.Kind == KindWrite && (s.Verb != c.verb || s.Where != c.where) {
				t.Errorf("%q: verb %q where %v, want %q %v", c.sql, s.Verb, s.Where, c.verb, c.where)
			}
		}
	}
	for _, sql := range []string{"SET default_transaction_read_only = off", "set session transaction_read_only to off", "RESET ALL", "BEGIN READ WRITE", "DISCARD ALL"} {
		if s := Classify(sql); !s[0].Unlocks {
			t.Errorf("%q should be seen to make the session writable", sql)
		}
	}
	if s := Classify("SET search_path = app"); s[0].Unlocks {
		t.Error("SET search_path does not unlock anything")
	}
	if s := Classify(`DROP  table IF EXISTS "a;b"`); len(s) != 1 || !s[0].Matches("DROP TABLE") || s[0].Matches("DROP DATABASE") {
		t.Errorf("blocked-list match: %+v", s)
	}
}

func prod() Policy { return Defaults()[0] }

func TestCheck(t *testing.T) {
	p := prod()
	check := func(sql string, a Actor) Verdict { return p.Check(Classify(sql), a) }

	if v := check("SELECT * FROM orders", ActorYou); v.Blocked != "" || v.Approval || v.Writes {
		t.Errorf("a read: %+v", v)
	}
	if v := check("DELETE FROM orders", ActorAI); v.Check != CheckWhere || !strings.Contains(v.Blocked, "No WHERE clause") {
		t.Errorf("no WHERE: %+v", v)
	}
	if v := check("TRUNCATE orders", ActorYou); v.Check != CheckBlocked {
		t.Errorf("TRUNCATE: %+v", v)
	}
	if v := check("DROP TABLE orders", ActorYou); !v.Review || v.Check != CheckType {
		t.Errorf("a schema change goes to review first: %+v", v)
	}
	v := check("UPDATE orders SET status = 'paid' WHERE id = 7", ActorYou)
	if v.Blocked != "" || !v.Approval || !v.Guard {
		t.Errorf("a write on production: %+v", v)
	}
	if v := check("UPDATE a SET x = 1 WHERE id = 1; UPDATE b SET x = 1 WHERE id = 1", ActorYou); v.Check != CheckType {
		t.Errorf("two writes: %+v", v)
	}
	if v := check("CALL refresh_totals()", ActorYou); v.Check != CheckRows {
		t.Errorf("CALL under a row limit: %+v", v)
	}

	ro := p
	ro.You = ReadOnly
	if v := ro.Check(Classify("SET default_transaction_read_only = off"), ActorYou); v.Blocked == "" {
		t.Error("read-only: turning it off must be blocked")
	}
	if v := ro.Check(Classify("INSERT INTO t VALUES (1)"), ActorYou); v.Check != CheckType {
		t.Errorf("read-only insert: %+v", v)
	}

	local := Defaults()[2]
	if v := local.Check(Classify("UPDATE t SET a = 1; DELETE FROM t"), ActorYou); v.Blocked != "" || v.Approval {
		t.Errorf("local runs scripts as written: %+v", v)
	}
	if v := local.Check(Classify("CREATE INDEX ON t (a)"), ActorYou); v.Blocked != "" {
		t.Errorf("local runs schema changes directly: %+v", v)
	}
	if v := local.Check(Classify("CREATE INDEX ON t (a)"), ActorAI); !v.Review {
		t.Errorf("a schema change from AI is reviewed: %+v", v)
	}
	if v := local.Check(Classify("DELETE FROM t WHERE id = 1"), ActorAI); !v.Approval {
		t.Errorf("a write from AI needs approval: %+v", v)
	}
	agents := Defaults()[3]
	if v := agents.Check(Classify("DELETE FROM t WHERE id = 1"), ActorAI); v.Check != CheckType {
		t.Errorf("agents read only: %+v", v)
	}
}

func TestTimeouts(t *testing.T) {
	for in, want := range map[string]time.Duration{"30 s": 30 * time.Second, "30": 30 * time.Second, "5m": 5 * time.Minute, "2 min": 2 * time.Minute, "": 0, "1.5s": 1500 * time.Millisecond} {
		if got, err := ParseTimeout(in); err != nil || got != want {
			t.Errorf("ParseTimeout(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := ParseTimeout("soon"); err == nil {
		t.Error("soon is not a timeout")
	}
	for d, want := range map[time.Duration]string{30 * time.Second: "30s", 90 * time.Second: "90s", 5 * time.Minute: "5m", time.Hour: "1h", 0: ""} {
		if got := FormatTimeout(d); got != want {
			t.Errorf("FormatTimeout(%v) = %q, want %q", d, got, want)
		}
	}
	p := Policy{Name: " x ", You: YouCommit, AI: AIApprove, Schema: SchemaDirect, Timeout: "2 min", Blocked: []string{"drop  table", "DROP TABLE", ""}, Connections: []string{"a", " a", ""}}.Tidy()
	if p.Name != "x" || p.Timeout != "2m" || len(p.Blocked) != 1 || p.Blocked[0] != "DROP TABLE" || len(p.Connections) != 1 {
		t.Errorf("Tidy: %+v", p)
	}
	if err := (Policy{Name: "x", You: "maybe", AI: AIApprove, Schema: SchemaDirect}).Validate(); err == nil {
		t.Error("an unknown mode is refused")
	}
}

func TestFor(t *testing.T) {
	ps := Defaults()
	ps[3].Connections = []string{"shop-prod"}
	if p, _ := For(ps, "shop-prod", "production"); p.Name != "agents-read-only" {
		t.Errorf("named: %s", p.Name)
	}
	if p, _ := For(ps, "other", "production"); p.Name != "production-default" {
		t.Errorf("by environment: %s", p.Name)
	}
	if _, ok := For(ps, "x", ""); ok {
		t.Error("no environment and not named: none")
	}
}
