package redis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/suberahq/rida/internal/driver"
)

// Keys are grouped into tables by the pattern of their names: parts
// between colons that look like an ID become *, so customer:42 and
// customer:43 are rows of customer:*, and customer:42:tags of
// customer:*:tags.

// namePart is a part of a key's name that names rather than identifies:
// letters, - and _, with at most one digit at the end.
var namePart = regexp.MustCompile(`^[A-Za-z_][A-Za-z_-]{0,39}[0-9]?$|^$`)

// globChars are the characters a SCAN pattern reads as wildcards.
const globChars = `*?[]\`

// escapeGlob makes s match only itself in a pattern.
func escapeGlob(s string) string {
	if !strings.ContainsAny(s, globChars) {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(globChars, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// isGlob reports whether a pattern has wildcards, so may match more than
// the one key it spells.
func isGlob(p string) bool {
	for i := 0; i < len(p); i++ {
		switch p[i] {
		case '\\':
			i++
		case '*', '?', '[':
			return true
		}
	}
	return false
}

// unescapeGlob is the key a pattern without wildcards matches.
func unescapeGlob(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		if p[i] == '\\' && i+1 < len(p) {
			i++
		}
		b.WriteByte(p[i])
	}
	return b.String()
}

// patternOf is the table a key belongs to. A key whose parts all name, or
// all identify, is a table of its own.
func patternOf(key string) string {
	parts := strings.Split(key, ":")
	if len(parts) == 1 {
		return escapeGlob(key)
	}
	ids, names := 0, 0
	out := make([]string, len(parts))
	for i, p := range parts {
		if namePart.MatchString(p) {
			names++
			out[i] = escapeGlob(p)
		} else {
			ids++
			out[i] = "*"
		}
	}
	if ids == 0 || names == 0 {
		return escapeGlob(key)
	}
	return strings.Join(out, ":")
}

// scanLimit is as many keys as listing the tables reads; past it, counts
// are scaled from what was read.
const scanLimit = 50000

// maxTables is as many tables as are listed, the largest first.
const maxTables = 2000

// Objects lists the key patterns, each with how many keys it matches.
func (c *rdConn) Objects(ctx context.Context) ([]driver.Object, error) {
	counts := map[string]int64{}
	var scanned int64
	var cursor uint64
	for {
		keys, next, err := c.client.Scan(ctx, cursor, "*", 1000).Result()
		if err != nil {
			return nil, err
		}
		for _, k := range keys {
			counts[patternOf(k)]++
		}
		scanned += int64(len(keys))
		cursor = next
		if cursor == 0 || scanned >= scanLimit {
			break
		}
	}
	scale := 1.0
	if cursor != 0 {
		if size, err := c.client.DBSize(ctx).Result(); err == nil && scanned > 0 {
			scale = float64(size) / float64(scanned)
		}
	}
	names := make([]string, 0, len(counts))
	for n := range counts {
		names = append(names, n)
	}
	if len(names) > maxTables {
		sort.Slice(names, func(i, j int) bool { return counts[names[i]] > counts[names[j]] })
		names = names[:maxTables]
	}
	sort.Strings(names)
	out := make([]driver.Object, len(names))
	for i, n := range names {
		est := counts[n]
		if isGlob(n) {
			est = int64(math.Round(float64(est) * scale))
		}
		out[i] = driver.Object{Schema: c.schema(), Name: n, Kind: driver.KindTable, RowEstimate: est, Ref: n}
	}
	return out, nil
}

// isTable reports whether a pattern is one keys are grouped by, such as
// customer:*:tags, rather than any pattern, such as customer*.
func isTable(pattern string) bool {
	parts := strings.Split(pattern, ":")
	stars := 0
	for _, p := range parts {
		switch {
		case p == "*":
			stars++
		case !namePart.MatchString(p):
			return false
		}
	}
	return stars > 0 && stars < len(parts)
}

// keysOf lists the keys a pattern matches, up to limit, and whether there
// were more.
func (c *rdConn) keysOf(ctx context.Context, pattern string, limit int) ([]string, bool, error) {
	if !isGlob(pattern) {
		key := unescapeGlob(pattern)
		n, err := c.client.Exists(ctx, key).Result()
		if err != nil || n == 0 {
			return nil, false, err
		}
		return []string{key}, false, nil
	}
	// * matches colons too: customer:* would take customer:1:tags.
	table := isTable(pattern)
	var out []string
	seen := map[string]bool{}
	var cursor uint64
	for {
		keys, next, err := c.client.Scan(ctx, cursor, pattern, 1000).Result()
		if err != nil {
			return nil, false, err
		}
		for _, k := range keys {
			if table && patternOf(k) != pattern {
				continue
			}
			if !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
		cursor = next
		if cursor == 0 {
			return out, false, nil
		}
		if len(out) >= limit {
			return out[:limit], true, nil
		}
	}
}

// record is one key read as a row.
type record struct {
	key    string
	typ    string
	ttlMs  int64
	value  *string
	length *int64
	fields []field
}

type field struct {
	name, value, typ string
	null             bool
}

// previewItems is how many items of a list, set, sorted set or stream a
// row shows.
const previewItems = 10

// maxValue is the longest value a row shows.
const maxValue = 10000

// read reads keys as rows, in two round trips for every batch.
func (c *rdConn) read(ctx context.Context, keys []string) ([]record, error) {
	out := make([]record, 0, len(keys))
	for start := 0; start < len(keys); start += 500 {
		batch := keys[start:min(start+500, len(keys))]
		p := c.client.Pipeline()
		types := make([]*goredis.StatusCmd, len(batch))
		ttls := make([]*goredis.DurationCmd, len(batch))
		for i, k := range batch {
			types[i] = p.Type(ctx, k)
			ttls[i] = p.PTTL(ctx, k)
		}
		if _, err := p.Exec(ctx); err != nil && !errors.Is(err, goredis.Nil) {
			return nil, err
		}
		recs := make([]record, len(batch))
		p = c.client.Pipeline()
		cmds := make([][]goredis.Cmder, len(batch))
		for i, k := range batch {
			recs[i] = record{key: k, typ: types[i].Val(), ttlMs: -1}
			if d := ttls[i].Val(); d > 0 {
				recs[i].ttlMs = d.Milliseconds()
			}
			switch recs[i].typ {
			case "string":
				cmds[i] = []goredis.Cmder{p.Get(ctx, k)}
			case "hash":
				cmds[i] = []goredis.Cmder{p.HGetAll(ctx, k)}
			case "list":
				cmds[i] = []goredis.Cmder{p.LLen(ctx, k), p.LRange(ctx, k, 0, previewItems-1)}
			case "set":
				cmds[i] = []goredis.Cmder{p.SCard(ctx, k), p.SScan(ctx, k, 0, "", previewItems)}
			case "zset":
				cmds[i] = []goredis.Cmder{p.ZCard(ctx, k), p.ZRangeWithScores(ctx, k, 0, previewItems-1)}
			case "stream":
				cmds[i] = []goredis.Cmder{p.XLen(ctx, k), p.XRevRangeN(ctx, k, "+", "-", previewItems)}
			case "ReJSON-RL":
				cmds[i] = []goredis.Cmder{p.Do(ctx, "JSON.GET", k)}
			}
		}
		// A key that went, or changed type, since TYPE fails alone.
		if _, err := p.Exec(ctx); err != nil && ctx.Err() != nil {
			return nil, err
		}
		for i := range recs {
			fill(&recs[i], cmds[i])
		}
		out = append(out, recs...)
	}
	return out, nil
}

// fill puts what was read of a key in its row.
func fill(r *record, cmds []goredis.Cmder) {
	if len(cmds) == 0 {
		return
	}
	for _, c := range cmds {
		if c.Err() != nil && !errors.Is(c.Err(), goredis.Nil) {
			return
		}
	}
	setLen := func(c goredis.Cmder) {
		if n, ok := c.(*goredis.IntCmd); ok {
			v := n.Val()
			r.length = &v
		}
	}
	setValue := func(s string) {
		if len(s) > maxValue {
			s = s[:maxValue] + "…"
		}
		r.value = &s
	}
	switch r.typ {
	case "string":
		s := cmds[0].(*goredis.StringCmd).Val()
		setValue(s)
		r.fields, _ = objectFields(s)
	case "hash":
		m := cmds[0].(*goredis.MapStringStringCmd).Val()
		names := make([]string, 0, len(m))
		for n := range m {
			names = append(names, n)
		}
		sort.Slice(names, func(i, j int) bool { return natural(names[i], names[j]) })
		for _, n := range names {
			r.fields = append(r.fields, field{name: n, value: m[n], typ: textType(m[n])})
		}
	case "list":
		setLen(cmds[0])
		setValue(jsonText(cmds[1].(*goredis.StringSliceCmd).Val()))
	case "set":
		setLen(cmds[0])
		members, _ := cmds[1].(*goredis.ScanCmd).Val()
		if len(members) > previewItems {
			members = members[:previewItems]
		}
		setValue(jsonText(members))
	case "zset":
		setLen(cmds[0])
		var b bytes.Buffer
		b.WriteByte('{')
		for i, z := range cmds[1].(*goredis.ZSliceCmd).Val() {
			if i > 0 {
				b.WriteByte(',')
			}
			m, _ := json.Marshal(fmt.Sprint(z.Member))
			b.Write(m)
			b.WriteByte(':')
			b.WriteString(strconv.FormatFloat(z.Score, 'f', -1, 64))
		}
		b.WriteByte('}')
		setValue(b.String())
	case "stream":
		setLen(cmds[0])
		var entries []map[string]any
		for _, m := range cmds[1].(*goredis.XMessageSliceCmd).Val() {
			entries = append(entries, map[string]any{"id": m.ID, "fields": m.Values})
		}
		setValue(jsonText(entries))
	case "ReJSON-RL":
		if s, ok := cmds[0].(*goredis.Cmd).Val().(string); ok {
			setValue(s)
			r.fields, _ = objectFields(s)
		}
	}
}

func jsonText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// objectFields reads the top-level fields of a JSON object, in order.
func objectFields(s string) ([]field, bool) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "{") {
		return nil, false
	}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	var out []field
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, false
		}
		name, _ := t.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, false
		}
		f := field{name: name}
		switch raw[0] {
		case '"':
			_ = json.Unmarshal(raw, &f.value)
			f.typ = textType(f.value)
		case 'n':
			f.null = true
		case 't', 'f':
			f.value, f.typ = string(raw), "boolean"
		case '{':
			f.value, f.typ = string(raw), "object"
		case '[':
			f.value, f.typ = string(raw), "array"
		default:
			f.value = string(raw)
			f.typ = "double"
			if _, err := strconv.ParseInt(f.value, 10, 64); err == nil {
				f.typ = "integer"
			}
		}
		out = append(out, f)
	}
	return out, true
}

// textType is the type a field's text reads as.
func textType(s string) string {
	if _, err := strconv.ParseInt(s, 10, 64); err == nil {
		return "integer"
	}
	if _, err := strconv.ParseFloat(s, 64); err == nil && s != "" && !strings.ContainsAny(s, "nN") {
		return "double"
	}
	if s == "true" || s == "false" {
		return "boolean"
	}
	if _, err := parseTime(s); err == nil {
		return "timestamp"
	}
	return "string"
}

func parseTime(s string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, errors.New("not a time")
}

// The columns every key has, before its fields.
var baseColumns = []driver.Column{{Name: "key", Type: "string"}, {Name: "type", Type: "string"}, {Name: "ttl", Type: "integer"}}

// columnsOf are the columns of rows: key, type and ttl; value and length
// when some key has them; then the fields, those of hint first.
func columnsOf(hint []driver.Column, recs []record) []driver.Column {
	cols := slices.Clone(baseColumns)
	var hasValue, hasLength bool
	for _, r := range recs {
		hasValue = hasValue || (r.value != nil && len(r.fields) == 0)
		hasLength = hasLength || r.length != nil
	}
	for _, h := range hint {
		hasValue = hasValue || h.Name == "value"
		hasLength = hasLength || h.Name == "length"
	}
	if hasValue {
		cols = append(cols, driver.Column{Name: "value", Type: "string"})
	}
	if hasLength {
		cols = append(cols, driver.Column{Name: "length", Type: "integer"})
	}
	index := map[string]int{}
	for i, c := range cols {
		index[c.Name] = i
	}
	fixed := len(cols)
	add := func(name, typ string) {
		if i, ok := index[name]; ok {
			if i >= fixed {
				cols[i].Type = mergeType(cols[i].Type, typ)
			}
			return
		}
		if len(cols) >= maxColumns {
			return
		}
		index[name] = len(cols)
		cols = append(cols, driver.Column{Name: name, Type: typ})
	}
	for _, h := range hint {
		if _, base := index[h.Name]; !base {
			add(h.Name, h.Type)
		}
	}
	for _, r := range recs {
		for _, f := range r.fields {
			if !f.null {
				add(f.name, f.typ)
			}
		}
	}
	return cols
}

// maxColumns is as many columns as a table shows.
const maxColumns = 60

func mergeType(a, b string) string {
	switch {
	case a == "" || a == b:
		return b
	case b == "":
		return a
	case (a == "integer" && b == "double") || (a == "double" && b == "integer"):
		return "double"
	}
	return "string"
}

// cells is a record's row for cols, nil where it has nothing.
func (r record) cells(cols []driver.Column) []*string {
	out := make([]*string, len(cols))
	text := func(s string) *string { return &s }
	for i, c := range cols {
		switch c.Name {
		case "key":
			out[i] = text(r.key)
			continue
		case "type":
			out[i] = text(r.typ)
			continue
		case "ttl":
			if r.ttlMs >= 0 {
				out[i] = text(strconv.FormatInt((r.ttlMs+999)/1000, 10))
			}
			continue
		case "value":
			if len(r.fields) == 0 {
				out[i] = r.value
				continue
			}
		case "length":
			if r.length != nil {
				out[i] = text(strconv.FormatInt(*r.length, 10))
			}
			continue
		}
		for _, f := range r.fields {
			if f.name == c.Name && !f.null {
				out[i] = text(f.value)
				break
			}
		}
		if out[i] == nil && c.Name == "value" && r.value != nil {
			out[i] = r.value
		}
	}
	return out
}

// sample is the columns read from some of a pattern's keys, kept for a
// while so pages of a table keep their columns.
type sample struct {
	cols []driver.Column
	at   time.Time
}

// sampleSize is how many keys a pattern's columns are read from.
const sampleSize = 200

func (c *rdConn) sampleOf(ctx context.Context, pattern string, fresh bool) ([]driver.Column, error) {
	c.mu.Lock()
	s, ok := c.samples[pattern]
	c.mu.Unlock()
	if ok && !fresh && time.Since(s.at) < time.Minute {
		return s.cols, nil
	}
	keys, _, err := c.keysOf(ctx, pattern, sampleSize)
	if err != nil {
		return nil, err
	}
	recs, err := c.read(ctx, keys)
	if err != nil {
		return nil, err
	}
	cols := columnsOf(nil, recs)
	c.mu.Lock()
	c.samples[pattern] = sample{cols: cols, at: time.Now()}
	c.mu.Unlock()
	return cols, nil
}

func (c *rdConn) hint(pattern string) []driver.Column {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.samples[pattern].cols
}

// Columns are a pattern's columns: key, type, ttl, and the fields its
// keys hold.
func (c *rdConn) Columns(ctx context.Context, o driver.Object) ([]driver.TableColumn, error) {
	cols, err := c.sampleOf(ctx, o.Name, true)
	if err != nil {
		return nil, err
	}
	out := make([]driver.TableColumn, len(cols))
	for i, col := range cols {
		out[i] = driver.TableColumn{Name: col.Name, Type: col.Type, NotNull: col.Name == "key" || col.Name == "type", PrimaryKey: col.Name == "key"}
	}
	return out, nil
}

// browseLimit is as many keys as BROWSE reads to filter or sort them.
const browseLimit = 10000

// browseQuery is a BROWSE command, read.
type browseQuery struct {
	pattern string
	fields  []string
	groups  [][]condition
	sort    []driver.SortKey
	limit   int
}

type condition struct {
	column string
	op     driver.FilterOp
	value  string
}

var compareOps = map[string]driver.FilterOp{"=": driver.OpEq, "==": driver.OpEq, "<>": driver.OpNe, "!=": driver.OpNe,
	"<": driver.OpLt, "<=": driver.OpLe, ">": driver.OpGt, ">=": driver.OpGe}

// parseBrowse reads BROWSE pattern [FIELDS f…] [WHERE c [AND|OR c]…]
// [SORT f [ASC|DESC]…] [LIMIT n]. Keywords are those not quoted.
func parseBrowse(words []word) (browseQuery, error) {
	b := browseQuery{limit: 100}
	if len(words) < 2 {
		return b, errors.New("BROWSE names a pattern of keys, such as BROWSE \"customer:*\"")
	}
	b.pattern = words[1].text
	kw := func(w word, names ...string) bool {
		return !w.quoted && !w.bound && slices.Contains(names, strings.ToUpper(strings.TrimSuffix(w.text, ",")))
	}
	clause := ""
	group := []condition{}
	i := 2
	for i < len(words) {
		w := words[i]
		switch {
		case kw(w, "FIELDS", "WHERE", "SORT", "LIMIT"):
			clause = strings.ToUpper(w.text)
			i++
			if clause == "LIMIT" {
				if i == len(words) {
					return b, errors.New("LIMIT needs a number")
				}
				n, err := strconv.Atoi(words[i].text)
				if err != nil || n < 0 {
					return b, errors.New("LIMIT needs a number")
				}
				b.limit = n
				i++
				clause = ""
			}
			continue
		}
		switch clause {
		case "FIELDS":
			b.fields = append(b.fields, strings.TrimSuffix(w.text, ","))
			i++
		case "SORT":
			k := driver.SortKey{Column: strings.TrimSuffix(w.text, ",")}
			i++
			if i < len(words) && kw(words[i], "ASC", "DESC") {
				k.Desc = strings.EqualFold(strings.TrimSuffix(words[i].text, ","), "DESC")
				i++
			}
			b.sort = append(b.sort, k)
		case "WHERE":
			if kw(w, "AND") {
				i++
				continue
			}
			if kw(w, "OR") {
				if len(group) == 0 {
					return b, errors.New("OR needs a condition before it")
				}
				b.groups = append(b.groups, group)
				group = []condition{}
				i++
				continue
			}
			cond, n, err := readCondition(words[i:])
			if err != nil {
				return b, err
			}
			group = append(group, cond)
			i += n
		default:
			return b, fmt.Errorf("BROWSE does not read %q here; it reads FIELDS, WHERE, SORT and LIMIT", w.text)
		}
	}
	if len(group) > 0 {
		b.groups = append(b.groups, group)
	}
	return b, nil
}

func readCondition(words []word) (condition, int, error) {
	kw := func(i int, name string) bool {
		return i < len(words) && !words[i].quoted && !words[i].bound && strings.EqualFold(words[i].text, name)
	}
	if len(words) < 2 {
		return condition{}, 0, errors.New("a condition is a field, a comparison and a value, such as \"status\" = \"paid\"")
	}
	c := condition{column: words[0].text}
	switch {
	case kw(1, "IS") && kw(2, "NULL"):
		c.op = driver.OpIsNull
		return c, 3, nil
	case kw(1, "IS") && kw(2, "NOT") && kw(3, "NULL"):
		c.op = driver.OpNotNull
		return c, 4, nil
	case kw(1, "CONTAINS") && len(words) > 2:
		c.op, c.value = driver.OpContains, words[2].text
		return c, 3, nil
	case kw(1, "IN") && kw(2, "LAST") && len(words) > 3:
		c.op, c.value = driver.OpInLast, words[3].text
		return c, 4, nil
	}
	op, ok := compareOps[words[1].text]
	if !ok || words[1].quoted || len(words) < 3 {
		return condition{}, 0, fmt.Errorf("%s: a condition compares with =, <>, <, <=, >, >=, CONTAINS, IS NULL or IS NOT NULL", c.column)
	}
	c.op, c.value = op, words[2].text
	return c, 3, nil
}

// browse reads a pattern's keys as rows. With no filters and no order but
// by key, only the keys shown are read; otherwise up to browseLimit keys
// are read, then filtered and sorted.
func (c *rdConn) browse(ctx context.Context, b browseQuery) (driver.RowStream, error) {
	byKeyOnly := len(b.groups) == 0
	for _, k := range b.sort {
		byKeyOnly = byKeyOnly && k.Column == "key"
	}
	keys, more, err := c.keysOf(ctx, b.pattern, browseLimit)
	if err != nil {
		return nil, err
	}
	desc := len(b.sort) > 0 && b.sort[0].Desc
	sort.Slice(keys, func(i, j int) bool {
		if desc {
			return natural(keys[j], keys[i])
		}
		return natural(keys[i], keys[j])
	})
	if byKeyOnly && len(keys) > b.limit {
		keys = keys[:b.limit]
	}
	recs, err := c.read(ctx, keys)
	if err != nil {
		return nil, err
	}
	hint := c.hint(b.pattern)
	all := columnsOf(hint, recs)
	rows := make([][]*string, 0, len(recs))
	for _, r := range recs {
		if r.typ == "none" {
			continue // gone since it was listed
		}
		row := r.cells(all)
		if b.matches(all, row) {
			rows = append(rows, row)
		}
	}
	if !byKeyOnly {
		sortRows(all, rows, b.sort)
	}
	if len(rows) > b.limit {
		rows = rows[:b.limit]
	}
	cols := all
	if len(b.fields) > 0 {
		cols = make([]driver.Column, len(b.fields))
		pick := make([]int, len(b.fields))
		for i, f := range b.fields {
			pick[i] = slices.IndexFunc(all, func(c driver.Column) bool { return c.Name == f })
			cols[i] = driver.Column{Name: f, Type: "string"}
			if pick[i] >= 0 {
				cols[i] = all[pick[i]]
			}
		}
		for n, row := range rows {
			out := make([]*string, len(pick))
			for i, j := range pick {
				if j >= 0 {
					out[i] = row[j]
				}
			}
			rows[n] = out
		}
	}
	s := &fixedStream{cols: cols, i: -1, res: driver.Result{Tag: fmt.Sprintf("BROWSE %d", len(rows)), RowsAffected: -1}}
	if more && !byKeyOnly {
		s.res.Tag += fmt.Sprintf(" · from the first %d keys", browseLimit)
	}
	for _, row := range rows {
		cells := make([][]byte, len(row))
		for i, v := range row {
			if v != nil {
				cells[i] = []byte(*v)
			}
		}
		s.rows = append(s.rows, cells)
	}
	return s, nil
}

// matches reports whether a row meets any group's conditions.
func (b browseQuery) matches(cols []driver.Column, row []*string) bool {
	if len(b.groups) == 0 {
		return true
	}
	for _, g := range b.groups {
		ok := true
		for _, cond := range g {
			i := slices.IndexFunc(cols, func(c driver.Column) bool { return c.Name == cond.column })
			var v *string
			if i >= 0 {
				v = row[i]
			}
			if !cond.holds(v) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func (cond condition) holds(v *string) bool {
	switch cond.op {
	case driver.OpIsNull:
		return v == nil
	case driver.OpNotNull:
		return v != nil
	}
	if v == nil {
		return false
	}
	switch cond.op {
	case driver.OpContains:
		return strings.Contains(strings.ToLower(*v), strings.ToLower(cond.value))
	case driver.OpInLast:
		d, err := span(cond.value)
		if err != nil {
			return false
		}
		t, ok := asTime(*v)
		return ok && !t.Before(time.Now().Add(-d)) && !t.After(time.Now())
	}
	n := compare(*v, cond.value)
	switch cond.op {
	case driver.OpEq:
		return n == 0
	case driver.OpNe:
		return n != 0
	case driver.OpLt:
		return n < 0
	case driver.OpLe:
		return n <= 0
	case driver.OpGt:
		return n > 0
	case driver.OpGe:
		return n >= 0
	}
	return false
}

// asTime reads a time, as text or as seconds or milliseconds since 1970.
func asTime(s string) (time.Time, bool) {
	if t, err := parseTime(s); err == nil {
		return t, true
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n > 1e11 {
			return time.UnixMilli(n), true
		}
		return time.Unix(n, 0), true
	}
	return time.Time{}, false
}

var spanRe = regexp.MustCompile(`^\s*(\d+)\s*(second|minute|hour|day|week|month|year)s?\s*$`)

// span reads an interval such as "7 days".
func span(s string) (time.Duration, error) {
	m := spanRe.FindStringSubmatch(strings.ToLower(s))
	if m == nil {
		return 0, fmt.Errorf("%q is not an interval such as 7 days", s)
	}
	n, _ := strconv.Atoi(m[1])
	unit := map[string]time.Duration{"second": time.Second, "minute": time.Minute, "hour": time.Hour, "day": 24 * time.Hour,
		"week": 7 * 24 * time.Hour, "month": 30 * 24 * time.Hour, "year": 365 * 24 * time.Hour}[m[2]]
	return time.Duration(n) * unit, nil
}

// compare orders two values as numbers when both are, else as times,
// else as text.
func compare(a, b string) int {
	x, errA := strconv.ParseFloat(a, 64)
	y, errB := strconv.ParseFloat(b, 64)
	if errA == nil && errB == nil {
		switch {
		case x < y:
			return -1
		case x > y:
			return 1
		}
		return 0
	}
	if s, ok := asTimeText(a); ok {
		if t, ok := asTimeText(b); ok {
			return s.Compare(t)
		}
	}
	return strings.Compare(a, b)
}

func asTimeText(s string) (time.Time, bool) {
	t, err := parseTime(s)
	return t, err == nil
}

// sortRows orders rows by keys, nulls last, then by key name.
func sortRows(cols []driver.Column, rows [][]*string, keys []driver.SortKey) {
	idx := func(name string) int {
		return slices.IndexFunc(cols, func(c driver.Column) bool { return c.Name == name })
	}
	sort.SliceStable(rows, func(i, j int) bool {
		for _, k := range keys {
			n := idx(k.Column)
			if n < 0 {
				continue
			}
			a, b := rows[i][n], rows[j][n]
			switch {
			case a == nil && b == nil:
				continue
			case a == nil:
				return false
			case b == nil:
				return true
			}
			c := compare(*a, *b)
			if k.Column == "key" {
				c = naturalCompare(*a, *b)
			}
			if c == 0 {
				continue
			}
			return (c < 0) != k.Desc
		}
		return naturalCompare(*rows[i][0], *rows[j][0]) < 0
	})
}

// natural orders names with their numbers as numbers: customer:2 before
// customer:10.
func natural(a, b string) bool { return naturalCompare(a, b) < 0 }

func naturalCompare(a, b string) int {
	for a != "" && b != "" {
		da, db := digits(a), digits(b)
		if da > 0 && db > 0 {
			x, y := strings.TrimLeft(a[:da], "0"), strings.TrimLeft(b[:db], "0")
			if len(x) != len(y) {
				return cmpInt(len(x), len(y))
			}
			if c := strings.Compare(x, y); c != 0 {
				return c
			}
			a, b = a[da:], b[db:]
			continue
		}
		if a[0] != b[0] {
			return cmpInt(int(a[0]), int(b[0]))
		}
		a, b = a[1:], b[1:]
	}
	return cmpInt(len(a), len(b))
}

func digits(s string) int {
	n := 0
	for n < len(s) && s[n] >= '0' && s[n] <= '9' {
		n++
	}
	return n
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// CountRows counts the keys each Select's pattern matches and its filters
// keep, stopping at max+1.
func (c *rdConn) CountRows(ctx context.Context, sels []driver.Select, max int64) ([]int64, error) {
	out := make([]int64, len(sels))
	for i, sel := range sels {
		out[i] = -1
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if len(sel.Filters) == 0 {
			keys, _, err := c.keysOf(cctx, sel.Name, int(min(max+1, browseLimit)))
			if err == nil {
				out[i] = int64(len(keys))
			}
			cancel()
			continue
		}
		sel.Limit, sel.Sort, sel.OrderBy, sel.Columns = int(min(max+1, browseLimit)), nil, nil, []string{"key"}
		q, args, err := dialect{}.SelectRows(sel)
		if err != nil {
			cancel()
			return nil, err
		}
		_, rows, _, err := c.QueryReadOnly(cctx, q, args, browseLimit, 5*time.Second)
		if err == nil {
			out[i] = int64(len(rows))
		}
		cancel()
	}
	return out, nil
}

// Lookup reads the keys matching sel, for pickers.
func (c *rdConn) Lookup(ctx context.Context, sel driver.Select) ([]driver.Column, [][]*string, error) {
	q, args, err := dialect{}.SelectRows(sel)
	if err != nil {
		return nil, nil, err
	}
	cols, rows, _, err := c.QueryReadOnly(ctx, q, args, max(sel.Limit, 1), 5*time.Second)
	return cols, rows, err
}

// Structure describes a pattern: the fields its keys hold, and how many
// keys it matches.
func (c *rdConn) Structure(ctx context.Context, o driver.Object) (driver.TableStructure, error) {
	ts := driver.TableStructure{Columns: []driver.StructColumn{}, Indexes: []driver.StructIndex{}, Constraints: []driver.StructConstraint{},
		Triggers: []driver.StructTrigger{}, Views: []string{}, RowEstimate: -1}
	cols, err := c.sampleOf(ctx, o.Name, true)
	if err != nil {
		return ts, err
	}
	for _, col := range cols {
		sc := driver.StructColumn{Name: col.Name, Type: col.Type, NotNull: col.Name == "key" || col.Name == "type"}
		if col.Name == "key" {
			sc.Keys = []string{"pk"}
		}
		ts.Columns = append(ts.Columns, sc)
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if keys, more, err := c.keysOf(cctx, o.Name, browseLimit); err == nil && !more {
		ts.RowEstimate = int64(len(keys))
	}
	return ts, nil
}

// Schema describes every pattern of the database: its columns, its keys
// and how much memory a sample of them takes, scaled to them all.
func (c *rdConn) Schema(ctx context.Context, schema string) (driver.SchemaInfo, error) {
	info := driver.SchemaInfo{Name: c.schema(), Tables: []driver.TableInfo{}, ForeignKeys: []driver.ForeignKey{}}
	if schema != c.schema() {
		return info, nil
	}
	objs, err := c.Objects(ctx)
	if err != nil {
		return info, err
	}
	for _, o := range objs {
		cols, err := c.Columns(ctx, o)
		if err != nil {
			return info, err
		}
		t := driver.TableInfo{Object: o, Columns: cols, Indexes: []driver.IndexInfo{}}
		t.Stats.LiveRows = max(o.RowEstimate, 0)
		t.Size.DataBytes = c.memory(ctx, o.Name, o.RowEstimate)
		t.Size.TotalBytes = t.Size.DataBytes
		info.Tables = append(info.Tables, t)
	}
	return info, nil
}

// memory estimates the bytes a pattern's keys take from up to 20 of them;
// 0 when the server will not say.
func (c *rdConn) memory(ctx context.Context, pattern string, count int64) int64 {
	keys, _, err := c.keysOf(ctx, pattern, 20)
	if err != nil || len(keys) == 0 {
		return 0
	}
	p := c.client.Pipeline()
	cmds := make([]*goredis.IntCmd, len(keys))
	for i, k := range keys {
		cmds[i] = p.MemoryUsage(ctx, k)
	}
	_, _ = p.Exec(ctx)
	var sum int64
	for _, cmd := range cmds {
		sum += cmd.Val()
	}
	return sum * max(count, int64(len(keys))) / int64(len(keys))
}

// Definition: keys have no source.
func (c *rdConn) Definition(context.Context, driver.Object) (string, error) {
	return "", driver.ErrNoDefinition
}

// References: Redis keeps no references between keys.
func (c *rdConn) References(context.Context, driver.Object) ([]driver.Reference, error) {
	return []driver.Reference{}, nil
}

func (c *rdConn) ServerLog(context.Context, driver.LogCursor, int64) (driver.LogChunk, error) {
	return driver.LogChunk{}, errors.ErrUnsupported
}

func (c *rdConn) Routine(context.Context, driver.Object) (driver.RoutineInfo, error) {
	return driver.RoutineInfo{}, errors.ErrUnsupported
}

func (c *rdConn) TryRoutine(context.Context, driver.Object, []*string, int) (driver.TryResult, error) {
	return driver.TryResult{}, errors.ErrUnsupported
}

func (c *rdConn) PlanStructure(context.Context, driver.Object, []driver.ColumnChange) (driver.StructurePlan, error) {
	return driver.StructurePlan{}, errors.ErrUnsupported
}

func (c *rdConn) ApplyStructure(context.Context, driver.Object, []driver.ColumnChange, time.Duration) (driver.StructurePlan, error) {
	return driver.StructurePlan{}, errors.ErrUnsupported
}

func (c *rdConn) CheckRows(context.Context, driver.Object, []driver.RowChange) (driver.RowsPlan, error) {
	return driver.RowsPlan{}, errors.ErrUnsupported
}

func (c *rdConn) ApplyRows(context.Context, driver.Object, []driver.RowChange, time.Duration) (driver.RowsResult, error) {
	return driver.RowsResult{}, errors.ErrUnsupported
}
