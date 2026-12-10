package redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/suberahq/rida/internal/driver"
)

// The grid edits a key as a row: its value, its fields (a hash's, or the
// top-level fields of a JSON value) and its TTL. Each change runs as one
// script that first compares the key's DUMP, its exact serialized value,
// with the one read, so an edit never overwrites someone else's. The undo
// script RESTOREs each key from that DUMP, exactly as it was. Redis has no
// transactions across keys, so a commit that fails part way keeps the
// changes before it.

// maxDump is the largest key, serialized, Rida changes from the grid: its
// undo script holds it whole.
const maxDump = 4 << 20

// guarded runs a change's commands only while the key's DUMP is the one
// read, or the key is absent when none was.
var guarded = goredis.NewScript(`
local cur = redis.call('DUMP', KEYS[1])
if ARGV[1] == '' then
  if cur then return 0 end
elseif cur ~= ARGV[1] then
  return 0
end
local i = 2
while i <= #ARGV do
  local n = tonumber(ARGV[i])
  local cmd = {}
  for j = 1, n do cmd[j] = ARGV[i + j] end
  redis.call(unpack(cmd))
  i = i + n + 1
end
return 1`)

// writable are the types a key added from the grid may have.
var writable = []string{"string", "hash", "list", "set", "zset", "ReJSON-RL"}

// keyChange is a change read against its key.
type keyChange struct {
	key  string
	dump string // empty for a key that should be absent
	pttl int64  // ms; 0 for none
	cmds [][]string
	// exact is false when the cells cannot hold the key whole, so the
	// change cannot be undone from them later.
	exact bool
}

// fresh reads a key now: its row, its whole value when a string or JSON,
// its DUMP and its TTL. rec is nil when the key is absent.
func (c *rdConn) fresh(ctx context.Context, key string) (rec *record, whole string, dump string, pttl int64, err error) {
	recs, err := c.read(ctx, []string{key})
	if err != nil {
		return nil, "", "", 0, err
	}
	if len(recs) == 0 || recs[0].typ == "none" {
		return nil, "", "", 0, nil
	}
	r := recs[0]
	p := c.client.Pipeline()
	d := p.Dump(ctx, key)
	t := p.PTTL(ctx, key)
	var v goredis.Cmder
	switch r.typ {
	case "string":
		v = p.Get(ctx, key)
	case "ReJSON-RL":
		v = p.Do(ctx, "JSON.GET", key)
	}
	if _, err := p.Exec(ctx); err != nil && !errors.Is(err, goredis.Nil) {
		return nil, "", "", 0, err
	}
	switch x := v.(type) {
	case *goredis.StringCmd:
		whole = x.Val()
	case *goredis.Cmd:
		whole, _ = x.Val().(string)
	}
	if ms := t.Val(); ms > 0 {
		pttl = ms.Milliseconds()
	}
	return &r, whole, d.Val(), pttl, nil
}

// cellsOf are a record's cells by column name.
func cellsOf(r *record, names []string) map[string]*string {
	cols := make([]driver.Column, len(names))
	for i, n := range names {
		cols[i] = driver.Column{Name: n}
	}
	cells := r.cells(cols)
	out := map[string]*string{}
	for i, n := range names {
		out[n] = cells[i]
	}
	return out
}

func names(maps ...map[string]*string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range maps {
		for k := range m {
			if !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	sort.Strings(out)
	return out
}

func same(a, b *string) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// prepare reads changes against their keys: problems, the commands each
// runs, and how to show them.
func (c *rdConn) prepare(ctx context.Context, changes []driver.RowChange) (driver.RowsPlan, []keyChange, error) {
	p := driver.RowsPlan{Statements: []string{}, Problems: []driver.RowProblem{}, Triggers: []string{}, Effects: []string{}}
	out := make([]keyChange, len(changes))
	for i, ch := range changes {
		problem := func(col, msg string) {
			p.Problems = append(p.Problems, driver.RowProblem{Change: i, Column: col, Message: msg})
		}
		kc := &out[i]
		kc.exact = true
		switch ch.Kind {
		case driver.RowInsert:
			if k := ch.Values["key"]; k != nil && *k != "" {
				if n, err := c.client.Exists(ctx, *k).Result(); err == nil && n > 0 {
					problem("key", "A key with this name exists; edit it instead")
				}
			}
			c.insert(ch, kc, problem)
		case driver.RowUpdate, driver.RowDelete:
			key, ok := ch.Key["key"]
			if !ok {
				return p, nil, driver.ErrNoPrimaryKey
			}
			kc.key = key
			rec, whole, dump, pttl, err := c.fresh(ctx, key)
			if err != nil {
				return p, nil, err
			}
			if rec == nil {
				problem("", "The key is gone; it was deleted, or expired, since it was read")
				break
			}
			kc.dump, kc.pttl = dump, pttl
			if len(dump) > maxDump {
				problem("", fmt.Sprintf("The key holds %s serialized; Rida changes keys up to %s from the grid, so the undo script can hold it",
					sizeText(int64(len(dump))), sizeText(maxDump)))
				break
			}
			kc.exact = rec.length == nil || *rec.length <= previewItems
			if rec.value != nil && strings.HasSuffix(*rec.value, "…") && len(whole) > maxValue {
				kc.exact = false
			}
			// The cells a change depends on: an update's own, a delete's
			// every one. The TTL counts down, so it is not compared.
			check := ch.Original
			if ch.Kind == driver.RowUpdate {
				check = map[string]*string{}
				for f := range ch.Values {
					check[f] = ch.Original[f]
				}
			}
			now := cellsOf(rec, names(check))
			for f, was := range check {
				if _, given := ch.Original[f]; given && f != "ttl" && !same(now[f], was) {
					problem("", "The key was changed since it was read; read it again to edit it")
					break
				}
			}
			if ch.Kind == driver.RowDelete {
				kc.cmds = [][]string{{"DEL", key}}
				break
			}
			c.update(rec, whole, pttl, ch, kc, problem)
		default:
			return p, nil, fmt.Errorf("unknown change %q", ch.Kind)
		}
		lines := make([]string, len(kc.cmds))
		for j, cmd := range kc.cmds {
			lines[j] = commandText(cmd)
		}
		p.Statements = append(p.Statements, strings.Join(lines, "\n"))
	}
	return p, out, nil
}

// update turns an update's cells into commands for the key's type.
func (c *rdConn) update(rec *record, whole string, pttl int64, ch driver.RowChange, kc *keyChange, problem func(col, msg string)) {
	key := rec.key
	var fields []string
	var ttl []string
	// The TTL is set last, after commands that may write the key again.
	defer func() {
		if ttl != nil {
			kc.cmds = append(kc.cmds, ttl)
		}
	}()
	for _, f := range names(ch.Values) {
		v := ch.Values[f]
		switch f {
		case "key":
			problem(f, "A key's name cannot change here; RENAME it with a command")
		case "type":
			problem(f, "A key's type cannot change; delete it and add it again")
		case "length":
			problem(f, "The length is read from the key; change its items instead")
		case "ttl":
			cmd, err := ttlCommand(key, v)
			if err != nil {
				problem(f, err.Error())
				continue
			}
			ttl = cmd
		case "value":
			if len(ch.Values) > 1 && hasFields(ch.Values) {
				problem(f, "Change either the value or its fields, not both at once")
				continue
			}
			cmds, err := valueCommands(rec.typ, key, v, pttl, rec.length)
			if err != nil {
				problem(f, err.Error())
				continue
			}
			kc.cmds = append(kc.cmds, cmds...)
		default:
			fields = append(fields, f)
		}
	}
	if len(fields) == 0 {
		return
	}
	switch rec.typ {
	case "hash":
		for _, f := range fields {
			if v := ch.Values[f]; v == nil {
				kc.cmds = append(kc.cmds, []string{"HDEL", key, f})
			} else {
				kc.cmds = append(kc.cmds, []string{"HSET", key, f, *v})
			}
		}
	case "ReJSON-RL":
		types := fieldTypes(rec.fields)
		for _, f := range fields {
			path := "$[" + jsonText(f) + "]"
			if v := ch.Values[f]; v == nil {
				kc.cmds = append(kc.cmds, []string{"JSON.DEL", key, path})
			} else if raw, err := jsonValue(*v, types[f]); err != nil {
				problem(f, err.Error())
			} else {
				kc.cmds = append(kc.cmds, []string{"JSON.SET", key, path, raw})
			}
		}
	case "string":
		existing, ok := objectFields(whole)
		if !ok {
			for _, f := range fields {
				problem(f, "The value is not a JSON object, so it has no fields; change the value instead")
			}
			return
		}
		changed := map[string]*string{}
		for _, f := range fields {
			changed[f] = ch.Values[f]
		}
		doc, err := rewrite(existing, changed)
		if err != nil {
			problem(err.(fieldError).field, err.Error())
			return
		}
		kc.cmds = append(kc.cmds, []string{"SET", key, doc, "KEEPTTL"})
	default:
		for _, f := range fields {
			problem(f, fmt.Sprintf("A %s has no fields", typeWord(rec.typ)))
		}
	}
}

// insert turns a new row's cells into commands that make the key.
func (c *rdConn) insert(ch driver.RowChange, kc *keyChange, problem func(col, msg string)) {
	k := ch.Values["key"]
	if k == nil || *k == "" {
		problem("key", "A key needs a name")
		return
	}
	kc.key = *k
	typ := "string"
	if t := ch.Values["type"]; t != nil && *t != "" {
		typ = *t
	}
	known := false
	for _, w := range writable {
		known = known || w == typ
	}
	if !known {
		problem("type", "Rida adds keys of type "+strings.Join(writable, ", ")+" from the grid")
		return
	}
	given := map[string]*string{}
	for f, v := range ch.Values {
		switch f {
		case "key", "type", "ttl", "length", "value":
		default:
			if v != nil {
				given[f] = v
			}
		}
	}
	value := ch.Values["value"]
	switch {
	case typ == "hash":
		if value != nil {
			problem("value", "A hash holds fields; leave the value empty")
		}
		if len(given) == 0 {
			problem("", "A hash needs a field")
			return
		}
		cmd := []string{"HSET", *k}
		for _, f := range names(given) {
			cmd = append(cmd, f, *given[f])
		}
		kc.cmds = append(kc.cmds, cmd)
	case len(given) > 0 && value != nil:
		problem("value", "Give either the value or its fields, not both")
	case len(given) > 0 && (typ == "string" || typ == "ReJSON-RL"):
		doc, err := rewrite(nil, given)
		if err != nil {
			problem(err.(fieldError).field, err.Error())
			return
		}
		if typ == "string" {
			kc.cmds = append(kc.cmds, []string{"SET", *k, doc})
		} else {
			kc.cmds = append(kc.cmds, []string{"JSON.SET", *k, "$", doc})
		}
	case len(given) > 0:
		problem("", fmt.Sprintf("A %s has no fields; give its items as the value", typeWord(typ)))
	case value == nil:
		problem("value", "A new key needs a value")
	default:
		cmds, err := valueCommands(typ, *k, value, 0, nil)
		if err != nil {
			problem("value", err.Error())
			return
		}
		// A new key has nothing to delete first.
		if len(cmds) > 0 && cmds[0][0] == "DEL" {
			cmds = cmds[1:]
		}
		kc.cmds = append(kc.cmds, cmds...)
	}
	if t, ok := ch.Values["ttl"]; ok && t != nil {
		cmd, err := ttlCommand(*k, t)
		if err != nil {
			problem("ttl", err.Error())
			return
		}
		kc.cmds = append(kc.cmds, cmd)
	}
}

func hasFields(values map[string]*string) bool {
	for f := range values {
		switch f {
		case "key", "type", "ttl", "length", "value":
		default:
			return true
		}
	}
	return false
}

func ttlCommand(key string, v *string) ([]string, error) {
	if v == nil || strings.TrimSpace(*v) == "" {
		return []string{"PERSIST", key}, nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(*v), 10, 64)
	if err != nil || n <= 0 {
		return nil, errors.New("A TTL is a whole number of seconds above 0; clear it to keep the key")
	}
	return []string{"EXPIRE", key, strconv.FormatInt(n, 10)}, nil
}

// valueCommands write a key's whole value. Lists, sets and sorted sets
// are written again from their items, keeping the TTL.
func valueCommands(typ, key string, v *string, pttl int64, length *int64) ([][]string, error) {
	if v == nil {
		return nil, errors.New("A key needs a value; delete the row to delete the key")
	}
	keep := func(cmds [][]string) [][]string {
		if pttl > 0 {
			cmds = append(cmds, []string{"PEXPIRE", key, strconv.FormatInt(pttl, 10)})
		}
		return cmds
	}
	switch typ {
	case "string":
		return [][]string{{"SET", key, *v, "KEEPTTL"}}, nil
	case "ReJSON-RL":
		if !json.Valid([]byte(*v)) {
			return nil, errors.New("Not valid JSON")
		}
		return [][]string{{"JSON.SET", key, "$", *v}}, nil
	case "list", "set", "zset":
		if length != nil && *length > previewItems {
			return nil, fmt.Errorf("Rida shows only the first %d items, so it cannot write the %s back; change it with a command", previewItems, typeWord(typ))
		}
		var cmd []string
		if typ == "zset" {
			var m map[string]json.Number
			dec := json.NewDecoder(strings.NewReader(*v))
			dec.UseNumber()
			if err := dec.Decode(&m); err != nil {
				return nil, errors.New(`A sorted set is written as {"member": score, …}`)
			}
			cmd = []string{"ZADD", key}
			for _, member := range sortedNames(m) {
				cmd = append(cmd, m[member].String(), member)
			}
		} else {
			var items []any
			dec := json.NewDecoder(strings.NewReader(*v))
			dec.UseNumber()
			if err := dec.Decode(&items); err != nil {
				return nil, fmt.Errorf("A %s is written as a JSON array: [\"a\", \"b\"]", typeWord(typ))
			}
			cmd = []string{map[string]string{"list": "RPUSH", "set": "SADD"}[typ], key}
			for _, it := range items {
				if s, ok := it.(string); ok {
					cmd = append(cmd, s)
				} else {
					b, _ := json.Marshal(it)
					cmd = append(cmd, string(b))
				}
			}
		}
		if len(cmd) == 2 {
			return nil, fmt.Errorf("An empty %s is no key; delete the row instead", typeWord(typ))
		}
		return keep([][]string{{"DEL", key}, cmd}), nil
	}
	return nil, fmt.Errorf("Rida does not write a %s from the grid; change it with a command", typeWord(typ))
}

func sortedNames[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func typeWord(t string) string {
	switch t {
	case "zset":
		return "sorted set"
	case "ReJSON-RL":
		return "JSON document"
	}
	return t
}

func fieldTypes(fs []field) map[string]string {
	out := map[string]string{}
	for _, f := range fs {
		out[f.name] = f.typ
		if f.null {
			out[f.name] = "null"
		}
	}
	return out
}

// fieldError is a problem with one field of a JSON object.
type fieldError struct{ field, msg string }

func (e fieldError) Error() string { return e.msg }

// jsonValue is text as the JSON its field holds: a number stays a number,
// an object an object; text becomes a string.
func jsonValue(s, typ string) (string, error) {
	t := strings.TrimSpace(s)
	switch typ {
	case "integer", "double":
		var n json.Number
		if json.Unmarshal([]byte(t), &n) != nil {
			return "", fmt.Errorf("%q is not a number", s)
		}
		return t, nil
	case "boolean":
		if t != "true" && t != "false" {
			return "", fmt.Errorf("%q is not true or false", s)
		}
		return t, nil
	case "object", "array":
		open := map[string]string{"object": "{", "array": "["}[typ]
		if !json.Valid([]byte(t)) || !strings.HasPrefix(t, open) {
			return "", fmt.Errorf("Not a JSON %s", typ)
		}
		return t, nil
	case "null":
		// A field that held null takes JSON as written, text otherwise.
		if json.Valid([]byte(t)) && t != "" {
			return t, nil
		}
	}
	return jsonText(s), nil
}

// rewrite writes a JSON object again with some fields changed, in their
// order; a nil value removes a field, and new ones go last.
func rewrite(existing []field, changed map[string]*string) (string, error) {
	var b strings.Builder
	b.WriteByte('{')
	n := 0
	put := func(name, raw string) {
		if n > 0 {
			b.WriteByte(',')
		}
		b.WriteString(jsonText(name))
		b.WriteByte(':')
		b.WriteString(raw)
		n++
	}
	done := map[string]bool{}
	for _, f := range existing {
		done[f.name] = true
		v, ok := changed[f.name]
		switch {
		case ok && v == nil:
			continue
		case ok:
			typ := f.typ
			if f.null {
				typ = "null"
			}
			raw, err := jsonValue(*v, typ)
			if err != nil {
				return "", fieldError{f.name, err.Error()}
			}
			put(f.name, raw)
		case f.null:
			put(f.name, "null")
		case f.typ == "string" || f.typ == "timestamp":
			put(f.name, jsonText(f.value))
		default:
			put(f.name, f.value)
		}
	}
	for _, name := range sortedNames(changed) {
		if v := changed[name]; !done[name] && v != nil {
			raw, err := jsonValue(*v, textType(*v))
			if err != nil {
				return "", fieldError{name, err.Error()}
			}
			put(name, raw)
		}
	}
	b.WriteByte('}')
	return b.String(), nil
}

var bare = regexp.MustCompile(`^[A-Za-z0-9:_.\-*@/{}|$\[\]]+$`)

// commandText writes a command as redis-cli, and Rida's reading of it,
// take it back; anything not plain printable text is escaped.
func commandText(cmd []string) string {
	parts := make([]string, len(cmd))
	for i, w := range cmd {
		if i == 0 || (bare.MatchString(w) && !strings.ContainsAny(w, `"'`)) {
			parts[i] = w
		} else {
			parts[i] = binaryQuote(w)
		}
	}
	return strings.Join(parts, " ")
}

// binaryQuote is quote that also escapes bytes outside ASCII when the
// text is not UTF-8, as a DUMP is.
func binaryQuote(s string) string {
	if isText(s) {
		return quote(s)
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch == '"' || ch == '\\':
			b.WriteByte('\\')
			b.WriteByte(ch)
		case ch < 0x20 || ch >= 0x7f:
			fmt.Fprintf(&b, `\x%02x`, ch)
		default:
			b.WriteByte(ch)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func isText(s string) bool {
	for _, r := range s {
		if r == '�' {
			return false
		}
	}
	return true
}

func sizeText(n int64) string {
	switch {
	case n >= 1<<20:
		return strconv.FormatFloat(float64(n)/(1<<20), 'f', 1, 64) + " MB"
	case n >= 1<<10:
		return strconv.FormatFloat(float64(n)/(1<<10), 'f', 1, 64) + " kB"
	}
	return strconv.FormatInt(n, 10) + " bytes"
}

func (c *rdConn) CheckRows(ctx context.Context, _ driver.Object, changes []driver.RowChange) (driver.RowsPlan, error) {
	p, _, err := c.prepare(ctx, changes)
	return p, err
}

// ApplyRows runs each change as one guarded script, in order.
func (c *rdConn) ApplyRows(ctx context.Context, _ driver.Object, changes []driver.RowChange, _ time.Duration) (driver.RowsResult, error) {
	res := driver.RowsResult{Undo: []string{}}
	p, prep, err := c.prepare(ctx, changes)
	res.Plan = p
	if err != nil {
		return res, err
	}
	if len(p.Problems) > 0 {
		return res, driver.ErrRowProblems
	}
	var undo []string
	exact := true
	partly := func(i int, err error) (driver.RowsResult, error) {
		res.Undo = reversed(undo)
		if !exact {
			res.Applied = nil
		}
		return res, &driver.RowError{Change: i, Err: err, Saved: i}
	}
	for i, ch := range changes {
		kc := prep[i]
		var before map[string]*string
		cols := names(ch.Original, ch.Values)
		if ch.Kind != driver.RowInsert {
			rec, _, _, _, err := c.fresh(ctx, kc.key)
			if err != nil {
				return partly(i, err)
			}
			if rec != nil {
				before = cellsOf(rec, cols)
			}
		}
		args := []any{kc.dump}
		for _, cmd := range kc.cmds {
			args = append(args, len(cmd))
			for _, w := range cmd {
				args = append(args, w)
			}
		}
		n, err := guarded.Run(ctx, c.client, []string{kc.key}, args...).Int()
		if err != nil {
			return partly(i, err)
		}
		if n == 0 {
			return partly(i, driver.ErrRowChanged)
		}
		exact = exact && kc.exact
		key := map[string]string{"key": kc.key}
		switch ch.Kind {
		case driver.RowInsert:
			undo = append(undo, commandText([]string{"DEL", kc.key}))
			after := map[string]*string{}
			if rec, _, _, _, err := c.fresh(ctx, kc.key); err == nil && rec != nil {
				after = cellsOf(rec, cols)
			}
			res.Applied = append(res.Applied, driver.RowChange{Kind: driver.RowInsert, Key: key, Values: after})
		case driver.RowUpdate:
			undo = append(undo, commandText([]string{"RESTORE", kc.key, strconv.FormatInt(kc.pttl, 10), kc.dump, "REPLACE"}))
			after := map[string]*string{}
			changed := names(ch.Values)
			if rec, _, _, _, err := c.fresh(ctx, kc.key); err == nil && rec != nil {
				after = cellsOf(rec, changed)
			}
			orig := map[string]*string{}
			for _, f := range changed {
				orig[f] = before[f]
			}
			res.Applied = append(res.Applied, driver.RowChange{Kind: driver.RowUpdate, Key: key, Values: after, Original: orig})
		case driver.RowDelete:
			undo = append(undo, commandText([]string{"RESTORE", kc.key, strconv.FormatInt(kc.pttl, 10), kc.dump, "REPLACE"}))
			res.Applied = append(res.Applied, driver.RowChange{Kind: driver.RowDelete, Key: key, Values: before})
		}
	}
	res.Undo = reversed(undo)
	if !exact {
		// Some key is larger than its cells show: the undo script puts it
		// back, but its cells could not.
		res.Applied = nil
	}
	return res, nil
}

func reversed(s []string) []string {
	out := make([]string, len(s))
	for i, v := range s {
		out[len(s)-1-i] = v
	}
	return out
}
