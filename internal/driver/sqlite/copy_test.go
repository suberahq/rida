package sqlite

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suberahq/rida/internal/driver"
)

var _ driver.CopyConn = (*sqliteConn)(nil)

func TestCopyAndRestore(t *testing.T) {
	ctx := context.Background()
	c := open(t, shop(t), nil)
	copyPath := filepath.Join(t.TempDir(), "shop_copy.db")
	var last int64
	if err := c.CopyTo(ctx, copyPath, func(n int64) { last = n }); err != nil {
		t.Fatal(err)
	}
	if last <= 0 {
		t.Errorf("progress = %d, want the copy's size", last)
	}
	if err := c.CheckCopy(ctx, copyPath); err != nil {
		t.Fatalf("CheckCopy: %v", err)
	}
	if err := c.CopyTo(ctx, copyPath, func(int64) {}); err == nil || !strings.Contains(err.Error(), "already there") {
		t.Errorf("copying over a file: %v", err)
	}

	// Change the database, then restore the copy over it.
	if _, err := c.conn.ExecContext(ctx, "DELETE FROM orders"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.conn.ExecContext(ctx, "CREATE TABLE later (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	var done, total int64
	if err := c.RestoreFrom(ctx, copyPath, func(d, tt int64) { done, total = d, tt }); err != nil {
		t.Fatalf("RestoreFrom: %v", err)
	}
	if total <= 0 || done != total {
		t.Errorf("progress = %d of %d", done, total)
	}
	got, _ := rows(t, c, "SELECT count(*) FROM orders")
	if got[0][0] != "4" {
		t.Errorf("orders after restore = %s, want 4", got[0][0])
	}
	got, _ = rows(t, c, "SELECT count(*) FROM sqlite_schema WHERE name = 'later'")
	if got[0][0] != "0" {
		t.Errorf("a table made after the copy is still there")
	}
}

func TestCheckCopyRefusesOtherFiles(t *testing.T) {
	ctx := context.Background()
	c := open(t, shop(t), nil)
	bad := filepath.Join(t.TempDir(), "notes.db")
	if err := os.WriteFile(bad, []byte(strings.Repeat("not a database ", 400)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.CheckCopy(ctx, bad); err == nil || !strings.Contains(err.Error(), "not an SQLite database") {
		t.Errorf("CheckCopy = %v", err)
	}
	if err := c.RestoreFrom(ctx, bad, func(int64, int64) {}); err == nil {
		t.Error("restored a file that is not a database")
	}
	got, _ := rows(t, c, "SELECT count(*) FROM orders")
	if got[0][0] != "4" {
		t.Errorf("a refused restore changed the database: %s orders", got[0][0])
	}
}

func TestCopyStopped(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := open(t, shop(t), nil)
	if err := c.CopyTo(ctx, filepath.Join(t.TempDir(), "x.db"), func(int64) {}); err == nil {
		t.Error("a stopped copy reported success")
	}
}
