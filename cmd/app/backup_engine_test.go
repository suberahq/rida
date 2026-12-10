package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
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
	if !prep.Copy || prep.Ext != ".db" || prep.Database != "shop.db" || prep.DatabaseSize <= 0 || prep.Problem != "" {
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

// TestScriptBackupAndRestore backs a MySQL database up as a script and
// restores it into a new database and into itself, through the services,
// when RIDA_TEST_MYSQL=1.
func TestScriptBackupAndRestore(t *testing.T) {
	if os.Getenv("RIDA_TEST_MYSQL") != "1" {
		t.Skip("set RIDA_TEST_MYSQL=1 to test against MySQL")
	}
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	cfg := driver.ConnConfig{Host: "127.0.0.1", Port: 3306, User: "rida", Password: "rida", TLS: driver.TLSPrefer}
	d, err := driver.Lookup("mysql")
	if err != nil {
		t.Fatal(err)
	}
	admin, err := d.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	ac := admin.(driver.DatabaseMaker)
	db := fmt.Sprintf("rida_bk_%d", time.Now().UnixNano())
	restored := db + "_r"
	if err := ac.CreateDatabase(ctx, db); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = ac.DropDatabase(context.Background(), db)
		_ = ac.DropDatabase(context.Background(), restored)
	})
	cfg.Database = db
	mgr := core.NewManager(core.Options{})
	sess, err := mgr.Connect(ctx, "mysql", cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Disconnect(ctx, sess.ID)
	exec := func(q string) {
		t.Helper()
		st, err := admin.Query(ctx, q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		for st.Next() {
		}
		st.Close()
	}
	exec("CREATE TABLE " + db + ".t (id INT PRIMARY KEY, name VARCHAR(20))")
	exec("INSERT INTO " + db + ".t VALUES (1, 'a'), (2, 'b;c'), (3, NULL)")

	history := &historyRecorder{sessions: map[string]store.Connection{}}
	history.track(sess.ID, store.Connection{Name: "shop", Driver: "mysql"})
	backups := make(chan BackupProgress, 1000)
	restores := make(chan RestoreProgress, 1000)
	log := slog.New(slog.DiscardHandler)
	bs := &BackupService{mgr: mgr, history: history, log: log, emit: func(p BackupProgress) { backups <- p }}
	rs := &RestoreService{backups: bs, mgr: mgr, history: history, log: log, emit: func(p RestoreProgress) { restores <- p }}

	prep, err := bs.Prepare(ctx, sess.ID)
	if err != nil || !prep.Script || prep.Copy || prep.Ext != ".sql" || prep.Database != db || prep.Problem != "" {
		t.Fatalf("prep = %+v, %v", prep, err)
	}
	if _, err := bs.Start(sess.ID, backup.Options{Format: backup.FormatPlain, Dir: prep.Dir, FileName: db + ".sql", Data: true, Verify: true}); err != nil {
		t.Fatal(err)
	}
	end := waitBackup(t, backups)
	if end.State != "done" || end.Info == nil || end.Info.Meta.Verified != backup.VerifyPassed || end.Info.Meta.Tool == "" {
		t.Fatalf("backup ended %+v", end)
	}
	path := end.Info.Path

	check, err := rs.Inspect(ctx, sess.ID, path)
	if err != nil || !check.Script || check.ToolProblem != "" || len(check.Archive.Tables) != 1 || check.Archive.Tables[0].Rows != 3 {
		t.Fatalf("check = %+v, %v", check, err)
	}
	if _, ok := check.Existing[db+".t"]; !ok {
		t.Errorf("existing = %v", check.Existing)
	}
	wait := func() RestoreProgress {
		t.Helper()
		timeout := time.After(30 * time.Second)
		for {
			select {
			case p := <-restores:
				if p.State != "running" {
					return p
				}
			case <-timeout:
				t.Fatal("the restore did not end")
			}
		}
	}
	count := func(q string) string {
		t.Helper()
		_, rows, _, err := mgr.QueryReadOnly(ctx, sess.ID, q, nil, 10, 5*time.Second)
		if err != nil || len(rows) != 1 || rows[0][0] == nil {
			t.Fatalf("%s: %v %v", q, rows, err)
		}
		return *rows[0][0]
	}

	if _, err := rs.Start(sess.ID, backup.RestoreOptions{Path: path, Into: backup.IntoNew, Database: restored}); err != nil {
		t.Fatal(err)
	}
	if p := wait(); p.State != "done" {
		t.Fatalf("restore into new ended %+v", p)
	}
	if n := count("SELECT COUNT(*) FROM " + restored + ".t"); n != "3" {
		t.Errorf("rows in the new database: %s", n)
	}

	exec("DELETE FROM " + db + ".t")
	o := backup.RestoreOptions{Path: path, Into: backup.IntoCurrent, Database: "nope"}
	if _, err := rs.Start(sess.ID, o); err == nil {
		t.Error("restored without the database's name typed")
	}
	o.Database = db
	if _, err := rs.Start(sess.ID, o); err != nil {
		t.Fatal(err)
	}
	if p := wait(); p.State != "done" {
		t.Fatalf("restore into current ended %+v", p)
	}
	if n := count("SELECT COUNT(*) FROM " + db + ".t"); n != "3" {
		t.Errorf("rows after restoring here: %s", n)
	}

	// A script that fails into a new database leaves no database behind.
	bad := filepath.Join(t.TempDir(), "bad.sql")
	if err := os.WriteFile(bad, []byte("CREATE TABLE a (id INT);\nINSERT INTO missing VALUES (1);\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err := rs.Inspect(ctx, sess.ID, bad); err != nil || c.ToolProblem != "" {
		t.Fatalf("hand-written script: %+v %v", c, err)
	}
	failed := db + "_f"
	t.Cleanup(func() { _ = ac.DropDatabase(context.Background(), failed) })
	if _, err := rs.Start(sess.ID, backup.RestoreOptions{Path: bad, Into: backup.IntoNew, Database: failed}); err != nil {
		t.Fatal(err)
	}
	if p := wait(); p.State != "failed" || p.Error == "" {
		t.Fatalf("a failing script ended %+v", p)
	}
	if dbs, _ := ac.Databases(ctx); slices.Contains(dbs, failed) {
		t.Error("the database a failed restore made is still there")
	}
}

// TestRedisBackupAndRestore backs chosen Redis keys up and restores them
// into the database, the only place a Redis script goes, when
// RIDA_TEST_REDIS=1.
func TestRedisBackupAndRestore(t *testing.T) {
	if os.Getenv("RIDA_TEST_REDIS") != "1" {
		t.Skip("set RIDA_TEST_REDIS=1 to test against Redis")
	}
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	mgr := core.NewManager(core.Options{})
	sess, err := mgr.Connect(ctx, "redis", driver.ConnConfig{Host: "127.0.0.1", Port: 6379, User: "rida", Password: "rida"})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Disconnect(ctx, sess.ID)
	d, _ := driver.Lookup("redis")
	setup, err := d.Open(ctx, driver.ConnConfig{Host: "127.0.0.1", Port: 6379, User: "rida", Password: "rida"})
	if err != nil {
		t.Fatal(err)
	}
	defer setup.Close(ctx)
	run := func(cmd string) {
		t.Helper()
		st, err := setup.Query(context.Background(), cmd)
		if err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
		st.Close()
	}
	p := fmt.Sprintf("ridabk:%d:", time.Now().UnixNano())
	run("HSET " + p + "1 name Ann")
	run("HSET " + p + "2 name Bo")
	defer run("DEL " + p + "1 " + p + "2")

	history := &historyRecorder{sessions: map[string]store.Connection{}}
	history.track(sess.ID, store.Connection{Name: "cache", Driver: "redis"})
	backups := make(chan BackupProgress, 1000)
	restores := make(chan RestoreProgress, 1000)
	log := slog.New(slog.DiscardHandler)
	bs := &BackupService{mgr: mgr, history: history, log: log, emit: func(p BackupProgress) { backups <- p }}
	rs := &RestoreService{backups: bs, mgr: mgr, history: history, log: log, emit: func(p RestoreProgress) { restores <- p }}

	prep, err := bs.Prepare(ctx, sess.ID)
	if err != nil || !prep.Script || prep.Structure || prep.Ext != ".redis" || prep.Database != "db0" || prep.Note == "" || prep.Problem != "" {
		t.Fatalf("prep = %+v, %v", prep, err)
	}
	if _, err := bs.Start(sess.ID, backup.Options{Format: backup.FormatPlain, Dir: prep.Dir, FileName: "keys.redis",
		Tables: []string{"db0." + p + "*"}, Data: true, Verify: true}); err != nil {
		t.Fatal(err)
	}
	end := waitBackup(t, backups)
	if end.State != "done" || end.Info.Meta.Verified != backup.VerifyPassed {
		t.Fatalf("backup ended %+v", end)
	}
	check, err := rs.Inspect(ctx, sess.ID, end.Info.Path)
	if err != nil || !check.Script || check.NewDatabase || check.ToolProblem != "" || len(check.Archive.Tables) != 1 || check.Archive.Tables[0].Rows != 2 {
		t.Fatalf("check = %+v, %v", check, err)
	}
	if _, err := rs.Start(sess.ID, backup.RestoreOptions{Path: end.Info.Path, Into: backup.IntoNew, Database: "db3"}); err == nil {
		t.Error("a Redis script went into a new database")
	}
	run("DEL " + p + "1")
	run("HSET " + p + "2 name Changed")
	if _, err := rs.Start(sess.ID, backup.RestoreOptions{Path: end.Info.Path, Into: backup.IntoCurrent, Database: "db0"}); err != nil {
		t.Fatal(err)
	}
	for r := range restores {
		if r.State == "running" {
			continue
		}
		if r.State != "done" {
			t.Fatalf("restore ended %+v", r)
		}
		break
	}
	_, rows, _, err := mgr.QueryReadOnly(ctx, sess.ID, "HGET "+p+"2 name", nil, 10, 5*time.Second)
	if err != nil || len(rows) != 1 || rows[0][0] == nil || *rows[0][0] != "Bo" {
		t.Errorf("after restore: %v %v", rows, err)
	}
	_, rows, _, err = mgr.QueryReadOnly(ctx, sess.ID, "EXISTS "+p+"1", nil, 10, 5*time.Second)
	if err != nil || len(rows) != 1 || rows[0][0] == nil || *rows[0][0] != "1" {
		t.Errorf("a removed key was not restored: %v %v", rows, err)
	}
}

// TestMongoBackupAndRestore backs a MongoDB database up and restores it
// into a new one, through the services, when RIDA_TEST_MONGO=1.
func TestMongoBackupAndRestore(t *testing.T) {
	if os.Getenv("RIDA_TEST_MONGO") != "1" {
		t.Skip("set RIDA_TEST_MONGO=1 to test against MongoDB")
	}
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	// The dev server's root login, from docker-compose.yml, may make
	// databases.
	cfg := driver.ConnConfig{Host: "127.0.0.1", Port: 27017, User: "root", Password: "Rida-dev-1", TLS: driver.TLSPrefer,
		Options: map[string]string{"authSource": "admin"}}
	cfg.Database = fmt.Sprintf("rida_bk_%d", time.Now().UnixNano())
	restored := cfg.Database + "_r"
	d, _ := driver.Lookup("mongodb")
	setup, err := d.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer setup.Close(ctx)
	maker := setup.(driver.DatabaseMaker)
	t.Cleanup(func() {
		_ = maker.DropDatabase(context.Background(), cfg.Database)
		_ = maker.DropDatabase(context.Background(), restored)
	})
	st, err := setup.Query(ctx, `db.orders.insertMany([{n: 1, total: NumberDecimal("9.50")}, {n: 2, total: NumberDecimal("12")}])`)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()

	mgr := core.NewManager(core.Options{})
	sess, err := mgr.Connect(ctx, "mongodb", cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Disconnect(ctx, sess.ID)
	history := &historyRecorder{sessions: map[string]store.Connection{}}
	history.track(sess.ID, store.Connection{Name: "docs", Driver: "mongodb"})
	backups := make(chan BackupProgress, 1000)
	restores := make(chan RestoreProgress, 1000)
	log := slog.New(slog.DiscardHandler)
	bs := &BackupService{mgr: mgr, history: history, log: log, emit: func(p BackupProgress) { backups <- p }}
	rs := &RestoreService{backups: bs, mgr: mgr, history: history, log: log, emit: func(p RestoreProgress) { restores <- p }}

	prep, err := bs.Prepare(ctx, sess.ID)
	if err != nil || !prep.Script || !prep.Structure || prep.Ext != ".js" || prep.Database != cfg.Database || prep.Problem != "" {
		t.Fatalf("prep = %+v, %v", prep, err)
	}
	if _, err := bs.Start(sess.ID, backup.Options{Format: backup.FormatPlain, Dir: prep.Dir, FileName: "docs.js", Data: true, Verify: true}); err != nil {
		t.Fatal(err)
	}
	end := waitBackup(t, backups)
	if end.State != "done" || end.Info.Meta.Verified != backup.VerifyPassed {
		t.Fatalf("backup ended %+v", end)
	}
	check, err := rs.Inspect(ctx, sess.ID, end.Info.Path)
	if err != nil || !check.NewDatabase || check.ToolProblem != "" || len(check.Archive.Tables) != 1 || check.Archive.Tables[0].Rows != 2 {
		t.Fatalf("check = %+v, %v", check, err)
	}
	if _, err := rs.Start(sess.ID, backup.RestoreOptions{Path: end.Info.Path, Into: backup.IntoNew, Database: restored}); err != nil {
		t.Fatal(err)
	}
	for r := range restores {
		if r.State == "running" {
			continue
		}
		if r.State != "done" {
			t.Fatalf("restore ended %+v", r)
		}
		break
	}
	_, rows, _, err := mgr.QueryReadOnly(ctx, sess.ID, `db.runCommand({count: "orders"})`, nil, 10, 5*time.Second)
	if err != nil || len(rows) != 1 {
		t.Fatalf("%v %v", rows, err)
	}
	if dbs, _ := maker.Databases(ctx); !slices.Contains(dbs, restored) {
		t.Errorf("no %s among %v", restored, dbs)
	}
}

// TestClickHouseBackupAndRestore backs a ClickHouse database up and
// restores it into a new one, through the services, when
// RIDA_TEST_CLICKHOUSE=1.
func TestClickHouseBackupAndRestore(t *testing.T) {
	if os.Getenv("RIDA_TEST_CLICKHOUSE") != "1" {
		t.Skip("set RIDA_TEST_CLICKHOUSE=1 to test against ClickHouse")
	}
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	cfg := driver.ConnConfig{Host: "127.0.0.1", Port: 8123, User: "rida", Password: "rida"}
	d, _ := driver.Lookup("clickhouse")
	setup, err := d.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer setup.Close(ctx)
	maker := setup.(driver.DatabaseMaker)
	cfg.Database = fmt.Sprintf("rida_bk_%d", time.Now().UnixNano())
	restored := cfg.Database + "_r"
	if err := maker.CreateDatabase(ctx, cfg.Database); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = maker.DropDatabase(context.Background(), cfg.Database)
		_ = maker.DropDatabase(context.Background(), restored)
	})
	for _, q := range []string{
		"CREATE TABLE " + cfg.Database + ".orders (n UInt32, total Decimal(10, 2)) ENGINE = MergeTree ORDER BY n",
		"INSERT INTO " + cfg.Database + ".orders VALUES (1, 9.5), (2, 12)",
	} {
		st, err := setup.Query(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		st.Close()
	}

	mgr := core.NewManager(core.Options{})
	sess, err := mgr.Connect(ctx, "clickhouse", cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Disconnect(ctx, sess.ID)
	history := &historyRecorder{sessions: map[string]store.Connection{}}
	history.track(sess.ID, store.Connection{Name: "events", Driver: "clickhouse"})
	backups := make(chan BackupProgress, 1000)
	restores := make(chan RestoreProgress, 1000)
	log := slog.New(slog.DiscardHandler)
	bs := &BackupService{mgr: mgr, history: history, log: log, emit: func(p BackupProgress) { backups <- p }}
	rs := &RestoreService{backups: bs, mgr: mgr, history: history, log: log, emit: func(p RestoreProgress) { restores <- p }}

	prep, err := bs.Prepare(ctx, sess.ID)
	if err != nil || !prep.Script || !prep.Structure || prep.Ext != ".sql" || prep.Database != cfg.Database || prep.Problem != "" {
		t.Fatalf("prep = %+v, %v", prep, err)
	}
	if _, err := bs.Start(sess.ID, backup.Options{Format: backup.FormatPlain, Dir: prep.Dir, FileName: "events.sql", Data: true, Verify: true}); err != nil {
		t.Fatal(err)
	}
	end := waitBackup(t, backups)
	if end.State != "done" || end.Info.Meta.Verified != backup.VerifyPassed {
		t.Fatalf("backup ended %+v", end)
	}
	check, err := rs.Inspect(ctx, sess.ID, end.Info.Path)
	if err != nil || !check.NewDatabase || check.ToolProblem != "" || len(check.Archive.Tables) != 1 || check.Archive.Tables[0].Rows != 2 {
		t.Fatalf("check = %+v, %v", check, err)
	}
	if _, err := rs.Start(sess.ID, backup.RestoreOptions{Path: end.Info.Path, Into: backup.IntoNew, Database: restored}); err != nil {
		t.Fatal(err)
	}
	for r := range restores {
		if r.State == "running" {
			continue
		}
		if r.State != "done" {
			t.Fatalf("restore ended %+v", r)
		}
		break
	}
	_, rows, _, err := mgr.QueryReadOnly(ctx, sess.ID, "SELECT sum(total) FROM "+restored+".orders", nil, 10, 5*time.Second)
	if err != nil || len(rows) != 1 || rows[0][0] == nil || *rows[0][0] != "21.50" {
		t.Fatalf("%v %v", rows, err)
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
