package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/suberahq/rida/internal/driver"
	hk "github.com/suberahq/rida/internal/driver/healthkit"
)

const (
	// freeWarn is the share of the file that may be free pages before
	// VACUUM is worth suggesting, when they come to at least freeMin.
	freeWarn = 0.25
	freeMin  = 1 << 20
	// walWarn is how large the write-ahead log may grow before a
	// checkpoint is worth suggesting.
	walWarn = 100 << 20
	// largestShown is how many tables Largest lists.
	largestShown = 10
)

const (
	aboutIntegrity = "SQLite's quick_check reads every page and index entry and reports what is damaged. A damaged file loses rows, or answers wrongly."
	aboutFKs       = "Rows whose foreign key points at a row that does not exist, as PRAGMA foreign_key_check finds them. SQLite checks foreign keys only on connections that turn them on, so others can leave such rows."
	aboutFree      = "Pages freed by deletes that the file keeps. SQLite reuses them, but the file does not shrink until VACUUM writes it again."
	aboutStats     = "The statistics ANALYZE gathers, which SQLite's query planner uses to choose between indexes. Without them it guesses."
	aboutFKIndexes = "Foreign keys whose columns no index starts with. Deleting or changing a row they point at reads the whole table to find the rows pointing at it."
	aboutWAL       = "The write-ahead log, which SQLite folds back into the file at checkpoints. A reader that stays open keeps it growing."
)

// Health checks the file's integrity, foreign keys, free space,
// statistics, indexes on foreign keys and write-ahead log.
func (c *sqliteConn) Health(ctx context.Context) (driver.Health, error) {
	h := hk.New("SQLite")
	var pageSize, pages, free int64
	var journal string
	for _, q := range []struct {
		sql string
		out any
	}{{"PRAGMA page_size", &pageSize}, {"PRAGMA page_count", &pages}, {"PRAGMA freelist_count", &free}, {"PRAGMA journal_mode", &journal}} {
		if err := c.conn.QueryRowContext(ctx, q.sql).Scan(q.out); err != nil {
			return h, err
		}
	}
	h.DatabaseBytes = pages * pageSize
	tables, err := c.tables(ctx)
	if err != nil {
		return h, err
	}
	sizes := c.tableSizes(ctx)
	for _, t := range tables {
		if n, ok := sizes[t]; ok {
			h.Largest = append(h.Largest, driver.LargeTable{Schema: Main, Name: t, Bytes: n})
		}
	}
	sort.SliceStable(h.Largest, func(i, j int) bool { return h.Largest[i].Bytes > h.Largest[j].Bytes })
	if len(h.Largest) > largestShown {
		h.Largest = h.Largest[:largestShown]
	}

	walBytes := int64(-1)
	if strings.EqualFold(journal, "wal") {
		if fi, err := os.Stat(c.path + "-wal"); err == nil {
			walBytes = fi.Size()
		} else {
			walBytes = 0
		}
	}
	indexes := 0
	_ = c.conn.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type = 'index'`).Scan(&indexes)

	h.Checks = append(h.Checks,
		c.checkIntegrity(ctx),
		c.checkForeignKeys(ctx),
		checkFree(pages, free, pageSize),
		c.checkStats(ctx, tables, indexes),
		c.checkFKIndexes(ctx, tables, sizes),
		checkWAL(journal, walBytes),
	)

	freeNote := "Nothing to reclaim"
	if free > 0 {
		freeNote = hk.ByteSize(free*pageSize) + " reusable"
	}
	journalNote := "Rollback journal"
	if walBytes >= 0 {
		journalNote = "Log " + hk.ByteSize(walBytes)
	}
	h.Figures = []driver.HealthFigure{
		{Label: "File size", Value: hk.ByteSize(h.DatabaseBytes), Note: hk.Number(pages) + " pages of " + hk.ByteSize(pageSize)},
		{Label: "Free pages", Value: hk.Percent(share(free, pages)), Note: freeNote},
		{Label: "Journal", Value: strings.ToUpper(journal), Note: journalNote},
		{Label: "Tables", Value: hk.Number(int64(len(tables))), Note: hk.Many(indexes, "index", "indexes")},
	}
	return h, nil
}

func share(n, of int64) float64 {
	if of <= 0 {
		return 0
	}
	return float64(n) / float64(of)
}

// tableSizes are each table's bytes with its indexes, from dbstat; none
// when SQLite was built without it.
func (c *sqliteConn) tableSizes(ctx context.Context) map[string]int64 {
	out := map[string]int64{}
	rows, err := c.conn.QueryContext(ctx, `SELECT s.tbl_name, sum(d.pgsize) FROM dbstat AS d
		JOIN sqlite_schema AS s ON s.name = d.name GROUP BY s.tbl_name`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var n int64
		if rows.Scan(&name, &n) == nil {
			out[name] = n
		}
	}
	return out
}

// checkIntegrity fails on what quick_check finds damaged.
func (c *sqliteConn) checkIntegrity(ctx context.Context) driver.HealthCheck {
	ch := hk.Check("integrity", "File integrity", aboutIntegrity)
	rows, err := c.conn.QueryContext(ctx, "PRAGMA quick_check(50)")
	if err != nil {
		return hk.Skipped(ch.ID, ch.Name, ch.About, "quick_check could not run: "+err.Error())
	}
	defer rows.Close()
	for rows.Next() {
		var line string
		if rows.Scan(&line) != nil || line == "ok" {
			continue
		}
		ch.Items = append(ch.Items, driver.HealthItem{Detail: line, Bytes: -1})
	}
	if err := rows.Err(); err != nil {
		return hk.Skipped(ch.ID, ch.Name, ch.About, "quick_check could not run: "+err.Error())
	}
	if len(ch.Items) == 0 {
		ch.Detail = "quick_check found nothing damaged"
		return ch
	}
	ch.Status = driver.HealthFail
	ch.Detail = hk.Many(len(ch.Items), "problem", "problems") + " found; restore the file from a backup, or copy what reads with .recover in the sqlite3 shell"
	return ch
}

// checkForeignKeys fails on rows pointing at rows that do not exist.
func (c *sqliteConn) checkForeignKeys(ctx context.Context) driver.HealthCheck {
	ch := hk.Check("foreign-keys", "Broken foreign keys", aboutFKs)
	rows, err := c.conn.QueryContext(ctx, `SELECT "table", parent, count(*) FROM pragma_foreign_key_check GROUP BY "table", parent ORDER BY 3 DESC`)
	if err != nil {
		return hk.Skipped(ch.ID, ch.Name, ch.About, "foreign_key_check could not run: "+err.Error())
	}
	defer rows.Close()
	var total int64
	for rows.Next() {
		var table, parent string
		var n int64
		if rows.Scan(&table, &parent, &n) != nil {
			continue
		}
		total += n
		ch.Items = append(ch.Items, driver.HealthItem{Schema: Main, Name: table,
			Detail: hk.Many(int(n), "row points", "rows point") + " at no row of " + parent, Bytes: -1})
	}
	if len(ch.Items) == 0 {
		ch.Detail = "Every foreign key points at a row"
		return ch
	}
	ch.Status = driver.HealthFail
	ch.Detail = hk.Many(int(total), "row points", "rows point") + " at rows that do not exist, in " + hk.Many(len(ch.Items), "table", "tables")
	ch.Items = hk.Limit(ch.Items)
	ch.Action, ch.ActionLabel = driver.HealthActionTables, "Open"
	return ch
}

// checkFree suggests VACUUM when much of the file is free pages.
func checkFree(pages, free, pageSize int64) driver.HealthCheck {
	ch := hk.Check("free-space", "Free space in the file", aboutFree)
	s := share(free, pages)
	if s < freeWarn || free*pageSize < freeMin {
		ch.Detail = hk.Percent(s) + " of the file is free pages"
		return ch
	}
	ch.Status = driver.HealthWarning
	ch.Detail = fmt.Sprintf("%s of the file, %s, is free pages; VACUUM writes the file again without them, and needs as much free disk as the file takes",
		hk.Percent(s), hk.ByteSize(free*pageSize))
	ch.Action, ch.ActionLabel, ch.SQL = driver.HealthActionSQL, "Open VACUUM", "VACUUM;"
	return ch
}

// checkStats warns when no table has statistics though indexes exist.
func (c *sqliteConn) checkStats(ctx context.Context, tables []string, indexes int) driver.HealthCheck {
	ch := hk.Check("statistics", "Planner statistics", aboutStats)
	if len(tables) == 0 || indexes == 0 {
		ch.Status, ch.Detail = driver.HealthSkipped, "No indexes to choose between"
		return ch
	}
	var analyzed []string
	rows, err := c.conn.QueryContext(ctx, "SELECT DISTINCT tbl FROM sqlite_stat1")
	if err == nil {
		for rows.Next() {
			var t string
			if rows.Scan(&t) == nil {
				analyzed = append(analyzed, t)
			}
		}
		rows.Close()
	}
	if len(analyzed) > 0 {
		ch.Detail = "ANALYZE has gathered statistics on " + hk.Many(len(analyzed), "table", "tables")
		return ch
	}
	ch.Status = driver.HealthWarning
	ch.Detail = "ANALYZE has never run, so the query planner guesses which index to use"
	ch.Action, ch.ActionLabel, ch.SQL = driver.HealthActionSQL, "Open ANALYZE", "ANALYZE;"
	return ch
}

// checkFKIndexes warns about foreign keys on large tables that no index
// starts with.
func (c *sqliteConn) checkFKIndexes(ctx context.Context, tables []string, sizes map[string]int64) driver.HealthCheck {
	ch := hk.Check("fk-indexes", "Foreign keys without an index", aboutFKIndexes)
	var create []string
	for _, t := range tables {
		if sizes[t] < hk.UnusedMinBytes {
			continue
		}
		fks, err := c.foreignKeys(ctx, t)
		if err != nil || len(fks) == 0 {
			continue
		}
		leads, rowidCol := c.indexLeads(ctx, t)
		for _, fk := range fks {
			if covered(fk.Columns, leads) || len(fk.Columns) == 1 && fk.Columns[0] == rowidCol {
				continue
			}
			ch.Items = append(ch.Items, driver.HealthItem{Schema: Main, Name: t, Table: t,
				Detail: strings.Join(fk.Columns, ", ") + " → " + fk.RefTable, Bytes: sizes[t]})
			q := dialect{}.QuoteIdent
			cols := make([]string, len(fk.Columns))
			for i, col := range fk.Columns {
				cols[i] = q(col)
			}
			create = append(create, "CREATE INDEX "+q(t+"_"+strings.Join(fk.Columns, "_")+"_idx")+" ON "+q(t)+" ("+strings.Join(cols, ", ")+");")
		}
	}
	if len(ch.Items) == 0 {
		ch.Detail = "Every foreign key of a table over " + hk.ByteSize(hk.UnusedMinBytes) + " has an index"
		return ch
	}
	ch.Status = driver.HealthWarning
	ch.Detail = hk.Many(len(ch.Items), "foreign key has", "foreign keys have") + " no index, so changing the rows they point at reads their whole table"
	ch.Items = hk.Limit(ch.Items)
	ch.Action, ch.ActionLabel, ch.SQL = driver.HealthActionSQL, "Review indexes", strings.Join(create, "\n")
	return ch
}

// indexLeads are the column lists of a table's indexes, and its rowid
// column when it has an INTEGER PRIMARY KEY.
func (c *sqliteConn) indexLeads(ctx context.Context, table string) ([][]string, string) {
	var leads [][]string
	rows, err := c.conn.QueryContext(ctx, `SELECT il.name, ii.name FROM pragma_index_list(?1) AS il, pragma_index_info(il.name) AS ii
		ORDER BY il.name, ii.seqno`, table)
	if err == nil {
		at := map[string]int{}
		for rows.Next() {
			var idx string
			var col sql.NullString
			if rows.Scan(&idx, &col) != nil {
				continue
			}
			i, ok := at[idx]
			if !ok {
				i = len(leads)
				at[idx] = i
				leads = append(leads, nil)
			}
			leads[i] = append(leads[i], col.String)
		}
		rows.Close()
	}
	rowid := ""
	if cols, err := c.columnInfo(ctx, table); err == nil {
		var pk []columnInfo
		for _, col := range cols {
			if col.pk > 0 {
				pk = append(pk, col)
			}
		}
		if len(pk) == 1 && strings.EqualFold(pk[0].typ, "integer") {
			rowid = pk[0].name
		}
	}
	return leads, rowid
}

// covered says whether an index starts with cols, in any order.
func covered(cols []string, leads [][]string) bool {
	for _, l := range leads {
		if len(l) < len(cols) {
			continue
		}
		head := slices.Clone(l[:len(cols)])
		want := slices.Clone(cols)
		slices.Sort(head)
		slices.Sort(want)
		if slices.Equal(head, want) {
			return true
		}
	}
	return false
}

// checkWAL warns when the write-ahead log has grown large.
func checkWAL(journal string, walBytes int64) driver.HealthCheck {
	ch := hk.Check("wal", "Write-ahead log", aboutWAL)
	if walBytes < 0 {
		ch.Status, ch.Detail = driver.HealthSkipped, "The file uses a "+strings.ToLower(journal)+" journal, not a write-ahead log"
		return ch
	}
	if walBytes < walWarn {
		ch.Detail = "The log holds " + hk.ByteSize(walBytes)
		return ch
	}
	ch.Status = driver.HealthWarning
	ch.Detail = "The log has grown to " + hk.ByteSize(walBytes) + "; a checkpoint folds it into the file, once no reader holds it open"
	ch.Action, ch.ActionLabel, ch.SQL = driver.HealthActionSQL, "Open checkpoint", "PRAGMA wal_checkpoint(TRUNCATE);"
	return ch
}
