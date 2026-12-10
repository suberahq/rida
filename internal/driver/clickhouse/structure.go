package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// structRuns says how ClickHouse runs a structure change.
const structRuns = "ClickHouse has no transactions: each ALTER TABLE is checked whole before it runs, " +
	"but one that fails leaves the ones before it made. Rida tries a new type on the data first."

// wrapsNull reports whether a type can be made Nullable: arrays, maps,
// tuples and the like cannot.
func wrapsNull(typ string) bool {
	for _, p := range []string{"Array(", "Map(", "Tuple(", "Nested(", "JSON", "Object(", "Variant(", "Dynamic",
		"AggregateFunction(", "SimpleAggregateFunction("} {
		if strings.HasPrefix(typ, p) {
			return false
		}
	}
	return true
}

// withNull is typ made Nullable or not, as notNull says, for the types
// that can be; LowCardinality keeps Nullable inside it.
func withNull(typ string, notNull bool) string {
	if inner, ok := strings.CutPrefix(typ, "LowCardinality("); ok && strings.HasSuffix(inner, ")") {
		return "LowCardinality(" + withNull(inner[:len(inner)-1], notNull) + ")"
	}
	if !wrapsNull(typ) {
		return typ
	}
	inner, isNull := strings.CutPrefix(typ, "Nullable(")
	switch {
	case isNull && notNull:
		return strings.TrimSuffix(inner, ")")
	case !isNull && !notNull:
		return "Nullable(" + typ + ")"
	}
	return typ
}

// resolveType asks the server what a type means, in its own spelling.
// The type goes in a string literal, so it cannot end the statement.
func (c *chConn) resolveType(ctx context.Context, typ string) (string, error) {
	rows, err := c.all(ctx, "SELECT toTypeName(defaultValueOfTypeName(?))", typ)
	if err != nil {
		var e *Error
		if errors.As(err, &e) {
			msg, _, _ := strings.Cut(failReason(e.Message), ": In scope")
			return "", fmt.Errorf("%s is not a ClickHouse type: %s", typ, msg)
		}
		return "", err
	}
	if len(rows) != 1 || rows[0][0] == nil {
		return "", fmt.Errorf("%s is not a ClickHouse type", typ)
	}
	return *rows[0][0], nil
}

// typeChange is a column whose values convert to a new type, which Apply
// tries on the data first.
type typeChange struct{ column, from, to string }

func (c *chConn) PlanStructure(ctx context.Context, o driver.Object, changes []driver.ColumnChange) (driver.StructurePlan, error) {
	p, _, err := c.plan(ctx, o, changes)
	return p, err
}

// plan turns changes into ALTER TABLE statements: drops, renames, changes
// by the new names, defaults removed, and new columns. ClickHouse renames
// and changes a column only in separate statements.
func (c *chConn) plan(ctx context.Context, o driver.Object, changes []driver.ColumnChange) (driver.StructurePlan, []typeChange, error) {
	p := driver.StructurePlan{Statements: []string{}, Warnings: []string{}, Runs: structRuns}
	cur, err := c.Structure(ctx, o)
	if err != nil {
		return p, nil, err
	}
	q := dialect{}.QuoteIdent
	alter := "ALTER TABLE " + q(o.Schema) + "." + q(o.Name) + "\n  "
	mvs := map[string]bool{}
	for _, tr := range cur.Triggers {
		mvs[tr.Name] = true
	}
	cols := map[string]driver.StructColumn{}
	final := map[string]bool{}
	for _, col := range cur.Columns {
		cols[col.Name] = col
		final[col.Name] = true
	}
	var drops, renames, modifies, unDefaults, adds []string
	var renameTo []string
	var converts []typeChange
	added, changed, dropped := 0, 0, 0
	seen := map[string]bool{}
	warn := func(format string, args ...any) { p.Warnings = append(p.Warnings, fmt.Sprintf(format, args...)) }
	readers := func(col driver.StructColumn, what string) {
		for _, v := range col.Views {
			if mvs[v] {
				warn("The materialized view %s reads %s, so inserts into %s fail until the view is changed.", v, col.Name, o.Name)
			} else {
				warn("%s reads %s, so %s stops the view working until it is changed.", v, col.Name, what)
			}
		}
	}
	keyCol := func(col driver.StructColumn) bool {
		return slices.Contains(col.Keys, "pk") || slices.Contains(col.Keys, "order by")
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
			switch {
			case ch.NewName == "":
				return p, nil, errors.New("a new column needs a name")
			case ch.Type == "":
				return p, nil, fmt.Errorf("the new column %s needs a type", ch.NewName)
			case final[ch.NewName] || seen[ch.NewName]:
				return p, nil, fmt.Errorf("%s already has a column named %s", o.Name, ch.NewName)
			}
			typ, err := c.resolveType(ctx, ch.Type)
			if err != nil {
				return p, nil, err
			}
			seen[ch.NewName] = true
			clause := "ADD COLUMN " + q(ch.NewName) + " " + withNull(typ, ch.NotNull)
			if ch.Default != "" {
				clause += " DEFAULT " + ch.Default
			}
			adds = append(adds, clause)
			added++
			continue
		}

		col, ok := cols[ch.Name]
		if !ok {
			return p, nil, fmt.Errorf("%s has no column %s; read the structure again", o.Name, ch.Name)
		}
		if ch.Drop {
			if keyCol(col) {
				return p, nil, fmt.Errorf("%s is in the table's sorting key, which ClickHouse cannot drop it from", col.Name)
			}
			drops = append(drops, "DROP COLUMN "+q(col.Name))
			delete(final, col.Name)
			dropped++
			readers(col, "dropping it")
			continue
		}

		name := col.Name
		renamed := ch.NewName != "" && ch.NewName != col.Name
		typ := col.Type
		if ch.Type != "" {
			if typ, err = c.resolveType(ctx, ch.Type); err != nil {
				return p, nil, err
			}
		}
		typ = withNull(typ, ch.NotNull)
		typeChanged := typ != col.Type
		defaultChanged := ch.Default != col.Default
		if !renamed && !typeChanged && !defaultChanged {
			continue
		}
		changed++
		if col.Generated != "" && (typeChanged || defaultChanged) {
			return p, nil, fmt.Errorf("%s is %s; Rida only renames it", col.Name, strings.SplitN(col.Generated, " ", 2)[0])
		}
		if renamed {
			if keyCol(col) {
				return p, nil, fmt.Errorf("%s is in the table's sorting key, which ClickHouse cannot rename", col.Name)
			}
			delete(final, col.Name)
			renameTo = append(renameTo, ch.NewName)
			renames = append(renames, "RENAME COLUMN "+q(col.Name)+" TO "+q(ch.NewName))
			name = ch.NewName
			readers(col, "renaming it")
		}
		switch {
		case typeChanged:
			clause := "MODIFY COLUMN " + q(name) + " " + typ
			if ch.Default != "" {
				clause += " DEFAULT " + ch.Default
			} else if col.Default != "" {
				unDefaults = append(unDefaults, "MODIFY COLUMN "+q(name)+" REMOVE DEFAULT")
			}
			modifies = append(modifies, clause)
			converts = append(converts, typeChange{column: name, from: col.Type, to: typ})
			p.Rewrites = true
			if keyCol(col) {
				warn("%s is in the sorting key, so ClickHouse changes its type only when its values stay the same, such as an Enum given more values.", col.Name)
			}
			for _, ix := range cur.Indexes {
				if !ix.Primary && mentions(strings.SplitN(ix.Definition, " TYPE ", 2)[0], "", col.Name) {
					warn("%s is in the index %s, so changing its type fails until the index is dropped.", col.Name, ix.Name)
				}
			}
			if nullable(col.Type) && !nullable(typ) {
				warn("Setting %s NOT NULL fails if any row has no value in it.", name)
			}
			readers(col, "changing its type")
		case defaultChanged && ch.Default == "":
			unDefaults = append(unDefaults, "MODIFY COLUMN "+q(name)+" REMOVE DEFAULT")
		case defaultChanged:
			modifies = append(modifies, "MODIFY COLUMN "+q(name)+" DEFAULT "+ch.Default)
		}
	}

	for i, to := range renameTo {
		if final[to] {
			return p, nil, fmt.Errorf("%s already has a column named %s", o.Name, to)
		}
		if slices.Contains(renameTo[:i], to) || seen[to] {
			return p, nil, fmt.Errorf("two columns would be named %s", to)
		}
	}
	for _, group := range [][]string{drops, renames, modifies, unDefaults, adds} {
		if len(group) > 0 {
			p.Statements = append(p.Statements, alter+strings.Join(group, ",\n  ")+";")
		}
	}
	if len(p.Statements) == 0 {
		return p, nil, driver.ErrNoChanges
	}
	if p.Rewrites {
		p.Lock = "Reads and writes go on while ClickHouse rewrites the column in the background"
	} else {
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
	return p, converts, nil
}

// tryConvert converts a column's values to a new type without keeping
// them: a value that does not convert would stop ClickHouse's rewrite of
// the column part way, and every read of the table with it.
func (c *chConn) tryConvert(ctx context.Context, o driver.Object, t typeChange, column string) error {
	q := dialect{}.QuoteIdent
	table := q(o.Schema) + "." + q(o.Name)
	col := q(column)
	if nullable(t.from) && !nullable(t.to) {
		rows, err := c.all(ctx, fmt.Sprintf("SELECT countIf(%s IS NULL) FROM %s", col, table))
		if err != nil {
			return err
		}
		if nulls, _ := strconv.ParseInt(str(rows[0][0]), 10, 64); nulls > 0 {
			return fmt.Errorf("%s %s no value in %s, so it cannot be NOT NULL; nothing was changed", plural(nulls, "row"),
				map[bool]string{true: "has", false: "have"}[nulls == 1], t.column)
		}
	}
	// The conversion ClickHouse's rewrite would make: a value it fails on
	// would stop the rewrite.
	if _, err := c.all(ctx, fmt.Sprintf("SELECT count() FROM %s WHERE NOT ignore(CAST(%s, ?))", table, col), t.to); err != nil {
		var e *Error
		if errors.As(err, &e) {
			msg, _, _ := strings.Cut(failReason(e.Message), ": In scope")
			msg, _, _ = strings.Cut(msg, ": while executing")
			return fmt.Errorf("%s does not convert to %s: %s; nothing was changed", t.column, t.to, msg)
		}
		return err
	}
	// Numbers can convert and still change, as 12.50 does to 12 in an
	// integer column.
	if numeric(t.from) && numeric(t.to) {
		to, from := quote(t.to), quote(t.from)
		lost := fmt.Sprintf("%[1]s IS NOT NULL AND CAST(CAST(%[1]s, %[2]s), %[3]s) != %[1]s", col, to, from)
		rows, err := c.all(ctx, fmt.Sprintf("SELECT countIf(%[1]s), toString(anyIf(%[2]s, %[1]s)), toString(CAST(anyIf(%[2]s, %[1]s), %[3]s)) FROM %[4]s",
			lost, col, to, table))
		if err != nil {
			return err
		}
		if n, _ := strconv.ParseInt(str(rows[0][0]), 10, 64); n > 0 {
			return fmt.Errorf("%s of %s would change as %s, such as %s becoming %s; nothing was changed",
				plural(n, "value"), t.column, t.to, str(rows[0][1]), str(rows[0][2]))
		}
	}
	return nil
}

// numeric reports whether a type holds numbers.
func numeric(typ string) bool {
	base := castable(typ)
	for _, p := range []string{"Int", "UInt", "Float", "BFloat", "Decimal"} {
		if strings.HasPrefix(base, p) {
			return true
		}
	}
	return false
}

func plural(n int64, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func (c *chConn) ApplyStructure(ctx context.Context, o driver.Object, changes []driver.ColumnChange, lockWait time.Duration) (driver.StructurePlan, error) {
	p, converts, err := c.plan(ctx, o, changes)
	if err != nil {
		return p, err
	}
	// Values are tried under their columns' current names, before any
	// statement runs.
	renamedFrom := map[string]string{}
	for _, ch := range changes {
		if ch.Name != "" && ch.NewName != "" {
			renamedFrom[strings.TrimSpace(ch.NewName)] = strings.TrimSpace(ch.Name)
		}
	}
	for _, t := range converts {
		column := t.column
		if from, ok := renamedFrom[column]; ok {
			column = from
		}
		if err := c.tryConvert(ctx, o, t, column); err != nil {
			return p, err
		}
	}
	settings := url.Values{"lock_acquire_timeout": {strconv.FormatInt(max(int64((lockWait+time.Second-1)/time.Second), 1), 10)}}
	for _, stmt := range p.Statements {
		if _, err := c.allWith(ctx, strings.TrimSuffix(stmt, ";"), settings); err != nil {
			if codeOf(err) == codeDeadlockAvoided {
				return p, driver.ErrTableBusy
			}
			return p, err
		}
	}
	return p, nil
}

// codeDeadlockAvoided is the error for a lock not got in time.
const codeDeadlockAvoided = 473
