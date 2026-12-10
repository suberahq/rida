package redis

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	goredis "github.com/redis/go-redis/v9"

	"github.com/suberahq/rida/internal/driver"
)

// An import adds each row as a key of the table's pattern, written as the
// grid writes a new row: a hash's fields, a JSON document's fields or a
// whole value, and a TTL. A key may be given whole or, for a pattern with
// one *, as the part the * stands for: 42 in customer:* is customer:42.
// A key already there is skipped or updated, as the grid updates a row.
// Each key is written by one script that first checks it is as read, so
// another client's change is a conflict, not lost. Redis has no
// transactions across keys: a failure keeps the keys written before it,
// and the undo script deletes the keys added and restores updated ones
// from their DUMP.

// importBatch is how many keys one pipeline writes.
const importBatch = 500

// importPlan is a checked import.
type importPlan struct {
	check driver.ImportCheck
	keys  []string
	bad   map[int]bool
	// changes are each row's change, by row; prep the commands it runs.
	changes map[int]driver.RowChange
	prep    map[int]keyChange
}

// globRegexp is a regexp matching the keys a pattern matches.
func globRegexp(pattern string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		switch ch := pattern[i]; ch {
		case '\\':
			if i+1 < len(pattern) {
				i++
				b.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
			}
		case '*':
			b.WriteString("(?s:.*)")
		case '?':
			b.WriteString("(?s:.)")
		case '[':
			j := strings.IndexByte(pattern[i:], ']')
			if j < 0 {
				b.WriteString(`\[`)
				continue
			}
			class := pattern[i+1 : i+j]
			if strings.HasPrefix(class, "^") {
				class = "^" + strings.ReplaceAll(class[1:], `\`, `\\`)
			} else {
				class = strings.ReplaceAll(class, `\`, `\\`)
			}
			b.WriteString("[" + class + "]")
			i += j
		default:
			b.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return regexp.MustCompile("^" + regexp.QuoteMeta(unescapeGlob(pattern)) + "$")
	}
	return re
}

// keyIn is the key a row names in a table: the whole key, or, for a
// pattern with one *, the part the * stands for.
func keyIn(pattern, given string, re *regexp.Regexp) (string, bool) {
	if re.MatchString(given) {
		return given, true
	}
	if strings.Count(pattern, "*") == 1 && !strings.ContainsAny(pattern, "?[") {
		i := strings.IndexByte(pattern, '*')
		key := unescapeGlob(pattern[:i]) + given + unescapeGlob(pattern[i+1:])
		if re.MatchString(key) {
			return key, true
		}
	}
	return "", false
}

// tableType is the type the table's keys have, read from one of them;
// empty for an empty table.
func (c *rdConn) tableType(ctx context.Context, pattern string) (string, error) {
	keys, _, err := c.keysOf(ctx, pattern, 1)
	if err != nil || len(keys) == 0 {
		return "", err
	}
	return c.client.Type(ctx, keys[0]).Result()
}

func (c *rdConn) CheckImport(ctx context.Context, o driver.Object, in driver.ImportRows) (driver.ImportCheck, error) {
	p, err := c.checkImport(ctx, o, in)
	return p.check, err
}

// checkImport finds each row's key and how it would be written, rows
// repeated in the file, and keys already there.
func (c *rdConn) checkImport(ctx context.Context, o driver.Object, in driver.ImportRows) (*importPlan, error) {
	p := &importPlan{bad: map[int]bool{}, changes: map[int]driver.RowChange{}, prep: map[int]keyChange{}}
	ch := &p.check
	*ch = driver.ImportCheck{Problems: []driver.RowProblem{}, Missing: []string{}, Duplicates: map[int]int{},
		Existing: map[int]string{}, Triggers: []string{}, Preview: [][]*string{}}
	problem := func(i int, col, msg string) {
		ch.Problems = append(ch.Problems, driver.RowProblem{Change: i, Column: col, Message: msg})
		p.bad[i] = true
	}
	seen := map[string]bool{}
	keyAt := -1
	for j, f := range in.Columns {
		switch {
		case f == "":
			return p, errors.New("a column has no name")
		case seen[f]:
			return p, fmt.Errorf("%s is imported twice", f)
		case f == "length":
			return p, errors.New("the length is read from each key; leave it out of the import")
		case f == "key":
			keyAt = j
		}
		seen[f] = true
	}
	if keyAt < 0 {
		ch.Missing = []string{"key"}
		return p, nil
	}
	ch.Match = []string{"key"}
	typ, err := c.tableType(ctx, o.Name)
	if err != nil {
		return p, err
	}
	fields := false
	for _, f := range in.Columns {
		switch f {
		case "key", "type", "ttl", "value":
		default:
			fields = true
		}
	}
	if typ == "" || typ == "none" {
		typ = "string"
		if fields {
			typ = "hash"
		}
	}

	re := globRegexp(o.Name)
	p.keys = make([]string, len(in.Rows))
	first := map[string]int{}
	for i, r := range in.Rows {
		if len(r) != len(in.Columns) {
			return p, fmt.Errorf("row %d has %d values for %d columns", i+1, len(r), len(in.Columns))
		}
		given := r[keyAt]
		if given == nil || *given == "" {
			problem(i, "key", "A key needs a name")
			continue
		}
		key, ok := keyIn(o.Name, *given, re)
		if !ok {
			problem(i, "key", fmt.Sprintf("%s is not a key of %s", *given, o.Name))
			continue
		}
		p.keys[i] = key
		if j, dup := first[key]; dup {
			ch.Duplicates[i] = j
			continue
		}
		first[key] = i
	}

	// Which keys are there, a pipeline at a time.
	for at := 0; at < len(in.Rows); at += importBatch {
		end := min(at+importBatch, len(in.Rows))
		pipe := c.client.Pipeline()
		cmds := map[int]*goredis.IntCmd{}
		for i := at; i < end; i++ {
			if _, dup := ch.Duplicates[i]; !p.bad[i] && !dup {
				cmds[i] = pipe.Exists(ctx, p.keys[i])
			}
		}
		if len(cmds) == 0 {
			continue
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return p, err
		}
		for i, cmd := range cmds {
			if cmd.Val() > 0 {
				ch.Existing[i] = p.keys[i]
			}
		}
	}

	// Each row as the grid would write it.
	var order []int
	var changes []driver.RowChange
	for i, r := range in.Rows {
		_, dup := ch.Duplicates[i]
		if p.bad[i] || dup {
			continue
		}
		values := map[string]*string{}
		for j, f := range in.Columns {
			if j != keyAt && r[j] != nil {
				values[f] = r[j]
			}
		}
		change := driver.RowChange{Kind: driver.RowInsert, Values: values}
		if _, exists := ch.Existing[i]; exists {
			if in.OnMatch != driver.ImportUpdate {
				continue
			}
			delete(values, "type")
			change = driver.RowChange{Kind: driver.RowUpdate, Key: map[string]string{"key": p.keys[i]}, Values: values}
		} else {
			if values["type"] == nil {
				t := typ
				values["type"] = &t
			}
			key := p.keys[i]
			values["key"] = &key
		}
		order = append(order, i)
		changes = append(changes, change)
	}
	for at := 0; at < len(changes); at += importBatch {
		end := min(at+importBatch, len(changes))
		plan, prep, err := c.prepareImport(ctx, changes[at:end])
		if err != nil {
			return p, err
		}
		for _, pr := range plan.Problems {
			problem(order[at+pr.Change], pr.Column, pr.Message)
		}
		for b, i := range order[at:end] {
			p.changes[i] = changes[at+b]
			p.prep[i] = prep[b]
		}
	}

	for i, r := range in.Rows {
		if len(ch.Preview) == 5 {
			break
		}
		_, dup := ch.Duplicates[i]
		_, exists := ch.Existing[i]
		if p.bad[i] || dup || exists {
			continue
		}
		row := make([]*string, len(in.Columns))
		copy(row, r)
		key := p.keys[i]
		row[keyAt] = &key
		ch.Preview = append(ch.Preview, row)
	}
	return p, nil
}

// prepareImport plans changes as the grid does, but without asking the
// server again whether each new key is there: the check just did.
func (c *rdConn) prepareImport(ctx context.Context, changes []driver.RowChange) (driver.RowsPlan, []keyChange, error) {
	var inserts []int
	plan := driver.RowsPlan{Problems: []driver.RowProblem{}}
	out := make([]keyChange, len(changes))
	var updates []driver.RowChange
	var updateAt []int
	for i, ch := range changes {
		if ch.Kind == driver.RowInsert {
			inserts = append(inserts, i)
			kc := &out[i]
			kc.exact = true
			c.insert(ch, kc, func(col, msg string) {
				plan.Problems = append(plan.Problems, driver.RowProblem{Change: i, Column: col, Message: msg})
			})
			continue
		}
		updates = append(updates, ch)
		updateAt = append(updateAt, i)
	}
	if len(updates) > 0 {
		up, prep, err := c.prepare(ctx, updates)
		if err != nil {
			return plan, nil, err
		}
		for _, pr := range up.Problems {
			pr.Change = updateAt[pr.Change]
			plan.Problems = append(plan.Problems, pr)
		}
		for u, i := range updateAt {
			out[i] = prep[u]
		}
	}
	return plan, out, nil
}

func (c *rdConn) ApplyImport(ctx context.Context, o driver.Object, in driver.ImportRows, _ driver.ImportOptions) (driver.ImportResult, error) {
	res := driver.ImportResult{Undo: []string{}}
	c.mu.Lock()
	ro := c.readOnly
	c.mu.Unlock()
	if ro {
		return res, ErrWrites
	}
	p, err := c.checkImport(ctx, o, in)
	res.Check = p.check
	if err != nil {
		return res, err
	}
	check := p.check
	if len(check.Missing) > 0 {
		return res, driver.ErrImportMissing
	}
	if in.OnMatch == driver.ImportStop && len(check.Existing) > 0 {
		return res, driver.ErrImportMatches
	}
	var rows []int
	for i := range in.Rows {
		if _, ok := p.changes[i]; ok && !p.bad[i] {
			rows = append(rows, i)
		}
	}
	if len(rows) == 0 {
		return res, driver.ErrImportNothing
	}
	for _, i := range rows {
		if cmds := p.prep[i].cmds; len(cmds) > 0 && res.Statement == "" {
			res.Statement = cmds[0][0] + " " + o.Name + " … for each key, checked by a script"
		}
	}

	// The script is loaded once, then each key runs it by its hash.
	if err := guarded.Load(ctx, c.client).Err(); err != nil {
		return res, err
	}
	var added []string
	var restores []string
	undo := func() []string {
		out := []string{}
		for at := 0; at < len(added); at += 500 {
			out = append(out, commandText(append([]string{"DEL"}, added[at:min(at+500, len(added))]...)))
		}
		return append(out, reversed(restores)...)
	}
	for at := 0; at < len(rows); at += importBatch {
		batch := rows[at:min(at+importBatch, len(rows))]
		pipe := c.client.Pipeline()
		cmds := make([]*goredis.Cmd, len(batch))
		for b, i := range batch {
			kc := p.prep[i]
			args := []any{kc.dump}
			for _, cmd := range kc.cmds {
				args = append(args, len(cmd))
				for _, w := range cmd {
					args = append(args, w)
				}
			}
			cmds[b] = guarded.EvalSha(ctx, pipe, []string{kc.key}, args...)
		}
		_, _ = pipe.Exec(ctx)
		for b, i := range batch {
			kc := p.prep[i]
			n, err := cmds[b].Int()
			if err != nil {
				if ctx.Err() != nil {
					err = ctx.Err()
				}
				res.Failed = fmt.Errorf("row %d: %w", i+1, err)
				res.FailedRows = append(res.FailedRows, batch[b:]...)
				res.FailedRows = append(res.FailedRows, rows[at+len(batch):]...)
				res.Undo = undo()
				return res, res.Failed
			}
			switch {
			case n == 0:
				res.Conflicts = append(res.Conflicts, i)
			case p.changes[i].Kind == driver.RowInsert:
				res.Added = append(res.Added, i)
				added = append(added, kc.key)
			default:
				res.Updated = append(res.Updated, i)
				restores = append(restores, commandText([]string{"RESTORE", kc.key, strconv.FormatInt(kc.pttl, 10), kc.dump, "REPLACE"}))
			}
		}
	}
	res.Undo = undo()
	return res, nil
}

var _ driver.ImportConn = (*rdConn)(nil)
