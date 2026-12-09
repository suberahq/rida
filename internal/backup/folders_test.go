package backup

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Backups kept in a folder per database move, with their records and
// roles, to the folder of the connection they were taken on.
func TestMigrateFolders(t *testing.T) {
	root := t.TempDir()
	db := filepath.Join(root, "shop")
	os.MkdirAll(db, 0o755)
	take := func(name, conn string, roles bool) string {
		p := filepath.Join(db, name)
		os.WriteFile(p, []byte("PGDMP..."), 0o644)
		m := Meta{Connection: conn, Database: "shop", Taken: time.Now()}
		if roles {
			os.WriteFile(RolesPath(p), []byte("CREATE ROLE x;"), 0o644)
			m.Roles = filepath.Base(RolesPath(p))
		}
		if err := WriteMeta(p, m); err != nil {
			t.Fatal(err)
		}
		return p
	}
	take("a.dump", "shop-prod", true)
	take("b.dump", "shop", false)
	os.WriteFile(filepath.Join(db, "c.dump"), []byte("PGDMP"), 0o644) // not Rida's
	// One already in the target with the same name.
	os.MkdirAll(filepath.Join(root, "shop-prod"), 0o755)
	os.WriteFile(filepath.Join(root, "shop-prod", "a.dump"), []byte("PGDMP"), 0o644)

	folder := func(c string) string { return c }
	n, err := Migrate(root, folder)
	if err != nil || n != 1 {
		t.Fatalf("moved %d %v", n, err)
	}
	moved := filepath.Join(root, "shop-prod", "a-2.dump")
	info, err := Describe(moved)
	if err != nil || info.Meta == nil || info.Meta.Connection != "shop-prod" || info.Meta.Roles != "a-2.roles.sql" {
		t.Fatalf("moved %+v %v", info.Meta, err)
	}
	if _, err := os.Stat(RolesPath(moved)); err != nil {
		t.Errorf("roles left behind: %v", err)
	}
	for _, p := range []string{"b.dump", "c.dump"} {
		if _, err := os.Stat(filepath.Join(db, p)); err != nil {
			t.Errorf("%s moved: %v", p, err)
		}
	}
	// Once only.
	take("d.dump", "other", false)
	if n, _ := Migrate(root, folder); n != 0 {
		t.Errorf("ran again: %d", n)
	}

	// A renamed connection's backups follow, naming it.
	if n, err := MoveAll(filepath.Join(root, "shop-prod"), filepath.Join(root, "shop-live"), "shop-live"); err != nil || n != 2 {
		t.Fatalf("move all %d %v", n, err)
	}
	info, _ = Describe(filepath.Join(root, "shop-live", "a-2.dump"))
	if info.Meta == nil || info.Meta.Connection != "shop-live" {
		t.Errorf("after rename %+v", info.Meta)
	}
	if _, err := os.Stat(filepath.Join(root, "shop-prod")); !os.IsNotExist(err) {
		t.Errorf("old folder left: %v", err)
	}
}
