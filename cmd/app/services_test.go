package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

// The name is checked before the database is contacted, so a bad name never
// leaves an open session behind an error. Port 1 refuses connections: an
// error other than the name error means Connect tried the database first.
func TestConnectChecksNameFirst(t *testing.T) {
	conns, err := store.NewConnections(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := conns.Save(store.Connection{ID: "a", Name: "Production", Driver: "postgres"}); err != nil {
		t.Fatal(err)
	}
	s := &ConnectionService{mgr: core.NewManager(core.Options{}), conns: conns, secrets: &store.MemorySecrets{}}
	form := ConnectForm{Driver: "postgres", Environment: store.EnvLocal, Host: "127.0.0.1", Port: 1, Database: "x", User: "x"}

	for _, tc := range []struct {
		name string
		want error
	}{
		{"", store.ErrNameRequired},
		{"  ", store.ErrNameRequired},
		{"production", store.ErrNameTaken},
	} {
		form.Name = tc.name
		if _, err := s.Connect(context.Background(), form); !errors.Is(err, tc.want) {
			t.Errorf("Connect(name %q) = %v, want %v", tc.name, err, tc.want)
		}
	}
}

func newTestService(t *testing.T) (*ConnectionService, *store.Connections, *store.MemorySecrets) {
	t.Helper()
	conns, err := store.NewConnections(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	secrets := &store.MemorySecrets{}
	return &ConnectionService{mgr: core.NewManager(core.Options{}), conns: conns, secrets: secrets}, conns, secrets
}

func TestSaveRenamesWithoutConnecting(t *testing.T) {
	s, conns, secrets := newTestService(t)
	// Port 1 refuses connections, so Save succeeding shows it never connected.
	form := ConnectForm{Name: "Local", Driver: "postgres", Environment: store.EnvLocal, Host: "127.0.0.1", Port: 1, User: "u", Password: "pw"}
	res, err := s.Save(form)
	if err != nil {
		t.Fatal(err)
	}
	id := res.Connection.ID
	if id == "" || res.Connection.Name != "Local" {
		t.Fatalf("Save = %+v, want a new ID and the name Local", res.Connection)
	}
	if p, _ := secrets.Get(res.Connection.SecretKey()); p != "pw" {
		t.Fatalf("keychain has %q, want the typed password", p)
	}

	// Its semantic notes follow it when it is renamed.
	s.notes = store.NewNotes(t.TempDir(), "~/rida/notes")
	if err := s.notes.Save("Local", store.Notes{Terms: []store.Term{{Name: "Revenue", SQL: "sum(1)"}}}); err != nil {
		t.Fatal(err)
	}

	// Rename. An empty password keeps the saved one.
	form.ConnectionID, form.Name, form.Password = id, "  Renamed  ", ""
	res, err = s.Save(form)
	if err != nil {
		t.Fatal(err)
	}
	if res.Connection.ID != id || res.Connection.Name != "Renamed" {
		t.Errorf("Save = %+v, want ID %s named Renamed", res.Connection, id)
	}
	all, err := conns.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || all[0].Name != "Renamed" {
		t.Errorf("saved %+v, want one connection named Renamed", all)
	}
	if p, _ := secrets.Get(res.Connection.SecretKey()); p != "pw" {
		t.Errorf("keychain has %q after a rename, want the original password", p)
	}
	if n, _ := s.notes.Load("Renamed"); len(n.Terms) != 1 {
		t.Errorf("notes after a rename %+v", n)
	}
	if n, _ := s.notes.Load("Local"); !n.Empty() {
		t.Errorf("notes left under the old name %+v", n)
	}
}

func TestSaveRejectsBadNames(t *testing.T) {
	s, _, _ := newTestService(t)
	if _, err := s.Save(ConnectForm{Name: "Production", Driver: "postgres", Environment: store.EnvProduction}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		want error
	}{
		{"", store.ErrNameRequired},
		{"PRODUCTION", store.ErrNameTaken},
	} {
		if _, err := s.Save(ConnectForm{Name: tc.name, Driver: "postgres", Environment: store.EnvLocal}); !errors.Is(err, tc.want) {
			t.Errorf("Save(name %q) = %v, want %v", tc.name, err, tc.want)
		}
	}
}

func TestEnvironmentRequired(t *testing.T) {
	s, _, _ := newTestService(t)
	for _, env := range []store.Environment{"", "qa"} {
		f := ConnectForm{Name: "x", Driver: "postgres", Environment: env}
		if _, err := s.Save(f); !errors.Is(err, ErrEnvironmentRequired) {
			t.Errorf("Save(environment %q) = %v, want ErrEnvironmentRequired", env, err)
		}
		if _, err := s.Connect(context.Background(), f); !errors.Is(err, ErrEnvironmentRequired) {
			t.Errorf("Connect(environment %q) = %v, want ErrEnvironmentRequired", env, err)
		}
	}
}

func TestDeleteRemovesPassword(t *testing.T) {
	s, conns, secrets := newTestService(t)
	res, err := s.Save(ConnectForm{Name: "Doomed", Driver: "postgres", Environment: store.EnvLocal, Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	c := res.Connection
	if _, err := s.Delete(c.ID); err != nil {
		t.Fatal(err)
	}
	if all, _ := conns.List(); len(all) != 0 {
		t.Errorf("connections after Delete = %+v", all)
	}
	if _, err := secrets.Get(c.SecretKey()); !errors.Is(err, store.ErrSecretNotFound) {
		t.Errorf("password after Delete: %v, want ErrSecretNotFound", err)
	}
	if _, err := s.Delete(c.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("Delete again = %v, want ErrNotFound", err)
	}
}

func TestDuplicateCopiesPassword(t *testing.T) {
	s, conns, secrets := newTestService(t)
	res, err := s.Save(ConnectForm{Name: "Prod", Driver: "postgres", Environment: store.EnvProduction, Host: "db", Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	orig := res.Connection
	dup, err := s.Duplicate(orig.ID)
	if err != nil {
		t.Fatal(err)
	}
	d := dup.Connection
	if d.ID == orig.ID || d.Name != "Prod copy" || d.Host != "db" || d.Environment != store.EnvProduction {
		t.Errorf("Duplicate = %+v", d)
	}
	if p, err := secrets.Get(d.SecretKey()); err != nil || p != "pw" {
		t.Errorf("copy's password = %q, %v", p, err)
	}
	if all, _ := conns.List(); len(all) != 2 {
		t.Errorf("connections after Duplicate = %d, want 2", len(all))
	}
	// Without a saved password, the copy has none either.
	res, _ = s.Save(ConnectForm{Name: "Bare", Driver: "postgres", Environment: store.EnvLocal})
	dup, err = s.Duplicate(res.Connection.ID)
	if err != nil || dup.KeychainError != "" {
		t.Fatalf("Duplicate(no password) = %+v, %v", dup, err)
	}
	if _, err := secrets.Get(dup.Connection.SecretKey()); !errors.Is(err, store.ErrSecretNotFound) {
		t.Errorf("copy of a connection without password has one: %v", err)
	}
}

func TestTestConnection(t *testing.T) {
	s, conns, _ := newTestService(t)
	var events int
	s.onTestStep = func(p TestProgress) {
		if p.TestID == "t1" && len(p.Steps) == 4 {
			events++
		}
	}
	// Port 1 refuses: the port step fails, and nothing is saved.
	res, err := s.Test(context.Background(), ConnectForm{Driver: "postgres", Host: "127.0.0.1", Port: 1, User: "x"}, "t1")
	if err != nil || res.OK || res.Steps[1].State != core.StepFailed || res.Advice == nil || events == 0 {
		t.Errorf("Test on a refused port = %+v, %v; %d events", res, err, events)
	}
	if _, err := s.Test(context.Background(), ConnectForm{Driver: "postgres", Host: "x", TLS: "maybe"}, ""); err == nil {
		t.Error("Test with an unknown TLS mode")
	}
	if all, _ := conns.List(); len(all) != 0 {
		t.Errorf("Test saved %+v", all)
	}
	if os.Getenv("RIDA_TEST_PG") != "1" {
		t.Skip("set RIDA_TEST_PG=1 to test against PostgreSQL")
	}
	res, err = s.Test(context.Background(), ConnectForm{Driver: "postgres", Host: "localhost", Port: 5432, Database: "rida", User: "rida", Password: "rida"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK || res.ServerVersion == "" || res.Steps[3].Ms <= 0 {
		t.Errorf("Test = %+v", res)
	}
}

// The SSH tunnel is saved with the connection and its secret in the
// keychain, which copies and deletes follow.
func TestSSHTunnelSaved(t *testing.T) {
	s, conns, secrets := newTestService(t)
	res, err := s.Save(ConnectForm{
		Name: "Prod", Driver: "postgres", Environment: store.EnvProduction, Host: "db.internal", Password: "pw",
		SSH:       &store.SSHTunnel{Host: " bastion.example.com ", Port: 2222, User: "deploy", KeyFile: "~/.ssh/id_ed25519"},
		SSHSecret: "passphrase",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := res.Connection
	got, err := conns.Get(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.SSH == nil || *got.SSH != (store.SSHTunnel{Host: "bastion.example.com", Port: 2222, User: "deploy", KeyFile: "~/.ssh/id_ed25519"}) {
		t.Fatalf("saved tunnel %+v", got.SSH)
	}
	if p, err := secrets.Get(c.SSHSecretKey()); err != nil || p != "passphrase" {
		t.Fatalf("SSH secret %q, %v", p, err)
	}

	// The saved secret fills in an empty one, and the tunnel is not open
	// until used.
	cfg, err := s.connConfig(ConnectForm{ConnectionID: c.ID, Host: "db.internal", SSH: got.SSH})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Tunnel == nil || cfg.Tunnel.Name() != "bastion.example.com:2222" {
		t.Fatalf("tunnel %v", cfg.Tunnel)
	}
	_ = cfg.Tunnel.Close()
	// No SSH host, no tunnel.
	cfg, err = s.connConfig(ConnectForm{SSH: &store.SSHTunnel{Host: "  "}})
	if err != nil || cfg.Tunnel != nil {
		t.Fatalf("blank SSH host: tunnel %v, %v", cfg.Tunnel, err)
	}

	dup, err := s.Duplicate(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if p, err := secrets.Get(dup.Connection.SSHSecretKey()); err != nil || p != "passphrase" {
		t.Fatalf("copy's SSH secret %q, %v", p, err)
	}
	if _, err := s.Delete(c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := secrets.Get(c.SSHSecretKey()); !errors.Is(err, store.ErrSecretNotFound) {
		t.Fatalf("SSH secret after Delete: %v", err)
	}
}

func TestSaveKeepsCertificateFiles(t *testing.T) {
	s, conns, _ := newTestService(t)
	dir := t.TempDir()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "CA"}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	ca := filepath.Join(dir, "root.crt")
	_ = os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	bad := filepath.Join(dir, "notes.txt")
	_ = os.WriteFile(bad, []byte("not a certificate"), 0o600)

	form := ConnectForm{Name: "Cloud", Driver: "postgres", Environment: store.EnvStaging, Host: "db.example.com", TLS: driver.TLSVerify, TLSCA: bad}
	if _, err := s.Save(form); err == nil || !strings.Contains(err.Error(), "holds no PEM certificates") {
		t.Fatalf("saved a CA file that is not one: %v", err)
	}
	form.TLSCA = ca
	r, err := s.Save(form)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := conns.Get(r.Connection.ID)
	if c.TLSCA != ca {
		t.Fatalf("saved CA %q", c.TLSCA)
	}
	cfg, _ := savedConnConfig(&store.MemorySecrets{}, c, "")
	if cfg.CAFile != ca || cfg.TLS != driver.TLSVerify {
		t.Errorf("config %+v", cfg)
	}
	// With TLS off, the files are dropped, not kept unused.
	form.ConnectionID, form.TLS, form.TLSCA = c.ID, driver.TLSOff, bad
	if _, err := s.Save(form); err != nil {
		t.Fatal(err)
	}
	if c, _ := conns.Get(c.ID); c.TLSCA != "" {
		t.Errorf("TLS off kept %q", c.TLSCA)
	}
}

func TestSQLiteConnection(t *testing.T) {
	s, conns, secrets := newTestService(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "shop.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	notDB := filepath.Join(dir, "notes.txt")
	_ = os.WriteFile(notDB, []byte(strings.Repeat("not a database ", 100)), 0o600)

	ctx := context.Background()
	for _, c := range []struct {
		file, title string
	}{
		{"", "Choose the database file"},
		{filepath.Join(dir, "missing.db"), "There is no file at this path"},
		{dir, "This is a folder"},
		{notDB, "This file is not a database"},
	} {
		r, err := s.Test(ctx, ConnectForm{Driver: "sqlite", Database: c.file}, "t")
		if err != nil {
			t.Fatal(err)
		}
		if r.OK || r.Advice == nil || r.Advice.Title != c.title || r.Advice.Fix != driver.FixChooseFile {
			t.Errorf("%s: %+v %+v", filepath.Base(c.file), r, r.Advice)
		}
	}
	r, err := s.Test(ctx, ConnectForm{Driver: "sqlite", Database: path}, "t")
	if err != nil || !r.OK || len(r.Steps) != 2 || r.ServerVersion == "" {
		t.Fatalf("%+v %v", r, err)
	}

	// Host settings the form still holds are not kept, nor is a password.
	form := ConnectForm{
		Name: "shop", Driver: "sqlite", Environment: store.EnvLocal, Database: " " + path + " ",
		Host: "db.example.com", Port: 5432, User: "rida", Password: "pw", TLS: driver.TLSVerify, TLSCA: "/nowhere.pem",
		SSH: &store.SSHTunnel{Host: "bastion", User: "deploy"},
	}
	res, err := s.Connect(ctx, form)
	if err != nil {
		t.Fatal(err)
	}
	defer s.mgr.Disconnect(ctx, res.Session.ID)
	c, _ := conns.Get(res.ConnectionID)
	if c.Database != path || c.Host != "" || c.Port != 0 || c.User != "" || c.TLS != "" || c.TLSCA != "" || c.SSH != nil {
		t.Errorf("saved %+v", c)
	}
	if _, err := secrets.Get(c.SecretKey()); !errors.Is(err, store.ErrSecretNotFound) {
		t.Errorf("a password was saved for a file: %v", err)
	}
	if !res.Session.Capabilities.File || res.Session.Driver != "sqlite" {
		t.Errorf("session %+v", res.Session)
	}
	if e := s.Engines(); len(e) < 2 || e[0].Driver != "postgres" || e[0].Label != "PostgreSQL" || e[0].Capabilities.File || e[0].DefaultPort != 5432 {
		t.Errorf("engines %+v", e)
	}
}

// TestMySQLConnection tests and opens a MySQL connection through the
// service, as the connect form does, when RIDA_TEST_MYSQL=1.
func TestMySQLConnection(t *testing.T) {
	if os.Getenv("RIDA_TEST_MYSQL") != "1" {
		t.Skip("set RIDA_TEST_MYSQL=1 to test against MySQL")
	}
	s, _, _ := newTestService(t)
	ctx := context.Background()
	form := ConnectForm{Name: "shop", Driver: "mysql", Environment: store.EnvLocal, Host: "127.0.0.1", Port: 3306,
		Database: "rida", User: "rida", Password: "rida"}
	r, err := s.Test(ctx, form, "t")
	if err != nil || !r.OK || r.ServerVersion == "" {
		t.Fatalf("test: %+v %v", r, err)
	}
	var names []string
	for _, st := range r.Steps {
		names = append(names, st.Name)
	}
	if !slices.Contains(names, "TLS handshake") {
		t.Errorf("steps %v", names)
	}
	bad := form
	bad.Password = "wrong"
	r, err = s.Test(ctx, bad, "t")
	if err != nil || r.OK || r.Advice == nil || !strings.HasPrefix(r.Advice.Title, "Wrong password") {
		t.Errorf("wrong password: %+v %v", r.Advice, err)
	}

	res, err := s.Connect(ctx, form)
	if err != nil {
		t.Fatal(err)
	}
	if res.Session.Driver != "mysql" || res.Session.Capabilities.TransactionalDDL || !res.Session.Capabilities.Schemas {
		t.Errorf("session %+v", res.Session)
	}
	if e := s.Engines(); !slices.ContainsFunc(e, func(e Engine) bool { return e.Driver == "mysql" && e.Label == "MySQL" && e.DefaultPort == 3306 }) {
		t.Errorf("engines %+v", e)
	}
}

// TestClickHouseConnection tests and opens a ClickHouse connection through
// the service, as the connect form does, when RIDA_TEST_CLICKHOUSE=1.
func TestClickHouseConnection(t *testing.T) {
	if os.Getenv("RIDA_TEST_CLICKHOUSE") != "1" {
		t.Skip("set RIDA_TEST_CLICKHOUSE=1 to test against ClickHouse")
	}
	s, _, _ := newTestService(t)
	ctx := context.Background()
	form := ConnectForm{Name: "events", Driver: "clickhouse", Environment: store.EnvLocal, Host: "127.0.0.1", Port: 8123,
		Database: "rida", User: "rida", Password: "rida"}
	r, err := s.Test(ctx, form, "t")
	if err != nil || !r.OK || r.ServerVersion == "" {
		t.Fatalf("test: %+v %v", r, err)
	}
	bad := form
	bad.Password = "wrong"
	r, err = s.Test(ctx, bad, "t")
	if err != nil || r.OK || r.Advice == nil || !strings.HasPrefix(r.Advice.Title, "Wrong password") {
		t.Errorf("wrong password: %+v %v", r.Advice, err)
	}
	res, err := s.Connect(ctx, form)
	if err != nil {
		t.Fatal(err)
	}
	if res.Session.Driver != "clickhouse" || res.Session.Capabilities.Transactions || !res.Session.Capabilities.Schemas {
		t.Errorf("session %+v", res.Session)
	}
}

func TestSQLServerConnection(t *testing.T) {
	if os.Getenv("RIDA_TEST_MSSQL") != "1" {
		t.Skip("set RIDA_TEST_MSSQL=1 to test against SQL Server")
	}
	s, _, _ := newTestService(t)
	ctx := context.Background()
	form := ConnectForm{Name: "shop", Driver: "sqlserver", Environment: store.EnvLocal, Host: "127.0.0.1", Port: 1433,
		Database: "rida", User: "rida", Password: "rida"}
	r, err := s.Test(ctx, form, "t")
	if err != nil || !r.OK || !strings.HasPrefix(r.ServerVersion, "2022") {
		t.Fatalf("test: %+v %v", r, err)
	}
	bad := form
	bad.Password = "wrong"
	r, err = s.Test(ctx, bad, "t")
	if err != nil || r.OK || r.Advice == nil || !strings.HasPrefix(r.Advice.Title, "Wrong password") {
		t.Errorf("wrong password: %+v %v", r.Advice, err)
	}
	res, err := s.Connect(ctx, form)
	if err != nil {
		t.Fatal(err)
	}
	if res.Session.Driver != "sqlserver" || !res.Session.Capabilities.Transactions || !res.Session.Capabilities.Schemas {
		t.Errorf("session %+v", res.Session)
	}
}

func TestWeaviateConnection(t *testing.T) {
	if os.Getenv("RIDA_TEST_WEAVIATE") != "1" {
		t.Skip("set RIDA_TEST_WEAVIATE=1 to test against Weaviate")
	}
	s, _, _ := newTestService(t)
	ctx := context.Background()
	form := ConnectForm{Name: "magazine", Driver: "weaviate", Environment: store.EnvLocal, Host: "127.0.0.1", Port: 8080, Password: "rida"}
	r, err := s.Test(ctx, form, "t")
	if err != nil || !r.OK || !strings.HasPrefix(r.ServerVersion, "1.") {
		t.Fatalf("test: %+v %v", r, err)
	}
	if last := r.Steps[len(r.Steps)-1].Name; last != "Log in with the API key" {
		t.Errorf("login step %q", last)
	}
	bad := form
	bad.Password = "wrong"
	r, err = s.Test(ctx, bad, "t")
	if err != nil || r.OK || r.Advice == nil || r.Advice.Title != "Wrong API key" {
		t.Errorf("wrong key: %+v %v", r.Advice, err)
	}
	res, err := s.Connect(ctx, form)
	if err != nil {
		t.Fatal(err)
	}
	if res.Session.Driver != "weaviate" || res.Session.Capabilities.Transactions {
		t.Errorf("session %+v", res.Session)
	}
	// A typed query runs as a read, and so does browsing.
	read := func(start func() (string, error)) (core.Progress, [][]*string) {
		t.Helper()
		id, err := start()
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 200; i++ {
			p, err := s.mgr.Progress(id)
			if err != nil {
				t.Fatal(err)
			}
			if p.State != core.StateRunning {
				rows, _ := s.mgr.Rows(id, 0, 100)
				return p, rows
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("still running")
		return core.Progress{}, nil
	}
	p, rows := read(func() (string, error) {
		return s.mgr.Run(res.Session.ID, `{ Get { Author(sort: [{path: ["name"], order: asc}]) { name country } } }`)
	})
	if p.State != core.StateDone || len(rows) != 5 || *rows[0][0] != "Ann Tamm" {
		t.Errorf("run: %+v %d", p, len(rows))
	}
	p, rows = read(func() (string, error) {
		return s.mgr.Browse(res.Session.ID, driver.Select{Schema: "collections", Name: "Article", Limit: 7,
			Filters: []driver.Filter{{Column: "tags", Op: driver.OpEq, Value: "food"}}, OrderBy: []string{"_id"}})
	})
	if p.State != core.StateDone || len(rows) != 7 || p.Columns[0].Name != "_id" {
		t.Errorf("browse: %+v %d", p, len(rows))
	}
}

func TestMongoConnection(t *testing.T) {
	if os.Getenv("RIDA_TEST_MONGO") != "1" {
		t.Skip("set RIDA_TEST_MONGO=1 to test against MongoDB")
	}
	s, _, _ := newTestService(t)
	ctx := context.Background()
	form := ConnectForm{Name: "shop", Driver: "mongodb", Environment: store.EnvLocal, Host: "127.0.0.1", Port: 27017,
		Database: "rida", User: "rida", Password: "rida"}
	r, err := s.Test(ctx, form, "t")
	if err != nil || !r.OK || !strings.HasPrefix(r.ServerVersion, "8.") {
		t.Fatalf("test: %+v %v", r, err)
	}
	bad := form
	bad.Password = "wrong"
	r, err = s.Test(ctx, bad, "t")
	if err != nil || r.OK || r.Advice == nil || !strings.HasPrefix(r.Advice.Title, "Wrong password") {
		t.Errorf("wrong password: %+v %v", r.Advice, err)
	}
	res, err := s.Connect(ctx, form)
	if err != nil {
		t.Fatal(err)
	}
	if res.Session.Driver != "mongodb" || res.Session.Capabilities.Transactions {
		t.Errorf("session %+v", res.Session)
	}
	read := func(start func() (string, error)) (core.Progress, [][]*string) {
		t.Helper()
		id, err := start()
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 200; i++ {
			p, err := s.mgr.Progress(id)
			if err != nil {
				t.Fatal(err)
			}
			if p.State != core.StateRunning {
				rows, _ := s.mgr.Rows(id, 0, 100)
				return p, rows
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("still running")
		return core.Progress{}, nil
	}
	p, rows := read(func() (string, error) {
		return s.mgr.Run(res.Session.ID, `db.customers.find({country: "EE"}, {name: 1}).sort({_id: 1}).limit(3)`)
	})
	if p.State != core.StateDone || len(rows) != 3 || *rows[0][1] != "Customer 5" {
		t.Errorf("run: %+v %d", p, len(rows))
	}
	p, rows = read(func() (string, error) {
		return s.mgr.Browse(res.Session.ID, driver.Select{Schema: "rida", Name: "orders", Limit: 7,
			Filters: []driver.Filter{{Column: "customer_id", Op: driver.OpEq, Value: "7"}}, OrderBy: []string{"_id"}})
	})
	if p.State != core.StateDone || len(rows) != 7 || p.Columns[0].Name != "_id" {
		t.Errorf("browse: %+v %d", p, len(rows))
	}
}

func TestRedisConnection(t *testing.T) {
	if os.Getenv("RIDA_TEST_REDIS") != "1" {
		t.Skip("set RIDA_TEST_REDIS=1 to test against Redis")
	}
	s, _, _ := newTestService(t)
	ctx := context.Background()
	form := ConnectForm{Name: "cache", Driver: "redis", Environment: store.EnvLocal, Host: "127.0.0.1", Port: 6379,
		User: "rida", Password: "rida"}
	r, err := s.Test(ctx, form, "t")
	if err != nil || !r.OK || !strings.HasPrefix(r.ServerVersion, "8.") {
		t.Fatalf("test: %+v %v", r, err)
	}
	bad := form
	bad.Password = "wrong"
	r, err = s.Test(ctx, bad, "t")
	if err != nil || r.OK || r.Advice == nil || r.Advice.Title != "Wrong password for rida" {
		t.Errorf("wrong password: %+v %v", r.Advice, err)
	}
	res, err := s.Connect(ctx, form)
	if err != nil {
		t.Fatal(err)
	}
	if res.Session.Driver != "redis" || res.Session.Capabilities.Transactions {
		t.Errorf("session %+v", res.Session)
	}
	read := func(start func() (string, error)) (core.Progress, [][]*string) {
		t.Helper()
		id, err := start()
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 200; i++ {
			p, err := s.mgr.Progress(id)
			if err != nil {
				t.Fatal(err)
			}
			if p.State != core.StateRunning {
				rows, _ := s.mgr.Rows(id, 0, 100)
				return p, rows
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("still running")
		return core.Progress{}, nil
	}
	p, rows := read(func() (string, error) { return s.mgr.Run(res.Session.ID, "HGET customer:5 name") })
	if p.State != core.StateDone || len(rows) != 1 || *rows[0][0] != "Customer 5" {
		t.Errorf("run: %+v %d", p, len(rows))
	}
	p, rows = read(func() (string, error) {
		return s.mgr.Browse(res.Session.ID, driver.Select{Schema: "db0", Name: "customer:*", Limit: 7,
			Filters: []driver.Filter{{Column: "country", Op: driver.OpEq, Value: "EE"}}, OrderBy: []string{"key"}})
	})
	if p.State != core.StateDone || len(rows) != 7 || p.Columns[0].Name != "key" || *rows[0][0] != "customer:5" {
		t.Errorf("browse: %+v %d", p, len(rows))
	}
}

func TestPromptsNameTheEngine(t *testing.T) {
	for _, p := range []string{systemPrompt("production", "ClickHouse"), inlineSystem("production", "ClickHouse", InlineExplain), tryPrompt("ClickHouse")} {
		if !strings.Contains(p, "ClickHouse") || strings.Contains(p, "PostgreSQL") {
			t.Errorf("prompt does not name the engine: %.120s", p)
		}
	}
	if engineLabel("mysql") != "MySQL" || engineLabel("nope") != "an SQL database" {
		t.Error("engineLabel")
	}
	if engineNote("mysql") != "" || !strings.Contains(engineNote("weaviate"), "GraphQL") {
		t.Error("engineNote")
	}
}
