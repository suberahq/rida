package backup

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Runs against PostgreSQL with RIDA_TEST_PG=1, with the connection
// variables of internal/driver/postgres. It needs a pg_dump at least as
// new as the server, on PATH or in RIDA_PG_BIN; otherwise it skips.
func pgTarget(t *testing.T) (Target, string) {
	t.Helper()
	if os.Getenv("RIDA_TEST_PG") != "1" {
		t.Skip("set RIDA_TEST_PG=1 to run against PostgreSQL")
	}
	env := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return def
	}
	port, _ := strconv.Atoi(env("RIDA_TEST_PG_PORT", "5432"))
	return Target{
		Host: env("RIDA_TEST_PG_HOST", "localhost"), Port: port, SSLMode: "disable",
		Database: env("RIDA_TEST_PG_DATABASE", "rida"), User: env("RIDA_TEST_PG_USER", "rida"),
	}, env("RIDA_TEST_PG_PASSWORD", "rida")
}

func TestBackupRoundTrip(t *testing.T) {
	target, password := pgTarget(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	tools := Find(ctx, Dirs(), 0)
	if tools.Dump.Path == "" {
		t.Skip("no pg_dump on this computer")
	}
	dir := t.TempDir()
	job := Job{Tools: tools, Target: target, Password: password, Options: Options{
		Data: false, Post: true, Privileges: true, Format: FormatCustom, Dir: dir, FileName: "structure.dump", Verify: true,
	}, Meta: Meta{Connection: "test", Database: target.Database}}

	var saw []Stage
	res, err := Run(ctx, job, func(p Progress) { saw = append(saw, p.Stage) })
	if err != nil && strings.Contains(err.Error(), "version mismatch") {
		t.Skipf("pg_dump %s is older than the server", tools.Dump.Version)
	}
	if err != nil {
		t.Fatal(err)
	}
	if res.Warning != "" || res.Info.Meta == nil || res.Info.Meta.Verified != VerifyPassed || res.Info.Meta.Entries == 0 {
		t.Fatalf("result %+v %+v", res, res.Info.Meta)
	}
	if len(saw) == 0 || saw[len(saw)-1] != StageVerifying {
		t.Errorf("stages %v", saw)
	}
	list, err := List(dir)
	if err != nil || len(list) != 1 || list[0].Format != FormatCustom || list[0].Meta.Connection != "test" {
		t.Fatalf("list %+v %v", list, err)
	}
	if _, err := os.Stat(MetaPath(res.Info.Path)); err != nil {
		t.Error(err)
	}

	// The same name again is refused, not overwritten.
	if _, err := Run(ctx, job, func(Progress) {}); !errors.Is(err, ErrExists) {
		t.Errorf("again: %v", err)
	}

	// A wrong password fails with pg_dump's words, without the password,
	// and leaves no file behind.
	job.Password = "not-the-password-x7"
	job.Options.FileName = "bad.dump"
	_, err = Run(ctx, job, func(Progress) {})
	switch {
	case err == nil:
		// The server trusts this login, so any password does.
		t.Log("the server did not ask for a password")
		_ = os.Remove(dir + "/bad.dump")
		_ = os.Remove(MetaPath(dir + "/bad.dump"))
	case strings.Contains(err.Error(), job.Password):
		t.Errorf("the error shows the password: %v", err)
	default:
		if _, serr := os.Stat(dir + "/bad.dump"); serr == nil {
			t.Error("a failed backup left a file")
		}
	}
	if _, serr := os.Stat(dir + "/bad.dump" + partSuffix); serr == nil {
		t.Error("a failed backup left a partial file")
	}

	// Stopping removes what was written.
	job.Password = password
	job.Options.FileName = "stopped.sql"
	job.Options.Format = FormatPlain
	stop, cancelStop := context.WithCancel(ctx)
	cancelStop()
	if _, err := Run(stop, job, func(Progress) {}); !errors.Is(err, ErrCancelled) {
		t.Errorf("stopped: %v", err)
	}
	if l, _ := List(dir); len(l) != 1 {
		t.Errorf("after stop %d backups", len(l))
	}
}

// psqlRun runs sql in database with psql and returns what it prints.
func psqlRun(t *testing.T, ctx context.Context, tools Tools, target Target, password, database, sql string) string {
	t.Helper()
	env, err := Env(target, password)
	if err != nil {
		t.Fatal(err)
	}
	args := append(ConnArgs(target), "--no-psqlrc", "--no-align", "--tuples-only", "--set=ON_ERROR_STOP=1", "--dbname="+database, "--command="+sql)
	cmd := exec.CommandContext(ctx, tools.Psql.Path, args...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("psql: %v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestRestoreRoundTrip(t *testing.T) {
	target, password := pgTarget(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	tools := Find(ctx, Dirs(), 0)
	if tools.Dump.Path == "" || tools.Restore.Path == "" || tools.Psql.Path == "" || tools.Createdb.Path == "" || tools.Dropdb.Path == "" {
		t.Skip("the PostgreSQL client tools are not all on this computer")
	}
	psql := func(db, sql string) string { return psqlRun(t, ctx, tools, target, password, db, sql) }
	cleanup := func(sql string) {
		t.Cleanup(func() { psqlRun(t, context.Background(), tools, target, password, target.Database, sql) })
	}
	psql(target.Database, `DROP SCHEMA IF EXISTS rida_restore_test CASCADE;
		CREATE SCHEMA rida_restore_test;
		CREATE TABLE rida_restore_test.a (id int PRIMARY KEY);
		CREATE TABLE rida_restore_test.b (id int PRIMARY KEY, a_id int REFERENCES rida_restore_test.a);
		CREATE VIEW rida_restore_test.b_view AS SELECT * FROM rida_restore_test.b;
		INSERT INTO rida_restore_test.a SELECT generate_series(1, 50);
		INSERT INTO rida_restore_test.b SELECT g, g FROM generate_series(1, 20) g;`)
	cleanup("DROP SCHEMA IF EXISTS rida_restore_test CASCADE")

	dir := t.TempDir()
	res, err := Run(ctx, Job{Tools: tools, Target: target, Password: password, Options: Options{
		Tables: []string{"rida_restore_test.a", "rida_restore_test.b"}, Data: true, Post: true,
		Format: FormatCustom, Dir: dir, FileName: "ab.dump",
	}}, func(Progress) {})
	if err != nil && strings.Contains(err.Error(), "version mismatch") {
		t.Skipf("pg_dump %s is older than the server", tools.Dump.Version)
	}
	if err != nil {
		t.Fatal(err)
	}
	a, err := ReadArchive(ctx, tools, res.Info.Path)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Tables) != 2 || !a.Tables[0].Data || a.DumpedBy == "" || !slices.Contains(a.Roles, target.User) {
		t.Fatalf("archive %+v", a)
	}

	// Into a new database, leaving out b: a and its rows come back, b and
	// the view on it do not.
	name := "rida_restore_test_" + strconv.FormatInt(time.Now().UnixNano()%1e9, 10)
	cleanup("DROP DATABASE IF EXISTS " + name)
	var stages []Stage
	job := RestoreJob{Tools: tools, Target: target, Password: password, Archive: a, ServerMajor: 13, Options: RestoreOptions{
		Path: res.Info.Path, Into: IntoNew, Database: name, Skip: []string{"rida_restore_test.b"},
		Data: true, Post: true, Jobs: 2,
	}}
	r, err := Restore(ctx, job, func(p Progress) { stages = append(stages, p.Stage) })
	if err != nil || r.Errors != 0 {
		t.Fatalf("restore: %+v %v", r, err)
	}
	if got := psql(name, "SELECT count(*) FROM rida_restore_test.a"); got != "50" {
		t.Errorf("a has %s rows", got)
	}
	if got := psql(name, "SELECT count(*) FROM pg_class WHERE relname IN ('b', 'b_view')"); got != "0" {
		t.Errorf("b or its view came back: %s", got)
	}
	if !slices.Contains(stages, StageCreating) || !slices.Contains(stages, StageRestoring) {
		t.Errorf("stages %v", stages)
	}

	// The same name again fails at createdb, and the database that is
	// there stays.
	if _, err := Restore(ctx, job, func(Progress) {}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("again: %v", err)
	}
	if got := psql(name, "SELECT count(*) FROM rida_restore_test.a"); got != "50" {
		t.Errorf("after a second try a has %s rows", got)
	}

	// Into the current database: a's rows changed since are put back,
	// in one transaction.
	psql(target.Database, "DELETE FROM rida_restore_test.b; DELETE FROM rida_restore_test.a WHERE id > 10")
	job.Options = RestoreOptions{Path: res.Info.Path, Into: IntoCurrent, Database: target.Database, Data: true, Post: true}
	job.Existing = Existing{Schemas: []string{"public", "rida_restore_test"}}
	counts := func() string {
		return psql(target.Database, "SELECT (SELECT count(*) FROM rida_restore_test.a) || ' ' || (SELECT count(*) FROM rida_restore_test.b)")
	}
	// The view on b is not in the backup and stops b being replaced, so
	// nothing changes.
	if _, err := Restore(ctx, job, func(Progress) {}); err == nil || !strings.Contains(err.Error(), "b_view") {
		t.Errorf("with a view in the way: %v", err)
	}
	if got := counts(); got != "10 0" {
		t.Errorf("a failed restore changed rows: %s", got)
	}
	psql(target.Database, "DROP VIEW rida_restore_test.b_view")
	if _, err := Restore(ctx, job, func(Progress) {}); err != nil {
		t.Fatal(err)
	}
	if got := counts(); got != "50 20" {
		t.Errorf("after restoring into the current database: %s", got)
	}

	// A restore into a new database that fails drops the database it made.
	bad := name + "_bad"
	job.Options = RestoreOptions{Path: res.Info.Path, Into: IntoNew, Database: bad, Data: true, Post: true}
	job.Archive.Info.Format = FormatPlain // psql cannot run an archive
	if _, err := Restore(ctx, job, func(Progress) {}); err == nil {
		t.Fatal("a broken restore succeeded")
	}
	if got := psql(target.Database, "SELECT count(*) FROM pg_database WHERE datname = '"+bad+"'"); got != "0" {
		t.Errorf("the failed restore left its database")
	}
}
