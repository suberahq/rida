package backup

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func opts() Options {
	return Options{Data: true, Post: true, Privileges: true, Format: FormatCustom, Dir: "/tmp/b", FileName: "shop.dump"}
}

func TestDumpArgs(t *testing.T) {
	cases := []struct {
		name string
		edit func(*Options)
		want []string
		not  []string
	}{
		{"whole", func(*Options) {}, []string{"--format=custom"}, []string{"--schema-only", "--section=data", "--no-owner"}},
		{"structure only", func(o *Options) { o.Data = false }, []string{"--schema-only"}, []string{"--section=pre-data"}},
		{"no indexes", func(o *Options) { o.Post = false }, []string{"--section=pre-data", "--section=data"}, []string{"--schema-only"}},
		{"bare tables", func(o *Options) { o.Data, o.Post = false, false }, []string{"--section=pre-data"}, []string{"--section=data"}},
		{"no privileges", func(o *Options) { o.Privileges = false }, []string{"--no-owner", "--no-privileges"}, nil},
		{"folder", func(o *Options) { o.Format = FormatDirectory }, []string{"--format=directory", "--jobs=4"}, nil},
		{"tables", func(o *Options) { o.Tables = []string{"public.orders", "Sales.Order Items"} },
			[]string{"--table=public.orders", `--table="Sales"."Order Items"`}, nil},
		{"leave out", func(o *Options) { o.ExcludeData = []string{" sessions ", "", "audit_tmp_*"} },
			[]string{"--exclude-table-data=sessions", "--exclude-table-data=audit_tmp_*"}, nil},
		{"leave out without data", func(o *Options) { o.Data = false; o.ExcludeData = []string{"sessions"} },
			nil, []string{"--exclude-table-data=sessions"}},
	}
	for _, c := range cases {
		o := opts()
		c.edit(&o)
		got := DumpArgs(o, "out")
		for _, w := range c.want {
			if !slices.Contains(got, w) {
				t.Errorf("%s: %v lacks %s", c.name, got, w)
			}
		}
		for _, n := range c.not {
			if slices.Contains(got, n) {
				t.Errorf("%s: %v has %s", c.name, got, n)
			}
		}
		if got[len(got)-1] != "--file=out" || !slices.Contains(got, "--no-password") {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

func TestCommandHasNoPassword(t *testing.T) {
	o := opts()
	o.Roles = true
	tg := Target{Host: "db.example.com", Port: 6432, Database: "shop", User: "o'neil"}
	cmd := Command("pg_dump", tg, o)
	for _, w := range []string{"--host=db.example.com", "--port=6432", `'--username=o'\''neil'`, " shop", "pg_dumpall --roles-only --no-role-passwords", "--file=shop.roles.sql"} {
		if !strings.Contains(cmd, w) {
			t.Errorf("command lacks %q:\n%s", w, cmd)
		}
	}
	if strings.Contains(cmd, "--verbose") || strings.Contains(cmd, "--no-password") {
		t.Errorf("command keeps flags only Rida needs:\n%s", cmd)
	}
	for l := range strings.SplitSeq(cmd, "\n") {
		if len(l) > 80 {
			t.Errorf("line too long: %q", l)
		}
	}
}

func TestEnv(t *testing.T) {
	t.Setenv("PGHOST", "elsewhere")
	t.Setenv("PGPASSWORD", "old")
	env, err := Env(Target{SSLMode: "require", Options: map[string]string{"sslrootcert": "/ca.pem", "password": "x"}}, "secret")
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"PGSSLMODE=require", "PGSSLROOTCERT=/ca.pem", "PGPASSWORD=secret", "PGAPPNAME=rida-backup"} {
		if !slices.Contains(env, w) {
			t.Errorf("env lacks %s", w)
		}
	}
	for _, kv := range env {
		if kv == "PGHOST=elsewhere" || kv == "PGPASSWORD=old" || kv == "PGPASSWORD=x" {
			t.Errorf("env keeps %s", kv)
		}
	}
	if _, err := Env(Target{Options: map[string]string{"nonsense": "1"}}, ""); err == nil {
		t.Error("an unknown setting was passed")
	}
}

func TestCheck(t *testing.T) {
	for _, name := range []string{"", "../x.dump", "a/b.dump", ".hidden", "x.dump.partial", "x.dump.rida.json"} {
		o := opts()
		o.FileName = name
		if o.Check() == nil {
			t.Errorf("%q was taken", name)
		}
	}
	o := opts()
	o.Tables = []string{"orders"}
	if o.Check() == nil {
		t.Error("a table without a schema was taken")
	}
	if err := opts().Check(); err != nil {
		t.Error(err)
	}
}

func TestVersions(t *testing.T) {
	v, major, ok := ParseVersion("pg_dump (PostgreSQL) 16.4 (Homebrew)\n")
	if !ok || v != "16.4" || major != 16 {
		t.Errorf("%q %d %v", v, major, ok)
	}
	if _, major, _ := ParseVersion("pg_restore (PostgreSQL) 19beta1"); major != 19 {
		t.Errorf("beta read as %d", major)
	}
	if ServerMajor("160004") != 16 || ServerMajor("90624") != 9 || ServerMajor("x") != 0 {
		t.Error("server_version_num misread")
	}
	if TooOld("pg_dump", Tool{Path: "p", Version: "18.4", Major: 18}, 19) == "" {
		t.Error("an older pg_dump passed")
	}
	if TooOld("pg_dump", Tool{Path: "p", Version: "18.4", Major: 18}, 16) != "" {
		t.Error("a newer pg_dump failed")
	}
}

func TestParseTOC(t *testing.T) {
	out := `;
; Archive created at 2026-12-08 18:51:00 UTC
;     dbname: shop
;
215; 1259 16390 TABLE public orders rida
3412; 0 16390 TABLE DATA public orders rida
3300; 1255 16400 FUNCTION public order_total(bigint) rida
3250; 2606 16420 CONSTRAINT public orders orders_pkey rida
3260; 2606 16430 FK CONSTRAINT public order_items order_items_order_id_fkey rida
5; 2615 2200 SCHEMA - public pg_database_owner
`
	toc := ParseTOC(out)
	if len(toc) != 6 {
		t.Fatalf("%d entries: %+v", len(toc), toc)
	}
	want := []TOCEntry{
		{Kind: "TABLE", Schema: "public", Name: "orders", Owner: "rida"},
		{Kind: "TABLE DATA", Schema: "public", Name: "orders", Owner: "rida"},
		{Kind: "FUNCTION", Schema: "public", Name: "order_total(bigint)", Owner: "rida"},
		{Kind: "CONSTRAINT", Schema: "public", Name: "orders orders_pkey", Owner: "rida"},
		{Kind: "FK CONSTRAINT", Schema: "public", Name: "order_items order_items_order_id_fkey", Owner: "rida"},
		{Kind: "SCHEMA", Schema: "", Name: "public", Owner: "pg_database_owner"},
	}
	for i, w := range want {
		g := toc[i]
		if g.Kind != w.Kind || g.Schema != w.Schema || g.Name != w.Name || g.Owner != w.Owner || g.Line == "" {
			t.Errorf("%d: got %+v want %+v", i, g, w)
		}
	}
}

func TestListAndMeta(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	old := write("old.sql", "-- x\n"+plainEnd+"\n")
	_ = os.Chtimes(old, time.Now().Add(-48*time.Hour), time.Now().Add(-48*time.Hour))
	ours := write("new.dump", "PGDMP....")
	write("skip.txt", "x")
	write("half.dump.partial", "PGDMP")
	write("new.roles.sql", "CREATE ROLE x;")
	folder := filepath.Join(dir, "folder")
	_ = os.Mkdir(folder, 0o700)
	write("folder/toc.dat", "PGDMP")
	write("folder/3412.dat.gz", "12345")
	taken := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	if err := WriteMeta(ours, Meta{Connection: "shop-prod", Database: "shop", Taken: taken, Verified: VerifyPassed}); err != nil {
		t.Fatal(err)
	}
	list, err := List(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, b := range list {
		names = append(names, b.Name)
	}
	if strings.Join(names, ",") != "folder,new.dump,old.sql" {
		t.Fatalf("listed %v", names)
	}
	if list[0].Format != FormatDirectory || list[0].Size != 10 {
		t.Errorf("folder: %+v", list[0])
	}
	if list[1].Format != FormatCustom || list[1].Meta == nil || !list[1].Taken.Equal(taken) || list[1].Meta.Verified != VerifyPassed {
		t.Errorf("ours: %+v", list[1])
	}
	if list[2].Format != FormatPlain || list[2].Meta != nil || verifyPlain(old) != nil {
		t.Errorf("old: %+v", list[2])
	}
	if l, err := List(filepath.Join(dir, "missing")); err != nil || len(l) != 0 {
		t.Errorf("missing folder: %v %v", l, err)
	}
	if verifyPlain(write("cut.sql", "-- PostgreSQL database dump\nCREATE TABLE")) == nil {
		t.Error("a cut script passed")
	}
}

func TestFree(t *testing.T) {
	if n, ok := Free(filepath.Join(t.TempDir(), "not", "yet")); ok && n <= 0 {
		t.Errorf("free %d", n)
	}
}
