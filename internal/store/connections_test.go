package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newTestConnections(t *testing.T) *Connections {
	t.Helper()
	c, err := NewConnections(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSaveKeepsName(t *testing.T) {
	c := newTestConnections(t)
	if err := c.Save(Connection{ID: "a", Name: "  Production  ", Host: "db.example"}); err != nil {
		t.Fatal(err)
	}
	all, err := c.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || all[0].Name != "Production" {
		t.Fatalf("got %+v, want one connection named Production", all)
	}
}

func TestSaveRequiresName(t *testing.T) {
	c := newTestConnections(t)
	for _, name := range []string{"", "   "} {
		err := c.Save(Connection{ID: "a", Name: name})
		if !errors.Is(err, ErrNameRequired) {
			t.Errorf("Save(name %q) = %v, want ErrNameRequired", name, err)
		}
		if err := c.Check(Connection{ID: "a", Name: name}); !errors.Is(err, ErrNameRequired) {
			t.Errorf("Check(name %q) = %v, want ErrNameRequired", name, err)
		}
	}
}

func TestNamesAreUniqueIgnoringCase(t *testing.T) {
	c := newTestConnections(t)
	if err := c.Save(Connection{ID: "a", Name: "Production"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Check(Connection{ID: "b", Name: " production "}); !errors.Is(err, ErrNameTaken) {
		t.Errorf("Check(other connection, same name) = %v, want ErrNameTaken", err)
	}
	if err := c.Save(Connection{ID: "b", Name: "PRODUCTION"}); !errors.Is(err, ErrNameTaken) {
		t.Errorf("Save(other connection, same name) = %v, want ErrNameTaken", err)
	}
	// A connection may keep its own name when saved again.
	if err := c.Save(Connection{ID: "a", Name: "Production", Host: "new-host"}); err != nil {
		t.Errorf("re-saving a connection under its own name: %v", err)
	}
}

func TestConnectionsWithoutNamesGetOne(t *testing.T) {
	dir := t.TempDir()
	legacy := `[
  {"id": "1", "driver": "postgres", "host": "localhost", "port": 5432, "database": "app", "user": "alice"},
  {"id": "2", "driver": "postgres", "host": "localhost", "port": 5432, "database": "app", "user": "bob"},
  {"id": "3", "host": "db.example", "port": 5432, "database": "", "user": "carol"},
  {"id": "4", "name": "Staging", "driver": "postgres", "host": "staging", "port": 5432, "database": "app", "user": "dan"}
]`
	if err := os.WriteFile(filepath.Join(dir, "connections.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := NewConnections(dir)
	if err != nil {
		t.Fatal(err)
	}
	all, err := c.List()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"app on localhost", "app on localhost (2)", "db.example", "Staging"}
	for i, w := range want {
		if all[i].Name != w {
			t.Errorf("connection %s: name %q, want %q", all[i].ID, all[i].Name, w)
		}
	}
	// One saved before Rida had other engines names none, and is PostgreSQL's.
	if all[2].Driver != "postgres" {
		t.Errorf("legacy driver %q", all[2].Driver)
	}
	// A derived name is a real name: saving the connection again keeps it.
	if err := c.Save(all[1]); err != nil {
		t.Errorf("re-saving a connection with a derived name: %v", err)
	}
}

func TestEnvironment(t *testing.T) {
	c := newTestConnections(t)
	if err := c.Save(Connection{ID: "a", Name: "Prod", Environment: EnvProduction}); err != nil {
		t.Fatal(err)
	}
	// Connections saved before environments existed have none.
	if err := c.Save(Connection{ID: "b", Name: "Old"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Save(Connection{ID: "c", Name: "Odd", Environment: "qa"}); !errors.Is(err, ErrBadEnvironment) {
		t.Errorf("Save(environment qa) = %v, want ErrBadEnvironment", err)
	}
	got, err := c.Get("a")
	if err != nil || got.Environment != EnvProduction {
		t.Errorf("Get(a) = %+v, %v", got, err)
	}
}

func TestGetAndDelete(t *testing.T) {
	c := newTestConnections(t)
	for _, id := range []string{"a", "b", "c"} {
		if err := c.Save(Connection{ID: id, Name: "conn " + id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Delete("b"); err != nil {
		t.Fatal(err)
	}
	all, _ := c.List()
	if len(all) != 2 || all[0].ID != "a" || all[1].ID != "c" {
		t.Errorf("after Delete(b): %+v", all)
	}
	if err := c.Delete("b"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Delete(b) again = %v, want ErrNotFound", err)
	}
	if _, err := c.Get("b"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get(b) = %v, want ErrNotFound", err)
	}
}

func TestCopyName(t *testing.T) {
	c := newTestConnections(t)
	for i, name := range []string{"Production", "production COPY", "Production copy 2"} {
		if err := c.Save(Connection{ID: string(rune('a' + i)), Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := c.CopyName("Production"); got != "Production copy 3" {
		t.Errorf("CopyName(Production) = %q, want Production copy 3", got)
	}
	if got, _ := c.CopyName("  Staging "); got != "Staging copy" {
		t.Errorf("CopyName(Staging) = %q, want Staging copy", got)
	}
}

func TestSaveKeepsLastUsed(t *testing.T) {
	c, err := NewConnections(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	used := time.Date(2026, 12, 8, 13, 0, 0, 0, time.UTC)
	conn := Connection{ID: "a", Name: "shop", Driver: "postgres", Environment: EnvLocal, LastUsed: used}
	if err := c.Save(conn); err != nil {
		t.Fatal(err)
	}
	// Saving from the form, which knows nothing of LastUsed, keeps it.
	conn.LastUsed = time.Time{}
	conn.Name = "shop-local"
	if err := c.Save(conn); err != nil {
		t.Fatal(err)
	}
	got, err := c.Get("a")
	if err != nil || !got.LastUsed.Equal(used) || got.Name != "shop-local" {
		t.Fatalf("got %+v, %v", got, err)
	}
}
