package main

import (
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/backup"
	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

// TestCopyBackupAndRestore backs an SQLite file up and restores it
// through the services, as the Backup and Restore screens do.
func TestCopyBackupAndRestore(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "shop.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"CREATE TABLE t (id INTEGER PRIMARY KEY)", "INSERT INTO t VALUES (1), (2), (3)"} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()

	mgr := core.NewManager(core.Options{})
	sess, err := mgr.Connect(ctx, "sqlite", driver.ConnConfig{Database: path})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Disconnect(ctx, sess.ID)
	history := &historyRecorder{sessions: map[string]store.Connection{}}
	history.track(sess.ID, store.Connection{Name: "shop", Driver: "sqlite"})
	backups := make(chan BackupProgress, 100)
	restores := make(chan RestoreProgress, 100)
	log := slog.New(slog.DiscardHandler)
	bs := &BackupService{mgr: mgr, history: history, log: log, emit: func(p BackupProgress) { backups <- p }}
	rs := &RestoreService{backups: bs, mgr: mgr, history: history, log: log, emit: func(p RestoreProgress) { restores <- p }}

	prep, err := bs.Prepare(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !prep.Copy || prep.CopyExt != ".db" || prep.Database != "shop.db" || prep.DatabaseSize <= 0 || prep.Problem != "" {
		t.Fatalf("prep = %+v", prep)
	}
	if _, err := bs.Start(sess.ID, backup.Options{Format: backup.FormatCustom, Dir: prep.Dir, FileName: "x.dump", Data: true}); err == nil {
		t.Error("an SQLite file was backed up with pg_dump's format")
	}
	if _, err := bs.Start(sess.ID, backup.Options{Format: backup.FormatCopy, Dir: prep.Dir, FileName: "shop_1.db", Data: true, Verify: true}); err != nil {
		t.Fatal(err)
	}
	end := waitBackup(t, backups)
	if end.State != "done" || end.Info == nil || end.Info.Meta.Verified != backup.VerifyPassed {
		t.Fatalf("backup ended %+v", end)
	}

	// Someone else changes the file after the backup.
	if db, err = sql.Open("sqlite", path); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM t"); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	rp, err := rs.Prepare(ctx, sess.ID)
	if err != nil || !rp.Copy || len(rp.Backups) != 1 {
		t.Fatalf("restore prep = %+v, %v", rp, err)
	}
	check, err := rs.Inspect(ctx, sess.ID, rp.Backups[0].Path)
	if err != nil || !check.Copy || check.ToolProblem != "" {
		t.Fatalf("check = %+v, %v", check, err)
	}
	o := backup.RestoreOptions{Path: rp.Backups[0].Path, Into: backup.IntoNew, Database: "other"}
	if _, err := rs.Start(sess.ID, o); err == nil {
		t.Error("a copy was restored into a new database")
	}
	o.Into, o.Database = backup.IntoCurrent, "shop"
	if _, err := rs.Start(sess.ID, o); err == nil {
		t.Error("restored without the file's name typed")
	}
	o.Database = "shop.db"
	if _, err := rs.Start(sess.ID, o); err != nil {
		t.Fatal(err)
	}
	for p := range restores {
		if p.State == "running" {
			continue
		}
		if p.State != "done" {
			t.Fatalf("restore ended %+v", p)
		}
		break
	}
	_, rows, _, err := mgr.QueryReadOnly(ctx, sess.ID, "SELECT count(*) FROM t", nil, 10, 5*time.Second)
	if err != nil || len(rows) != 1 || rows[0][0] == nil || *rows[0][0] != "3" {
		t.Errorf("rows after restore: %v, %v", rows, err)
	}
}

func waitBackup(t *testing.T, ch chan BackupProgress) BackupProgress {
	t.Helper()
	timeout := time.After(20 * time.Second)
	for {
		select {
		case p := <-ch:
			if p.State != "running" {
				return p
			}
		case <-timeout:
			t.Fatal("the backup did not end")
		}
	}
}
