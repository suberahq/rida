package backup

import (
	"slices"
	"strings"
	"testing"
)

const sampleTOC = `;
; Archive created at 2026-12-09 06:03:27 UTC
;     dbname: shop
;     Dumped from database version: 16.4 (Debian 16.4-1)
;     Dumped by pg_dump version: 16.4
;
5; 2615 51803 SCHEMA - public rida
6; 2615 51804 SCHEMA - audit rida
7; 3079 51805 EXTENSION - pg_trgm
3599; 0 0 COMMENT - EXTENSION pg_trgm
230; 1259 51837 TABLE public orders rida
241; 1259 51959 VIEW public big_orders rida
226; 1259 51805 TABLE public customers rida
229; 1259 51836 SEQUENCE public orders_id_seq rida
250; 1259 51990 SEQUENCE OWNED BY public orders_id_seq rida
260; 1259 52000 MATERIALIZED VIEW public order_days rida
3581; 0 51805 TABLE DATA public customers rida
3585; 0 51837 TABLE DATA public orders rida
3604; 0 0 SEQUENCE SET public orders_id_seq rida
3610; 0 0 MATERIALIZED VIEW DATA public order_days rida
3407; 2606 51854 CONSTRAINT public orders orders_pkey rida
3405; 1259 51860 INDEX public orders_customer_id_idx rida
3418; 2606 51855 FK CONSTRAINT public orders orders_customer_id_fkey rida
3700; 0 0 ACL public TABLE orders rida
`

const sampleDeps = `--
-- TOC entry 230 (class 1259 OID 51837)
-- Dependencies: 5
-- Name: orders; Type: TABLE; Schema: public; Owner: rida
--
-- TOC entry 241 (class 1259 OID 51959)
-- Dependencies: 230 230 5
-- TOC entry 229 (class 1259 OID 51836)
-- Dependencies: 230 5
-- TOC entry 250 (class 1259 OID 51990)
-- Dependencies: 229 230
-- TOC entry 260 (class 1259 OID 52000)
-- Dependencies: 241
-- TOC entry 3599 (class 0 OID 0)
-- Dependencies: 7
-- TOC entry 3407 (class 2606 OID 51854)
-- Dependencies: 230
-- TOC entry 3405 (class 1259 OID 51860)
-- Dependencies: 230
-- TOC entry 3418 (class 2606 OID 51855)
-- Dependencies: 230 226
-- TOC entry 3700 (class 0 OID 0)
-- Dependencies: 230
GRANT SELECT ON TABLE public.orders TO app_worker;
GRANT ALL ON TABLE public.customers TO "Report Reader", PUBLIC WITH GRANT OPTION;
GRANT USAGE ON SCHEMA public TO PUBLIC;
`

func sampleEntries(t *testing.T) []TOCEntry {
	t.Helper()
	entries := ParseTOC(sampleTOC)
	deps, grantees := ParseDeps(strings.NewReader(sampleDeps))
	for i := range entries {
		entries[i].Deps = deps[entries[i].ID]
	}
	if want := []string{"app_worker", "Report Reader"}; !slices.Equal(grantees, want) {
		t.Fatalf("grantees = %q, want %q", grantees, want)
	}
	return entries
}

func TestParseTOCKinds(t *testing.T) {
	entries := sampleEntries(t)
	got := map[int]TOCEntry{}
	for _, e := range entries {
		got[e.ID] = e
	}
	for id, want := range map[int][3]string{
		250:  {"SEQUENCE OWNED BY", "public", "orders_id_seq"},
		3610: {"MATERIALIZED VIEW DATA", "public", "order_days"},
		3418: {"FK CONSTRAINT", "public", "orders orders_customer_id_fkey"},
		7:    {"EXTENSION", "", "pg_trgm"},
	} {
		e := got[id]
		if e.Kind != want[0] || e.Schema != want[1] || e.Name != want[2] {
			t.Errorf("entry %d = %q %q %q, want %q", id, e.Kind, e.Schema, e.Name, want)
		}
	}
	if d := got[241].Deps; !slices.Equal(d, []int{230, 5}) {
		t.Errorf("deps of 241 = %v, want deduplicated [230 5]", d)
	}
	if v := firstMatch(dumpedFromRe, sampleTOC); v != "16.4" {
		t.Errorf("dumped from = %q", v)
	}
}

func ids(es []TOCEntry) []int {
	var out []int
	for _, e := range es {
		out = append(out, e.ID)
	}
	return out
}

func TestChosen(t *testing.T) {
	entries := sampleEntries(t)
	all, cut := Chosen(entries, nil, Existing{})
	if cut || len(all) != len(entries) {
		t.Fatalf("nothing skipped: cut = %v, %d of %d", cut, len(all), len(entries))
	}

	// Leaving out orders leaves out what needs it, down the chain: the
	// view, the materialized view on the view, the sequence and its data,
	// the constraints, the index, the grant. customers stays.
	got, cut := Chosen(entries, []string{"public.orders"}, Existing{})
	if !cut {
		t.Fatal("cut = false")
	}
	for _, id := range []int{230, 241, 260, 3610, 229, 250, 3604, 3585, 3407, 3405, 3418, 3700} {
		if slices.Contains(ids(got), id) {
			t.Errorf("entry %d is still chosen", id)
		}
	}
	for _, id := range []int{5, 6, 7, 3599, 226, 3581} {
		if !slices.Contains(ids(got), id) {
			t.Errorf("entry %d was left out", id)
		}
	}

	// Into a database that has them, schemas and extensions are left
	// alone, and so is the extension's comment.
	got, _ = Chosen(entries, nil, Existing{Schemas: []string{"public"}, Extensions: []string{"pg_trgm"}})
	for _, id := range []int{5, 7, 3599} {
		if slices.Contains(ids(got), id) {
			t.Errorf("entry %d is chosen, though the database has it", id)
		}
	}
	if !slices.Contains(ids(got), 6) || !slices.Contains(ids(got), 230) {
		t.Error("audit schema or orders left out")
	}
	if list := UseList(got); !strings.Contains(list, "230; 1259 51837 TABLE public orders rida\n") {
		t.Errorf("use list misses orders:\n%s", list)
	}
}

func TestSteps(t *testing.T) {
	entries := sampleEntries(t)
	all := Steps(entries, RestoreOptions{Data: true, Post: true})
	noData := Steps(entries, RestoreOptions{Post: true})
	noPost := Steps(entries, RestoreOptions{Data: true})
	if all != len(entries) || noData != all-3 || noPost != all-4 {
		t.Errorf("steps all=%d noData=%d noPost=%d of %d", all, noData, noPost, len(entries))
	}
}

func TestRestoreCheck(t *testing.T) {
	ok := RestoreOptions{Path: "/b/shop.dump", Into: IntoNew, Database: "shop_restore_1206", Jobs: 4}
	if err := ok.Check("shop"); err != nil {
		t.Fatal(err)
	}
	for name, o := range map[string]RestoreOptions{
		"no path":        {Into: IntoNew, Database: "x"},
		"no name":        {Path: "p", Into: IntoNew},
		"same name":      {Path: "p", Into: IntoNew, Database: "shop"},
		"odd name":       {Path: "p", Into: IntoNew, Database: "a=b"},
		"long name":      {Path: "p", Into: IntoNew, Database: strings.Repeat("a", 64)},
		"not confirmed":  {Path: "p", Into: IntoCurrent, Database: "sho"},
		"unknown target": {Path: "p", Into: "elsewhere", Database: "x"},
		"too many jobs":  {Path: "p", Into: IntoNew, Database: "x", Jobs: 99},
	} {
		if err := o.Check("shop"); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if err := (RestoreOptions{Path: "p", Into: IntoCurrent, Database: "shop"}).Check("shop"); err != nil {
		t.Errorf("confirmed: %v", err)
	}
}

func TestRestoreArgs(t *testing.T) {
	o := RestoreOptions{Path: "/b/shop.dump", Into: IntoNew, Database: "shop_r", Data: true, Post: true, Jobs: 4}
	got := strings.Join(RestoreArgs(o, ""), " ")
	if got != "--dbname=shop_r --jobs=4 --no-owner --no-privileges --verbose --no-password" {
		t.Errorf("new: %s", got)
	}
	o.Into, o.Database, o.Privileges, o.Data = IntoCurrent, "shop", true, false
	got = strings.Join(RestoreArgs(o, "/tmp/x.list"), " ")
	if got != "--dbname=shop --clean --if-exists --single-transaction --section=pre-data --section=post-data --use-list=/tmp/x.list --verbose --no-password" {
		t.Errorf("current: %s", got)
	}
	if a := dbArg("we=ird"); a != `dbname='we=ird'` {
		t.Errorf("dbArg = %s", a)
	}
}

func TestRestoreCommand(t *testing.T) {
	tg := Target{Host: "db.internal", Port: 5432, Database: "shop", User: "sami"}
	o := RestoreOptions{Path: "/b/shop_2026-12-06_1742.dump", Into: IntoNew, Database: "shop_restore_1206", Data: true, Post: true, Jobs: 4}
	got := RestoreCommand(tg, o, FormatCustom, true, []string{"audit"})
	for _, want := range []string{"createdb --host=db.internal", "--maintenance-db=shop", "shop_restore_1206\npsql --dbname=shop_restore_1206", "--set=ON_ERROR_STOP=1", `'--command=CREATE SCHEMA IF NOT EXISTS "audit";'`, "pg_restore --dbname=shop_restore_1206", "--use-list=" + ListFileShown, "/b/shop_2026-12-06_1742.dump"} {
		if !strings.Contains(got, want) {
			t.Errorf("command misses %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "--verbose") || strings.Contains(got, "--no-password") {
		t.Errorf("command keeps noise:\n%s", got)
	}
	for l := range strings.SplitSeq(got, "\n") {
		if len(l) > restoreWidth && !strings.Contains(l, "/b/") && !strings.Contains(l, "CREATE SCHEMA") {
			t.Errorf("line too long: %q", l)
		}
	}
	o.Into, o.Database, o.Path = IntoCurrent, "shop", "/b/shop.sql"
	got = RestoreCommand(tg, o, FormatPlain, false, nil)
	if strings.Contains(got, "createdb") || !strings.Contains(got, "psql --dbname=shop") || !strings.Contains(got, "ON_ERROR_STOP=1") {
		t.Errorf("plain:\n%s", got)
	}
}

func TestSplitRoles(t *testing.T) {
	got := splitRoles(`a, "B ""c""", d`)
	if want := []string{"a", `B "c"`, "d"}; !slices.Equal(got, want) {
		t.Errorf("splitRoles = %q, want %q", got, want)
	}
}

func TestPGOptions(t *testing.T) {
	env := addPGOptions([]string{"A=1", "PGOPTIONS=-c search_path=x"}, "-c lock_timeout=30s")
	if env[1] != "PGOPTIONS=-c search_path=x -c lock_timeout=30s" {
		t.Errorf("env = %q", env)
	}
	env = setEnv(addPGOptions([]string{"PGAPPNAME=rida-backup"}, "-c a=b"), "PGAPPNAME", "rida-restore")
	if !slices.Equal(env, []string{"PGOPTIONS=-c a=b", "PGAPPNAME=rida-restore"}) {
		t.Errorf("env = %q", env)
	}
}

func TestMissingSchemas(t *testing.T) {
	entries := ParseTOC(`1; 1259 1 TABLE sales orders rida
2; 1259 2 TABLE public customers rida
3; 2615 3 SCHEMA - audit rida
4; 1259 4 TABLE audit log rida
5; 1259 5 VIEW reports daily rida
`)
	if got := MissingSchemas(entries, nil); !slices.Equal(got, []string{"sales", "reports"}) {
		t.Errorf("missing = %q", got)
	}
	if got := MissingSchemas(entries, []string{"sales"}); !slices.Equal(got, []string{"reports"}) {
		t.Errorf("missing with sales there = %q", got)
	}
	if got := schemaSQL([]string{`we"ird`}); got != `CREATE SCHEMA IF NOT EXISTS "we""ird";` {
		t.Errorf("sql = %s", got)
	}
}
