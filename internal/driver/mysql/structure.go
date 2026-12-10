package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// columnMeta is what a column's definition says beyond its type, null and
// default, which restating the column must keep.
type columnMeta struct {
	extra, comment, collation string
}

func (c *mysqlConn) columnMetas(ctx context.Context, schema, table string) (map[string]columnMeta, error) {
	rows, err := c.queryRows(ctx, `SELECT COLUMN_NAME, EXTRA, COLUMN_COMMENT, COALESCE(COLLATION_NAME, '')
		FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?`, schema, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]columnMeta{}
	for rows.Next() {
		var name string
		var m columnMeta
		if err := rows.Scan(&name, &m.extra, &m.comment, &m.collation); err != nil {
			return nil, err
		}
		out[name] = m
	}
	return out, rows.Err()
}

// atLeast reports whether the server is MySQL (not MariaDB) of at least
// the version given.
func (c *mysqlConn) atLeast(major, minor, patch int) bool {
	if c.mariadb {
		return false
	}
	var v [3]int
	for i, part := range strings.SplitN(strings.SplitN(c.version, "-", 2)[0], ".", 3) {
		v[i], _ = strconv.Atoi(part)
	}
	return slices.Compare(v[:], []int{major, minor, patch}) >= 0
}

// mariaAtLeast is atLeast for MariaDB.
func (c *mysqlConn) mariaAtLeast(major, minor int) bool {
	if !c.mariadb {
		return false
	}
	var v [2]int
	for i, part := range strings.SplitN(c.version, ".", 3)[:2] {
		v[i], _ = strconv.Atoi(part)
	}
	return slices.Compare(v[:], []int{major, minor}) >= 0
}

var (
	stringType  = regexp.MustCompile(`(?i)^(var)?char\b|^(tiny|medium|long)?text\b|^enum\(|^set\(`)
	varcharLen  = regexp.MustCompile(`(?i)^varchar\((\d+)\)$`)
	onUpdate    = regexp.MustCompile(`(?i)\bon update (\S+)`)
	exprDefault = regexp.MustCompile(`^\(.*\)$`)
)

// cost is what one change makes MySQL do to the table.
type cost int

const (
	instant cost = iota // metadata only
	inPlace             // rebuilt in place; reads and writes go on
	copied              // copied; writes wait until done
)

func (c *mysqlConn) PlanStructure(ctx context.Context, o driver.Object, changes []driver.ColumnChange) (driver.StructurePlan, error) {
	if c.InTransaction() {
		return driver.StructurePlan{}, driver.ErrInTransaction
	}
	cur, err := c.Structure(ctx, o)
	if err != nil {
		return driver.StructurePlan{}, err
	}
	metas, err := c.columnMetas(ctx, o.Schema, o.Name)
	if err != nil {
		return driver.StructurePlan{}, err
	}
	return c.plan(o, cur, metas, changes)
}

// plan turns changes into one ALTER TABLE, which InnoDB makes all at once
// or not at all: MySQL commits DDL as it goes, so separate statements
// could stop half done.
func (c *mysqlConn) plan(o driver.Object, cur driver.TableStructure, metas map[string]columnMeta, changes []driver.ColumnChange) (driver.StructurePlan, error) {
	p := driver.StructurePlan{Statements: []string{}, Warnings: []string{}}
	cols := map[string]driver.StructColumn{}
	final := map[string]bool{}
	for _, col := range cur.Columns {
		cols[col.Name] = col
		final[col.Name] = true
	}
	q := quoteIdent
	var drops, renames, alters, adds []string
	var renameTo []string
	added, changed, dropped := 0, 0, 0
	seen := map[string]bool{}
	worst := instant
	rebuilt := []string{}
	note := func(k cost, what string) {
		worst = max(worst, k)
		if k == inPlace {
			rebuilt = append(rebuilt, what)
		}
	}
	dropCost, addCost := instant, instant
	if !c.atLeast(8, 0, 29) && !c.mariaAtLeast(10, 4) {
		dropCost = inPlace
	}
	if !c.atLeast(8, 0, 12) && !c.mariaAtLeast(10, 3) {
		addCost = inPlace
	}

	for _, ch := range changes {
		ch.Name = strings.TrimSpace(ch.Name)
		ch.NewName = strings.TrimSpace(ch.NewName)
		ch.Type = strings.TrimSpace(ch.Type)
		ch.Default = strings.TrimSpace(ch.Default)

		if ch.Name == "" {
			if ch.Drop {
				continue
			}
			if ch.NewName == "" {
				return p, errors.New("a new column needs a name")
			}
			if ch.Type == "" {
				return p, fmt.Errorf("the new column %s needs a type", ch.NewName)
			}
			if err := checkName(ch.NewName); err != nil {
				return p, err
			}
			if !driver.ValidTypeName(ch.Type) && !enumType.MatchString(ch.Type) {
				return p, fmt.Errorf("%s is not a type Rida can write", ch.Type)
			}
			clause := "ADD COLUMN " + q(ch.NewName) + " " + ch.Type
			if ch.NotNull {
				clause += " NOT NULL"
			}
			if ch.Default != "" {
				clause += " DEFAULT " + ch.Default
			}
			if exprDefault.MatchString(ch.Default) {
				note(inPlace, "adding "+ch.NewName)
			} else {
				note(addCost, "adding "+ch.NewName)
			}
			if ch.NotNull && ch.Default == "" && cur.RowEstimate != 0 {
				p.Warnings = append(p.Warnings, fmt.Sprintf(
					"%s is NOT NULL without a default, so the rows already in %s get its type's empty value: 0, '' or a zero date.", ch.NewName, o.Name))
			}
			if final[ch.NewName] || seen[ch.NewName] {
				return p, fmt.Errorf("%s already has a column named %s", o.Name, ch.NewName)
			}
			seen[ch.NewName] = true
			adds = append(adds, clause)
			added++
			continue
		}

		col, ok := cols[ch.Name]
		if !ok {
			return p, fmt.Errorf("%s has no column %s; read the structure again", o.Name, ch.Name)
		}
		if ch.Drop {
			drops = append(drops, "DROP COLUMN "+q(col.Name))
			delete(final, col.Name)
			dropped++
			note(dropCost, "dropping "+col.Name)
			for _, v := range col.Views {
				p.Warnings = append(p.Warnings, fmt.Sprintf("%s reads %s, so the view stops working until it is changed.", v, col.Name))
			}
			for _, k := range col.Keys {
				if strings.HasPrefix(k, "fk") {
					p.Warnings = append(p.Warnings, fmt.Sprintf("%s is in a foreign key (%s), so dropping it fails until the key is dropped.", col.Name, k))
				}
			}
			if slices.Contains(col.Keys, "pk") {
				note(copied, "")
				p.Warnings = append(p.Warnings, fmt.Sprintf("%s is in the primary key, so the key changes and the table is copied.", col.Name))
			}
			continue
		}

		name := col.Name
		renamed := ch.NewName != "" && ch.NewName != col.Name
		if renamed {
			if err := checkName(ch.NewName); err != nil {
				return p, err
			}
			delete(final, col.Name)
			renameTo = append(renameTo, ch.NewName)
			name = ch.NewName
		}
		typ := col.Type
		typeChanged := ch.Type != "" && !strings.EqualFold(ch.Type, col.Type)
		if typeChanged {
			if !driver.ValidTypeName(ch.Type) && !enumType.MatchString(ch.Type) {
				return p, fmt.Errorf("%s is not a type Rida can write", ch.Type)
			}
			typ = ch.Type
		}
		defaultChanged := ch.Default != col.Default
		nullChanged := ch.NotNull != col.NotNull
		if !renamed && !typeChanged && !defaultChanged && !nullChanged {
			continue
		}
		changed++
		if col.Generated != "" && (typeChanged || defaultChanged || nullChanged) {
			return p, fmt.Errorf("%s is a generated column; Rida only renames it", col.Name)
		}
		if col.Identity != "" && defaultChanged {
			return p, fmt.Errorf("%s is numbered by AUTO_INCREMENT, so it has no default to change", col.Name)
		}
		// A rename or a new default alone is metadata only. MySQL takes
		// neither name in ALTER COLUMN for a column renamed in the same
		// statement, so both together restate the column.
		if !typeChanged && !nullChanged && !(renamed && defaultChanged) {
			switch {
			case renamed:
				renames = append(renames, "RENAME COLUMN "+q(col.Name)+" TO "+q(name))
			case ch.Default == "":
				alters = append(alters, "ALTER COLUMN "+q(col.Name)+" DROP DEFAULT")
			default:
				alters = append(alters, "ALTER COLUMN "+q(col.Name)+" SET DEFAULT "+ch.Default)
			}
			continue
		}
		// The rest restates the whole column, keeping what it says
		// beyond its type, null and default.
		m := metas[col.Name]
		def := q(name) + " " + typ
		if m.collation != "" && stringType.MatchString(typ) {
			def += " COLLATE " + m.collation
		}
		if ch.NotNull {
			def += " NOT NULL"
		} else {
			def += " NULL"
		}
		if col.Identity == "" && ch.Default != "" {
			def += " DEFAULT " + ch.Default
		}
		if strings.Contains(strings.ToLower(m.extra), "auto_increment") {
			def += " AUTO_INCREMENT"
		}
		if u := onUpdate.FindStringSubmatch(m.extra); u != nil {
			def += " ON UPDATE " + u[1]
		}
		if strings.Contains(strings.ToUpper(m.extra), "INVISIBLE") {
			def += " INVISIBLE"
		}
		if m.comment != "" {
			def += " COMMENT '" + strings.NewReplacer(`\`, `\\`, `'`, `''`).Replace(m.comment) + "'"
		}
		alters = append(alters, "CHANGE COLUMN "+q(col.Name)+" "+def)
		switch {
		case typeChanged && widened(col.Type, typ), !typeChanged && !nullChanged:
			note(instant, "")
		case typeChanged:
			note(copied, "")
			p.Warnings = append(p.Warnings, fmt.Sprintf(
				"%s is converted to %s; a value that does not fit stops the change.", name, typ))
			for _, k := range col.Keys {
				if strings.HasPrefix(k, "fk") {
					p.Warnings = append(p.Warnings, fmt.Sprintf(
						"%s is in a foreign key (%s); changing its type fails unless the other side has the same type.", col.Name, k))
				}
			}
		default:
			note(inPlace, "changing "+name)
		}
		if nullChanged {
			if ch.NotNull {
				p.Warnings = append(p.Warnings, fmt.Sprintf("Setting %s NOT NULL fails if any row has no value in it.", name))
			} else if slices.Contains(col.Keys, "pk") {
				return p, fmt.Errorf("%s is in the primary key, which needs it NOT NULL", col.Name)
			}
		}
	}

	for i, to := range renameTo {
		if final[to] {
			return p, fmt.Errorf("%s already has a column named %s", o.Name, to)
		}
		if slices.Contains(renameTo[:i], to) || seen[to] {
			return p, fmt.Errorf("two columns would be named %s", to)
		}
	}
	clauses := slices.Concat(drops, renames, alters, adds)
	if len(clauses) == 0 {
		return p, driver.ErrNoChanges
	}
	p.Statements = append(p.Statements, "ALTER TABLE "+qualified(o.Schema, o.Name)+"\n  "+strings.Join(clauses, ",\n  ")+";")
	p.Runs = "Changes run as one ALTER TABLE, which MySQL makes all at once: all of them, or none."
	switch worst {
	case copied:
		p.Rewrites = true
		p.Lock = "Blocks writes while the table is copied; reads go on"
	case inPlace:
		p.Lock = "Brief at the start and end; reads and writes go on while the table is rebuilt"
		p.Warnings = append(p.Warnings, fmt.Sprintf("%s rebuilds %s in place, which takes a while on a large table.",
			upperFirst(strings.Join(rebuilt, " and ")), o.Name))
	default:
		p.Lock = "Brief, metadata only"
	}
	var parts []string
	for _, x := range []struct {
		n    int
		verb string
	}{{added, "added"}, {changed, "changed"}, {dropped, "dropped"}} {
		if x.n == 1 {
			parts = append(parts, "1 column "+x.verb)
		} else if x.n > 1 {
			parts = append(parts, fmt.Sprintf("%d columns %s", x.n, x.verb))
		}
	}
	p.Summary = strings.Join(parts, ", ")
	return p, nil
}

// enumType is an enum or set with its values, which ValidTypeName does
// not take.
var enumType = regexp.MustCompile(`(?i)^(enum|set)\(\s*'(?:[^'\\]|''|\\.)*'(\s*,\s*'(?:[^'\\]|''|\\.)*')*\s*\)$`)

// widened reports whether a type change is one MySQL makes without
// copying: a longer VARCHAR that needs no more length bytes, or an enum or
// set with values added at the end.
func widened(from, to string) bool {
	a, b := varcharLen.FindStringSubmatch(from), varcharLen.FindStringSubmatch(to)
	if a != nil && b != nil {
		n, _ := strconv.Atoi(a[1])
		m, _ := strconv.Atoi(b[1])
		// Lengths are in characters; four bytes each is the worst case.
		return m >= n && (m*4 <= 255) == (n*4 <= 255)
	}
	fa, fb := strings.ToLower(from), strings.ToLower(to)
	if (strings.HasPrefix(fa, "enum(") && strings.HasPrefix(fb, "enum(")) || (strings.HasPrefix(fa, "set(") && strings.HasPrefix(fb, "set(")) {
		return strings.HasPrefix(fb[:len(fb)-1], fa[:len(fa)-1]+",")
	}
	return false
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func checkName(name string) error {
	if len(name) > 64 {
		return fmt.Errorf("%s is longer than MySQL's 64-character limit for names", name)
	}
	if strings.HasSuffix(name, " ") {
		return fmt.Errorf("a column name cannot end with a space")
	}
	return nil
}

func (c *mysqlConn) ApplyStructure(ctx context.Context, o driver.Object, changes []driver.ColumnChange, lockWait time.Duration) (driver.StructurePlan, error) {
	p, err := c.PlanStructure(ctx, o, changes)
	if err != nil {
		return p, err
	}
	var old sql.NullInt64
	if err := c.queryRow(ctx, "SELECT @@SESSION.lock_wait_timeout", nil, &old); err != nil {
		return p, err
	}
	secs := max(int64((lockWait+time.Second-1)/time.Second), 1)
	if err := c.exec(ctx, fmt.Sprintf("SET SESSION lock_wait_timeout = %d", secs)); err != nil {
		return p, err
	}
	defer func() {
		if old.Valid {
			_ = c.exec(context.WithoutCancel(ctx), fmt.Sprintf("SET SESSION lock_wait_timeout = %d", old.Int64))
		}
	}()
	for _, stmt := range p.Statements {
		if err := c.exec(ctx, strings.TrimSuffix(stmt, ";")); err != nil {
			if errNumber(err) == 1205 {
				return p, driver.ErrTableBusy
			}
			return p, err
		}
	}
	return p, nil
}
