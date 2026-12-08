package postgres

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func TestSourceNames(t *testing.T) {
	rels, funcs := sourceNames(`
		-- orders in a comment is not a name: FROM ignored_table
		SELECT coalesce(sum(oi.quantity * p.price), 0), 'FROM quoted_table'
		FROM order_items oi JOIN Shop.Products p ON p.id = oi.product_id
		WHERE oi.order_id = p_order_id AND "Mixed"."Case" > shop.order_total (1)
		/* block FROM blocked */ $q$ FROM dollar $q$`)
	has := func(m map[string]map[string]bool, name, schema string) bool { return m[name][schema] }
	for _, c := range []struct {
		m            map[string]map[string]bool
		name, schema string
		want         bool
	}{
		{rels, "order_items", "", true},
		{rels, "products", "shop", true},
		{rels, "Case", "Mixed", true},
		{funcs, "order_total", "shop", true},
		{funcs, "sum", "", true},
		{funcs, "coalesce", "", true},
		{rels, "ignored_table", "", false},
		{rels, "quoted_table", "", false},
		{rels, "blocked", "", false},
		{rels, "dollar", "", false},
		{rels, "order_total", "shop", false},
	} {
		if got := has(c.m, c.name, c.schema); got != c.want {
			t.Errorf("%s.%s found = %v, want %v", c.schema, c.name, got, c.want)
		}
	}
}

func TestRoutine(t *testing.T) {
	if os.Getenv("RIDA_TEST_PG") != "1" {
		t.Skip("set RIDA_TEST_PG=1 to test against PostgreSQL")
	}
	c := open(t)
	ctx := context.Background()
	s := "rida_routine_test_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	exec := func(sql string) { t.Helper(); collect(t, mustQuery(t, c, strings.ReplaceAll(sql, "S.", s+"."))) }
	exec(`CREATE SCHEMA ` + s)
	t.Cleanup(func() { exec(`DROP SCHEMA ` + s + ` CASCADE`) })
	exec(`CREATE TABLE S.products (id bigint PRIMARY KEY, price numeric NOT NULL)`)
	exec(`CREATE TABLE S.orders (id bigint PRIMARY KEY, status text, updated_at timestamptz)`)
	exec(`CREATE TABLE S.order_items (order_id bigint REFERENCES S.orders, product_id bigint REFERENCES S.products, quantity int)`)
	exec(`INSERT INTO S.products VALUES (1, 10.50), (2, 3)`)
	exec(`INSERT INTO S.orders VALUES (7, 'paid', NULL)`)
	exec(`INSERT INTO S.order_items VALUES (7, 1, 2), (7, 2, 1)`)
	exec(`CREATE FUNCTION S.order_total(p_order_id int8) RETURNS numeric LANGUAGE sql STABLE SET search_path = ` + s + ` AS $$
		-- Sum of line items, before refunds.
		SELECT coalesce(sum(oi.quantity * p.price), 0)
		FROM order_items oi JOIN products p ON p.id = oi.product_id
		WHERE oi.order_id = p_order_id; $$`)
	exec(`CREATE FUNCTION S.order_total_atomic(p_order_id int8) RETURNS numeric LANGUAGE sql STABLE
		BEGIN ATOMIC SELECT S.order_total(p_order_id) FROM S.orders WHERE id = p_order_id; END`)
	exec(`CREATE FUNCTION S.big_orders(min_total numeric DEFAULT 0, lim int DEFAULT 10)
		RETURNS TABLE(id bigint, total numeric) LANGUAGE sql STABLE AS $$
		SELECT o.id, S.order_total(o.id) FROM S.orders o WHERE S.order_total(o.id) >= min_total LIMIT lim $$`)
	exec(`CREATE VIEW S.order_totals AS SELECT id, S.order_total(id) AS total FROM S.orders`)
	exec(`CREATE FUNCTION S.touch() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN NEW.updated_at := now(); RETURN NEW; END $$`)
	exec(`CREATE TRIGGER orders_touch BEFORE UPDATE ON S.orders FOR EACH ROW EXECUTE FUNCTION S.touch()`)
	exec(`CREATE FUNCTION S.mark_paid(p_id int8) RETURNS void LANGUAGE plpgsql AS $$
		BEGIN UPDATE S.orders SET status = 'paid' WHERE id = p_id; END $$`)
	exec(`CREATE PROCEDURE S.archive() LANGUAGE sql AS $$ DELETE FROM S.orders WHERE false $$`)
	exec(`CREATE FUNCTION S.first_of(a anyelement, b anyelement) RETURNS anyelement LANGUAGE sql AS 'SELECT a'`)
	exec(`CREATE FUNCTION S.slow() RETURNS int LANGUAGE sql AS 'SELECT 1 FROM pg_sleep(30)'`)
	exec(`REVOKE EXECUTE ON FUNCTION S.mark_paid(int8) FROM PUBLIC`)

	objs, err := c.Objects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	find := func(name string) driver.Object {
		t.Helper()
		for _, o := range objs {
			if o.Schema == s && o.Name == name {
				return o
			}
		}
		t.Fatalf("%s not listed", name)
		return driver.Object{}
	}
	refs := func(rs []driver.RoutineRef) string {
		var out []string
		for _, r := range rs {
			x := r.Kind + " " + r.Name
			if r.FromSource {
				x += " (source)"
			}
			out = append(out, x)
		}
		sort.Strings(out)
		return strings.Join(out, ", ")
	}

	total := find("order_total")
	info, err := c.Routine(ctx, total)
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Args) != 1 || info.Args[0] != (driver.RoutineArg{Name: "p_order_id", Type: "bigint", Mode: "in"}) ||
		info.Returns != "numeric" || info.Volatility != "stable" || info.Security != "invoker" || !info.Callable || info.Owner == "" {
		t.Errorf("order_total = %+v", info)
	}
	// Named in the source (comments and the argument aside), and recorded as used.
	if got, want := refs(info.DependsOn), "table order_items (source), table products (source)"; got != want {
		t.Errorf("order_total depends on %s, want %s", got, want)
	}
	if got, want := refs(info.UsedBy), "function big_orders (source), function order_total_atomic, view order_totals"; got != want {
		t.Errorf("order_total used by %s, want %s", got, want)
	}
	if len(info.Grants) == 0 || info.Grants[0].Grantee != "PUBLIC" || info.Grants[0].Privilege != "EXECUTE" {
		t.Errorf("default grants = %+v", info.Grants)
	}
	if info.Stats == nil && info.StatsNote == "" {
		t.Error("no stats and no note saying why")
	}

	atomic, err := c.Routine(ctx, find("order_total_atomic"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := refs(atomic.DependsOn), "function order_total, table orders"; got != want {
		t.Errorf("atomic depends on %s, want %s", got, want)
	}

	touch, err := c.Routine(ctx, find("touch"))
	if err != nil {
		t.Fatal(err)
	}
	if touch.Callable || refs(touch.UsedBy) != "trigger orders_touch" || !strings.Contains(touch.UsedBy[0].Detail, "BEFORE UPDATE ON "+s+".orders") {
		t.Errorf("touch = callable %v, used by %+v", touch.Callable, touch.UsedBy)
	}
	paid, err := c.Routine(ctx, find("mark_paid"))
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range paid.Grants {
		if g.Grantee == "PUBLIC" {
			t.Errorf("revoked grant still listed: %+v", paid.Grants)
		}
	}
	if refs(paid.DependsOn) != "table orders (source)" {
		t.Errorf("mark_paid depends on %s", refs(paid.DependsOn))
	}
	big, err := c.Routine(ctx, find("big_orders"))
	if err != nil {
		t.Fatal(err)
	}
	var modes []string
	for _, a := range big.Args {
		modes = append(modes, fmt.Sprintf("%s:%s:%v", a.Name, a.Mode, a.HasDefault))
	}
	if strings.Join(modes, " ") != "min_total:in:true lim:in:true id:table:false total:table:false" || big.Returns != "TABLE(id bigint, total numeric)" {
		t.Errorf("big_orders args %v, returns %q", modes, big.Returns)
	}
	for _, name := range []string{"archive", "first_of"} {
		r, err := c.Routine(ctx, find(name))
		if err != nil || r.Callable {
			t.Errorf("%s: callable %v, %v", name, r.Callable, err)
		}
	}

	// Trying functions.
	str := func(s string) *string { return &s }
	res, err := c.TryRoutine(ctx, total, []*string{str("7")}, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1 || *res.Rows[0][0] != "24.00" || res.Columns[0].Name != "order_total" || res.ElapsedMs <= 0 {
		t.Errorf("order_total(7) = %+v", res)
	}
	res, err = c.TryRoutine(ctx, total, []*string{nil}, 50)
	if err != nil || res.Rows[0][0] == nil || *res.Rows[0][0] != "0" {
		t.Errorf("order_total(NULL) = %+v, %v", res, err)
	}
	// Defaults apply to arguments left out at the end.
	res, err = c.TryRoutine(ctx, find("big_orders"), []*string{str("20"), nil}, 50)
	if err != nil || len(res.Rows) != 1 || len(res.Columns) != 2 || *res.Rows[0][1] != "24.00" {
		t.Errorf("big_orders(20) = %+v, %v", res, err)
	}
	res, err = c.TryRoutine(ctx, find("big_orders"), nil, 0)
	if err != nil || len(res.Rows) != 0 || !res.Truncated {
		t.Errorf("big_orders() with no rows kept = %+v, %v", res, err)
	}
	// Writes fail and nothing changes.
	if _, err := c.TryRoutine(ctx, find("mark_paid"), []*string{str("7")}, 50); err == nil || !strings.Contains(err.Error(), "read-only transaction") {
		t.Errorf("mark_paid in a read-only transaction: %v", err)
	}
	if _, err := c.TryRoutine(ctx, find("touch"), nil, 50); !errors.Is(err, driver.ErrNotCallable) {
		t.Errorf("trying a trigger function: %v", err)
	}
	if _, err := c.TryRoutine(ctx, total, []*string{str("not a number")}, 50); err == nil {
		t.Error("a bad argument was accepted")
	}
	start := time.Now()
	if _, err := c.TryRoutine(ctx, find("slow"), nil, 50); err == nil || time.Since(start) > 10*time.Second {
		t.Errorf("slow function: %v after %v, want a timeout after about 5s", err, time.Since(start))
	}
	// The connection is fine after all that, and outside a transaction.
	if _, err := c.TryRoutine(ctx, total, []*string{str("7")}, 50); err != nil {
		t.Errorf("after errors: %v", err)
	}
	collect(t, mustQuery(t, c, "BEGIN"))
	if _, err := c.TryRoutine(ctx, total, []*string{str("7")}, 50); !errors.Is(err, driver.ErrInTransaction) {
		t.Errorf("inside a transaction: %v", err)
	}
	collect(t, mustQuery(t, c, "ROLLBACK"))
}
