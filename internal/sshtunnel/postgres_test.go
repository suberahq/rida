package sshtunnel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	_ "github.com/suberahq/rida/internal/driver/postgres"
)

// pgDirect is the test database, reached without a tunnel. It needs
// RIDA_TEST_PG=1; see internal/driver/postgres for the variables.
func pgDirect(t *testing.T) driver.ConnConfig {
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
	return driver.ConnConfig{
		Host: env("RIDA_TEST_PG_HOST", "localhost"), Port: port,
		Database: env("RIDA_TEST_PG_DATABASE", "rida"), User: env("RIDA_TEST_PG_USER", "rida"),
		Password: env("RIDA_TEST_PG_PASSWORD", "rida"), Options: map[string]string{"sslmode": "disable"},
	}
}

type progress struct{ ch chan core.Progress }

func (p progress) await(t *testing.T, qid string) core.Progress {
	t.Helper()
	timeout := time.After(30 * time.Second)
	for {
		select {
		case pr := <-p.ch:
			if pr.QueryID == qid && pr.State != core.StateRunning {
				return pr
			}
		case <-timeout:
			t.Fatalf("query %s did not end", qid)
		}
	}
}

// The database is named as the bastion knows it, which this computer
// cannot look up, and a cancel reaches the server through the tunnel.
func TestPostgresThroughTunnel(t *testing.T) {
	direct := pgDirect(t)
	hermetic(t)
	s := newServer(t)
	s.alias = map[string]string{"db.private.internal": direct.Host}
	known := trusted(t, s)

	ev := progress{ch: make(chan core.Progress, 64)}
	m := core.NewManager(core.Options{OnProgress: func(p core.Progress) { ev.ch <- p }, SpoolDir: t.TempDir()})
	defer m.Shutdown(context.Background())
	ctx := context.Background()

	cfg := direct
	cfg.Host = "db.private.internal"
	tun := New(s.config(t, known))
	cfg.Tunnel = tun
	work, err := m.Connect(ctx, "postgres", cfg)
	if err != nil {
		t.Fatal(err)
	}
	probe, err := m.Connect(ctx, "postgres", direct)
	if err != nil {
		t.Fatal(err)
	}
	read := func(session, sql string) string {
		t.Helper()
		qid, err := m.Run(session, sql)
		if err != nil {
			t.Fatal(err)
		}
		if p := ev.await(t, qid); p.State != core.StateDone {
			t.Fatalf("%s: %s %s", sql, p.State, p.Error)
		}
		rows, err := m.Rows(qid, 0, 1)
		if err != nil || len(rows) != 1 {
			t.Fatalf("%s: %v", sql, err)
		}
		return *rows[0][0]
	}
	if got := read(work.ID, "SELECT 'through the tunnel'"); got != "through the tunnel" {
		t.Fatalf("got %q", got)
	}

	qid, err := m.Run(work.ID, "SELECT pg_sleep(60)")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	started := time.Now()
	if err := m.Cancel(qid); err != nil {
		t.Fatal(err)
	}
	if p := ev.await(t, qid); p.State != core.StateCancelled {
		t.Fatalf("state %s", p.State)
	}
	if d := time.Since(started); d > 5*time.Second {
		t.Fatalf("cancel took %s", d)
	}
	activity := read(probe.ID, fmt.Sprintf(
		"SELECT coalesce((SELECT state || ':' || query FROM pg_stat_activity WHERE pid = %d), 'gone')", work.ProcessID))
	if strings.Contains(activity, "active") {
		t.Fatalf("the statement still runs on the server: %s", activity)
	}
	if got := read(work.ID, "SELECT 'still connected'"); got != "still connected" {
		t.Fatalf("got %q", got)
	}

	if err := m.Disconnect(ctx, work.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tun.Dial(ctx, "tcp", "db.private.internal:5432"); !errors.Is(err, ErrClosed) {
		t.Fatalf("the tunnel is open after Disconnect: %v", err)
	}
}

func TestDiagnoseThroughTunnel(t *testing.T) {
	direct := pgDirect(t)
	hermetic(t)
	s := newServer(t)
	s.alias = map[string]string{"db.private.internal": direct.Host}
	m := core.NewManager(core.Options{SpoolDir: t.TempDir()})
	defer m.Shutdown(context.Background())
	ctx := context.Background()

	cfg := direct
	cfg.Host = "db.private.internal"
	cfg.Options = nil
	cfg.TLS = driver.TLSPrefer

	// Unknown host: the first step fails and offers to trust the key.
	cfg.Tunnel = New(s.config(t, t.TempDir()+"/known_hosts"))
	res, err := m.Diagnose(ctx, "postgres", cfg, nil)
	cfg.Tunnel.Close()
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Steps[0].State != core.StepFailed || res.Advice == nil || res.Advice.Fix != driver.FixTrustHost {
		t.Fatalf("steps %+v advice %+v", res.Steps, res.Advice)
	}
	if res.Advice.Fingerprint == "" || res.Steps[1].State != core.StepNotReached {
		t.Fatalf("steps %+v advice %+v", res.Steps, res.Advice)
	}

	cfg.Tunnel = New(s.config(t, trusted(t, s)))
	defer cfg.Tunnel.Close()
	res, err = m.Diagnose(ctx, "postgres", cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK {
		t.Fatalf("steps %+v advice %+v", res.Steps, res.Advice)
	}
	names := []string{}
	for _, st := range res.Steps {
		names = append(names, st.Name+"="+string(st.State))
	}
	want := "Open SSH tunnel through " + s.addr + "=done"
	if names[0] != want || res.Steps[1].Detail != "Looked up by the SSH server" {
		t.Fatalf("steps %v", names)
	}

	// A database the bastion cannot reach fails at the port, saying so.
	cfg.Host = "db.nowhere.invalid"
	res, err = m.Diagnose(ctx, "postgres", cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Steps[2].State != core.StepFailed || !strings.Contains(res.Advice.Title, "SSH server could not reach") {
		t.Fatalf("steps %+v advice %+v", res.Steps, res.Advice)
	}
}

// The engine's tools, such as pg_dump, run as their own processes, so
// they reach the database through a forwarded port, naming the host only
// the SSH server can look up. psql stands in for them: it works with any
// server version.
func TestToolThroughForward(t *testing.T) {
	direct := pgDirect(t)
	psql, err := exec.LookPath("psql")
	if err != nil {
		t.Skip("psql is not installed")
	}
	hermetic(t)
	s := newServer(t)
	s.alias = map[string]string{"db.private.internal": direct.Host}
	tun := New(s.config(t, trusted(t, s)))
	defer tun.Close()
	local, err := tun.Forward(context.Background(), net.JoinHostPort("db.private.internal", strconv.Itoa(direct.Port)))
	if err != nil {
		t.Fatal(err)
	}
	host, port, _ := net.SplitHostPort(local)
	cmd := exec.Command(psql, "--no-password", "--host=db.private.internal", "--port="+port,
		"--username="+direct.User, "--tuples-only", "--no-align", "--command=SELECT 'forwarded'", direct.Database)
	cmd.Env = append(os.Environ(), "PGHOSTADDR="+host, "PGPASSWORD="+direct.Password, "PGSSLMODE=disable")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("psql: %v\n%s", err, out)
	}
	if strings.TrimSpace(string(out)) != "forwarded" {
		t.Fatalf("psql wrote %.200s", out)
	}
}
