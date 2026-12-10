package mssql

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

var (
	// maxType is a type of unbounded length, which ValidTypeName does not
	// take.
	maxType = regexp.MustCompile(`(?i)^(n?varchar|varbinary)\s*\(\s*max\s*\)$`)
	varLen  = regexp.MustCompile(`(?i)^(n?varchar|varbinary)\s*\(\s*(\d+|max)\s*\)$`)
	textual = regexp.MustCompile(`(?i)^n?(var)?char\b|^n?text\b`)
)

func validType(typ string) bool { return driver.ValidTypeName(typ) || maxType.MatchString(typ) }

// sameType compares types as written, ignoring case and spaces.
func sameType(a, b string) bool {
	n := func(s string) string { return strings.ToLower(strings.ReplaceAll(s, " ", "")) }
	return n(a) == n(b)
}

// widened reports whether a type change only lengthens a variable-length
// type, which SQL Server makes in the metadata.
func widened(from, to string) bool {
	a, b := varLen.FindStringSubmatch(from), varLen.FindStringSubmatch(to)
	if a == nil || b == nil || !strings.EqualFold(a[1], b[1]) || strings.EqualFold(a[2], "max") || strings.EqualFold(b[2], "max") {
		return false
	}
	n, _ := strconv.Atoi(a[2])
	m, _ := strconv.Atoi(b[2])
	return m >= n
}

// structInfo is what planning needs beyond Structure: each column's
// collation, default constraint and indexes.
type structInfo struct {
	collation, defaultName map[string]string
	indexes                map[string][]string
	// quickAdd is true when a NOT NULL column with a default is added in
	// the metadata, as Enterprise and Azure editions do.
	quickAdd bool
}

func (c *msConn) structInfo(ctx context.Context, o driver.Object) (structInfo, error) {
	in := structInfo{collation: map[string]string{}, defaultName: map[string]string{}, indexes: map[string][]string{}}
	table := dialect{}.table(o.Schema, o.Name)
	rows, err := c.queryRows(ctx, `SELECT c.name, ISNULL(c.collation_name, ''), ISNULL(d.name, '')
		FROM sys.columns c LEFT JOIN sys.default_constraints d ON d.object_id = c.default_object_id
		WHERE c.object_id = OBJECT_ID(@p1)`, table)
	if err != nil {
		return in, err
	}
	for rows.Next() {
		var name, coll, dflt string
		if err := rows.Scan(&name, &coll, &dflt); err != nil {
			rows.Close()
			return in, err
		}
		in.collation[name], in.defaultName[name] = coll, dflt
	}
	rows.Close()
	rows, err = c.queryRows(ctx, `SELECT DISTINCT c.name, i.name FROM sys.indexes i
		JOIN sys.index_columns ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id
		JOIN sys.columns c ON c.object_id = ic.object_id AND c.column_id = ic.column_id
		WHERE i.object_id = OBJECT_ID(@p1) AND i.name IS NOT NULL ORDER BY 2`, table)
	if err != nil {
		return in, err
	}
	for rows.Next() {
		var col, idx string
		if err := rows.Scan(&col, &idx); err != nil {
			rows.Close()
			return in, err
		}
		in.indexes[col] = append(in.indexes[col], idx)
	}
	rows.Close()
	var edition int
	if c.queryRow(ctx, "SELECT CAST(SERVERPROPERTY('EngineEdition') AS int)", nil, &edition) == nil {
		in.quickAdd = edition == 3 || edition == 5 || edition == 8
	}
	return in, nil
}

func (c *msConn) PlanStructure(ctx context.Context, o driver.Object, changes []driver.ColumnChange) (driver.StructurePlan, error) {
	if c.InTransaction() {
		return driver.StructurePlan{}, driver.ErrInTransaction
	}
	cur, err := c.Structure(ctx, o)
	if err != nil {
		return driver.StructurePlan{}, err
	}
	in, err := c.structInfo(ctx, o)
	if err != nil {
		return driver.StructurePlan{}, err
	}
	return plan(o, cur, in, changes)
}

// plan turns changes into statements, run in order in one transaction:
// drops, then default constraints that are in the way, renames, column
// changes, defaults, and new columns.
func plan(o driver.Object, cur driver.TableStructure, in structInfo, changes []driver.ColumnChange) (driver.StructurePlan, error) {
	p := driver.StructurePlan{Statements: []string{}, Warnings: []string{}}
	q := dialect{}.QuoteIdent
	table := dialect{}.table(o.Schema, o.Name)
	alter := "ALTER TABLE " + table + " "
	cols := map[string]driver.StructColumn{}
	final := map[string]bool{}
	for _, col := range cur.Columns {
		cols[col.Name] = col
		final[col.Name] = true
	}
	var drops, unDefault, renames, alters, defaults, adds []string
	var renameTo []string
	added, changed, dropped := 0, 0, 0
	seen := map[string]bool{}
	warn := func(format string, args ...any) { p.Warnings = append(p.Warnings, fmt.Sprintf(format, args...)) }

	for _, ch := range changes {
		ch.Name = strings.TrimSpace(ch.Name)
		ch.NewName = strings.TrimSpace(ch.NewName)
		ch.Type = strings.TrimSpace(ch.Type)
		ch.Default = strings.TrimSpace(ch.Default)

		if ch.Name == "" {
			if ch.Drop {
				continue
			}
			switch {
			case ch.NewName == "":
				return p, errors.New("a new column needs a name")
			case ch.Type == "":
				return p, fmt.Errorf("the new column %s needs a type", ch.NewName)
			case !validType(ch.Type):
				return p, fmt.Errorf("%s is not a type Rida can write", ch.Type)
			}
			if err := checkName(ch.NewName); err != nil {
				return p, err
			}
			if final[ch.NewName] || seen[ch.NewName] {
				return p, fmt.Errorf("%s already has a column named %s", o.Name, ch.NewName)
			}
			seen[ch.NewName] = true
			def := q(ch.NewName) + " " + ch.Type
			if ch.NotNull {
				def += " NOT NULL"
			} else {
				def += " NULL"
			}
			if ch.Default != "" {
				def += " DEFAULT " + ch.Default
			}
			if ch.NotNull && cur.RowEstimate != 0 {
				switch {
				case ch.Default == "":
					warn("%s is NOT NULL without a default, so adding it fails unless %s is empty.", ch.NewName, o.Name)
				case !in.quickAdd:
					// Other editions write the default into every row.
					p.Rewrites = true
				}
			}
			adds = append(adds, def)
			added++
			continue
		}

		col, ok := cols[ch.Name]
		if !ok {
			return p, fmt.Errorf("%s has no column %s; read the structure again", o.Name, ch.Name)
		}
		if ch.Drop {
			if d := in.defaultName[col.Name]; d != "" {
				drops = append(drops, alter+"DROP CONSTRAINT "+q(d)+";")
			}
			drops = append(drops, alter+"DROP COLUMN "+q(col.Name)+";")
			delete(final, col.Name)
			dropped++
			for _, v := range col.Views {
				warn("%s reads %s; dropping it fails if the view is schema-bound, and breaks the view otherwise.", v, col.Name)
			}
			if blocking := slices.Concat(in.indexes[col.Name], col.Checks, fks(col)); len(blocking) > 0 {
				warn("%s is used by %s, so dropping it fails until they are dropped.", col.Name, strings.Join(blocking, ", "))
			}
			continue
		}

		name := col.Name
		renamed := ch.NewName != "" && ch.NewName != col.Name
		typ := col.Type
		typeChanged := ch.Type != "" && !sameType(ch.Type, col.Type)
		defaultChanged := ch.Default != col.Default
		nullChanged := ch.NotNull != col.NotNull
		if !renamed && !typeChanged && !defaultChanged && !nullChanged {
			continue
		}
		changed++
		if col.Generated != "" && (typeChanged || defaultChanged || nullChanged) {
			return p, fmt.Errorf("%s is a computed column; Rida only renames it", col.Name)
		}
		if col.Identity != "" && defaultChanged {
			return p, fmt.Errorf("%s is an identity column, so it has no default to change", col.Name)
		}
		if renamed {
			if err := checkName(ch.NewName); err != nil {
				return p, err
			}
			delete(final, col.Name)
			renameTo = append(renameTo, ch.NewName)
			name = ch.NewName
			obj := strings.ReplaceAll(table+"."+q(col.Name), "'", "''")
			renames = append(renames, fmt.Sprintf("EXEC sp_rename N'%s', N'%s', 'COLUMN';", obj, strings.ReplaceAll(name, "'", "''")))
			for _, v := range col.Views {
				warn("%s reads %s by its old name, so the view stops working until it is changed.", v, col.Name)
			}
		}
		altered := typeChanged || nullChanged
		if typeChanged {
			if !validType(ch.Type) {
				return p, fmt.Errorf("%s is not a type Rida can write", ch.Type)
			}
			typ = ch.Type
		}
		// A default constraint holds its column: it goes before the
		// column changes, and comes back after.
		if d := in.defaultName[col.Name]; d != "" && (defaultChanged || altered) {
			unDefault = append(unDefault, alter+"DROP CONSTRAINT "+q(d)+";")
		}
		if ch.Default != "" && (defaultChanged || altered && in.defaultName[col.Name] != "") {
			defaults = append(defaults, alter+"ADD DEFAULT "+ch.Default+" FOR "+q(name)+";")
		}
		if !altered {
			continue
		}
		// ALTER COLUMN restates the type and NULL, and would reset the
		// collation to the database's.
		def := alter + "ALTER COLUMN " + q(name) + " " + typ
		if coll := in.collation[col.Name]; coll != "" && textual.MatchString(typ) {
			def += " COLLATE " + coll
		}
		if ch.NotNull {
			def += " NOT NULL;"
		} else {
			def += " NULL;"
		}
		alters = append(alters, def)
		if blocking := slices.Concat(in.indexes[col.Name], col.Checks, fks(col)); len(blocking) > 0 {
			warn("%s is used by %s, so changing its type or NULL fails until they are dropped.", col.Name, strings.Join(blocking, ", "))
		}
		switch {
		case typeChanged && !widened(col.Type, typ):
			p.Rewrites = true
			warn("%s is converted to %s; a value that does not convert stops the change.", name, typ)
		case nullChanged && ch.NotNull:
			p.Scans = true
		}
		if nullChanged && ch.NotNull {
			warn("Setting %s NOT NULL fails if any row has no value in it.", name)
		}
		if nullChanged && !ch.NotNull && slices.Contains(col.Keys, "pk") {
			return p, fmt.Errorf("%s is in the primary key, which needs it NOT NULL", col.Name)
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
	p.Statements = slices.Concat(drops, unDefault, renames, alters, defaults)
	if len(adds) > 0 {
		p.Statements = append(p.Statements, alter+"ADD\n  "+strings.Join(adds, ",\n  ")+";")
	}
	if len(p.Statements) == 0 {
		return p, driver.ErrNoChanges
	}
	switch {
	case p.Rewrites:
		p.Lock = "Blocks reads and writes while the table is rewritten"
	case p.Scans:
		p.Lock = "Blocks reads and writes while the table is checked"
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

// fks are the foreign keys a column is in, in words.
func fks(col driver.StructColumn) []string {
	var out []string
	for _, k := range col.Keys {
		if strings.HasPrefix(k, "fk") {
			out = append(out, "the foreign key "+strings.TrimSpace(strings.TrimPrefix(k, "fk")))
		}
	}
	return out
}

func checkName(name string) error {
	if len([]rune(name)) > 128 {
		return fmt.Errorf("%s is longer than SQL Server's 128-character limit for names", name)
	}
	return nil
}

func (c *msConn) ApplyStructure(ctx context.Context, o driver.Object, changes []driver.ColumnChange, lockWait time.Duration) (driver.StructurePlan, error) {
	p, err := c.PlanStructure(ctx, o, changes)
	if err != nil {
		return p, err
	}
	restore, err := c.editSession(ctx, lockWait)
	if err != nil {
		return p, err
	}
	defer restore()
	if err := c.exec(ctx, "BEGIN TRANSACTION"); err != nil {
		return p, err
	}
	defer func() { _ = c.exec(context.WithoutCancel(ctx), "IF @@TRANCOUNT > 0 ROLLBACK TRANSACTION") }()
	for _, stmt := range p.Statements {
		if err := c.exec(ctx, strings.TrimSuffix(stmt, ";")); err != nil {
			if number(err) == 1222 {
				return p, driver.ErrTableBusy
			}
			return p, err
		}
	}
	return p, c.exec(ctx, "COMMIT TRANSACTION")
}
