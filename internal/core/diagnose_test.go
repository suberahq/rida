package core_test

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	_ "github.com/suberahq/rida/internal/driver/postgres"
)

func states(t core.ConnTest) string {
	var s []string
	for _, st := range t.Steps {
		s = append(s, string(st.State))
	}
	return strings.Join(s, ",")
}

func TestDiagnoseRefused(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()

	m := core.NewManager(core.Options{SpoolDir: t.TempDir()})
	var seen int
	res, err := m.Diagnose(context.Background(), "postgres", driver.ConnConfig{Host: "127.0.0.1", Port: port, User: "rida"},
		func([]core.TestStep) { seen++ })
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || states(res) != "skipped,failed,notReached,notReached" || res.Steps[1].Detail != "Refused" {
		t.Errorf("steps %+v", res.Steps)
	}
	if res.Advice == nil || !strings.Contains(res.Advice.Title, "Nothing is listening") {
		t.Errorf("advice %+v", res.Advice)
	}
	if seen < 3 {
		t.Errorf("reported %d times", seen)
	}
}

// tlsDeclined answers PostgreSQL's TLS request with N, then hangs up.
func tlsDeclined(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 8)
			if _, err := io.ReadFull(c, buf); err == nil {
				_, _ = c.Write([]byte("N"))
			}
			_ = c.Close()
		}
	}()
	return l.Addr().(*net.TCPAddr).Port
}

func TestDiagnoseTLS(t *testing.T) {
	port := tlsDeclined(t)
	m := core.NewManager(core.Options{SpoolDir: t.TempDir()})
	ctx := context.Background()

	res, err := m.Diagnose(ctx, "postgres", driver.ConnConfig{Host: "127.0.0.1", Port: port, User: "rida", TLS: driver.TLSRequire}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if states(res) != "skipped,done,failed,notReached" || res.Advice == nil || res.Advice.Fix != driver.FixTLSPrefer {
		t.Errorf("require: %+v, %+v", res.Steps, res.Advice)
	}

	// When TLS is only preferred, a refusal is a warning and the login goes on.
	res, err = m.Diagnose(ctx, "postgres", driver.ConnConfig{Host: "127.0.0.1", Port: port, User: "rida"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if states(res) != "skipped,done,warn,failed" || res.Advice == nil {
		t.Errorf("prefer: %+v, %+v", res.Steps, res.Advice)
	}
}

func TestDiagnoseNoSuchHost(t *testing.T) {
	m := core.NewManager(core.Options{SpoolDir: t.TempDir()})
	res, err := m.Diagnose(context.Background(), "postgres", driver.ConnConfig{Host: "rida-no-such-host.invalid", User: "rida"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Steps[0].State != core.StepFailed || res.Advice == nil || res.Advice.Title != "No host has this name" {
		t.Errorf("%+v, %+v", res.Steps, res.Advice)
	}
}

func TestDiagnoseFromPostgres(t *testing.T) {
	cfg := pgConfig(t)
	m := core.NewManager(core.Options{SpoolDir: t.TempDir()})
	ctx := context.Background()
	res, err := m.Diagnose(ctx, "postgres", cfg, nil)
	if err != nil || !res.OK || res.ServerVersion == "" || res.Advice != nil {
		t.Fatalf("%+v, %v", res, err)
	}

	bad := cfg
	bad.Password = "not-the-password"
	if res, _ := m.Diagnose(ctx, "postgres", bad, nil); res.OK || res.Advice == nil || !strings.HasPrefix(res.Advice.Title, "Wrong password") {
		t.Errorf("wrong password: %+v", res.Advice)
	}
	bad = cfg
	bad.Database = "rida_no_such_database"
	if res, _ := m.Diagnose(ctx, "postgres", bad, nil); res.Advice == nil || res.Advice.Title != "There is no database rida_no_such_database" {
		t.Errorf("no database: %+v", res.Advice)
	}
}
