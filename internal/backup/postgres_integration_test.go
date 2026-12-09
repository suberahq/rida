package backup

import (
	"context"
	"errors"
	"os"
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
