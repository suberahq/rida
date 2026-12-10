package redis

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	goredis "github.com/redis/go-redis/v9"

	"github.com/suberahq/rida/internal/driver"
)

// A backup of a Redis database is a script of commands, one a line, as
// redis-cli takes them: for each key, DEL and the commands that make it
// again, with its expiry as an absolute time. Hashes, lists, sets, sorted
// sets, streams and JSON values are written as readable commands; any
// other type, a module's, as DUMP's payload for RESTORE. Redis has no
// snapshot to read from, so keys changed while the backup runs are
// written as SCAN finds them.

// dumpDone ends a whole dump.
const dumpDone = "Dump completed"

// dumpChunk is how many items one command of a dump carries.
const dumpChunk = 500

// dumpQuote quotes s for a script: as quote does, with bytes that are not
// UTF-8 written as \x.., so the script is text.
func dumpQuote(s string) string {
	if utf8.ValidString(s) {
		return quote(s)
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			fmt.Fprintf(&b, `\x%02x`, s[i])
		} else {
			q := quote(s[i : i+size])
			b.WriteString(q[1 : len(q)-1])
		}
		i += size
	}
	b.WriteByte('"')
	return b.String()
}

// line writes one command.
func line(w *bufio.Writer, words ...string) {
	for i, word := range words {
		if i > 0 {
			w.WriteByte(' ')
		}
		w.WriteString(word)
	}
	w.WriteByte('\n')
}

func (c *rdConn) Database(context.Context) (string, error) { return c.schema(), nil }

func (c *rdConn) Size(context.Context) (int64, error) { return -1, nil }

func (c *rdConn) Dump(ctx context.Context, w io.Writer, o driver.DumpOptions, progress func(driver.DumpProgress)) error {
	if !o.Data {
		return errors.New("a Redis backup is its keys and values; there is no structure to save alone")
	}
	patterns := []string{"*"}
	if len(o.Tables) > 0 {
		patterns = patterns[:0]
		for _, t := range o.Tables {
			patterns = append(patterns, strings.TrimPrefix(t, c.schema()+"."))
		}
	}
	total, _ := c.client.DBSize(ctx).Result()
	bw := bufio.NewWriterSize(w, 1<<16)
	fmt.Fprintf(bw, "# Rida dump of Redis %s\n# Server version\t%s\n# Taken %s\n\n", c.schema(), c.version, time.Now().UTC().Format(time.RFC3339))
	seen := map[string]bool{}
	var n int64
	for _, pattern := range patterns {
		var cursor uint64
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			keys, next, err := c.client.Scan(ctx, cursor, pattern, 1000).Result()
			if err != nil {
				return err
			}
			fresh := keys[:0]
			for _, k := range keys {
				if !seen[k] {
					seen[k] = true
					fresh = append(fresh, k)
				}
			}
			if err := c.dumpKeys(ctx, bw, fresh); err != nil {
				return err
			}
			n += int64(len(fresh))
			progress(driver.DumpProgress{Table: pattern, Done: int(n), Total: int(max(total, n)), Rows: n})
			if err := bw.Flush(); err != nil {
				return err
			}
			cursor = next
			if cursor == 0 {
				break
			}
		}
	}
	fmt.Fprintf(bw, "\n# %s on %s\n", dumpDone, time.Now().UTC().Format("2006-01-02 15:04:05"))
	return bw.Flush()
}

// dumpKeys writes keys, reading their types and expiries together.
func (c *rdConn) dumpKeys(ctx context.Context, w *bufio.Writer, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	pipe := c.client.Pipeline()
	types := make([]*goredis.StatusCmd, len(keys))
	ttls := make([]*goredis.DurationCmd, len(keys))
	for i, k := range keys {
		types[i] = pipe.Type(ctx, k)
		ttls[i] = pipe.PTTL(ctx, k)
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, goredis.Nil) {
		return err
	}
	now := time.Now()
	for i, k := range keys {
		typ := types[i].Val()
		if typ == "none" || typ == "" {
			continue // gone since SCAN found it
		}
		if err := c.dumpKey(ctx, w, k, typ); err != nil {
			if errors.Is(err, goredis.Nil) {
				continue
			}
			return fmt.Errorf("%s: %w", k, err)
		}
		if ttl := ttls[i].Val(); ttl > 0 {
			line(w, "PEXPIREAT", dumpQuote(k), strconv.FormatInt(now.Add(ttl).UnixMilli(), 10))
		}
	}
	return nil
}

// dumpKey writes the commands that make one key again.
func (c *rdConn) dumpKey(ctx context.Context, w *bufio.Writer, k, typ string) error {
	key := dumpQuote(k)
	line(w, "DEL", key)
	switch typ {
	case "string":
		v, err := c.client.Get(ctx, k).Result()
		if err != nil {
			return err
		}
		line(w, "SET", key, dumpQuote(v))
	case "hash":
		var cursor uint64
		for {
			kv, next, err := c.client.HScan(ctx, k, cursor, "*", dumpChunk).Result()
			if err != nil {
				return err
			}
			if len(kv) > 0 {
				words := []string{"HSET", key}
				for _, s := range kv {
					words = append(words, dumpQuote(s))
				}
				line(w, words...)
			}
			if cursor = next; cursor == 0 {
				return nil
			}
		}
	case "list":
		for start := int64(0); ; start += dumpChunk {
			vals, err := c.client.LRange(ctx, k, start, start+dumpChunk-1).Result()
			if err != nil {
				return err
			}
			if len(vals) > 0 {
				words := []string{"RPUSH", key}
				for _, s := range vals {
					words = append(words, dumpQuote(s))
				}
				line(w, words...)
			}
			if len(vals) < dumpChunk {
				return nil
			}
		}
	case "set":
		var cursor uint64
		for {
			vals, next, err := c.client.SScan(ctx, k, cursor, "*", dumpChunk).Result()
			if err != nil {
				return err
			}
			if len(vals) > 0 {
				words := []string{"SADD", key}
				for _, s := range vals {
					words = append(words, dumpQuote(s))
				}
				line(w, words...)
			}
			if cursor = next; cursor == 0 {
				return nil
			}
		}
	case "zset":
		for start := int64(0); ; start += dumpChunk {
			vals, err := c.client.ZRangeWithScores(ctx, k, start, start+dumpChunk-1).Result()
			if err != nil {
				return err
			}
			if len(vals) > 0 {
				words := []string{"ZADD", key}
				for _, z := range vals {
					words = append(words, score(z.Score), dumpQuote(fmt.Sprint(z.Member)))
				}
				line(w, words...)
			}
			if len(vals) < dumpChunk {
				return nil
			}
		}
	case "stream":
		// Read raw, as an entry's fields keep their order.
		start := "-"
		for {
			v, err := c.client.Do(ctx, "XRANGE", k, start, "+", "COUNT", dumpChunk).Slice()
			if err != nil {
				return err
			}
			last := ""
			for _, e := range v {
				entry, ok := e.([]any)
				if !ok || len(entry) != 2 {
					return errors.New("reading a stream entry")
				}
				last = fmt.Sprint(entry[0])
				words := []string{"XADD", key, last}
				fields, _ := entry[1].([]any)
				for _, f := range fields {
					words = append(words, dumpQuote(fmt.Sprint(f)))
				}
				line(w, words...)
			}
			if len(v) < dumpChunk {
				return nil
			}
			start = "(" + last
		}
	case "ReJSON-RL":
		v, err := c.client.Do(ctx, "JSON.GET", k, "$").Text()
		if err != nil {
			return err
		}
		var roots []json.RawMessage
		if err := json.Unmarshal([]byte(v), &roots); err != nil || len(roots) != 1 {
			return fmt.Errorf("reading its JSON: %v", err)
		}
		line(w, "JSON.SET", key, "$", dumpQuote(string(roots[0])))
	default:
		payload, err := c.client.Dump(ctx, k).Result()
		if err != nil {
			return err
		}
		line(w, "RESTORE", key, "0", dumpQuote(payload), "REPLACE")
	}
	return nil
}

// score writes a sorted set's score as ZADD reads it.
func score(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "+inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// unsafe are commands a restore refuses: they reach past the database
// restored into, or empty it.
var unsafe = map[string]bool{"SELECT": true, "SWAPDB": true, "MOVE": true, "MIGRATE": true, "FLUSHDB": true,
	"FLUSHALL": true, "SHUTDOWN": true, "CONFIG": true, "DEBUG": true, "REPLICAOF": true, "SLAVEOF": true}

// scriptLines reads a script's commands, giving each comment's text to
// comment; it stops at the first command it cannot read.
func scriptLines(r io.Reader, comment func(string), command func(n int, words []word) error) error {
	br := bufio.NewReaderSize(r, 1<<16)
	n := 0
	for {
		text, err := br.ReadString('\n')
		if text != "" {
			t := strings.TrimSpace(text)
			switch {
			case t == "":
			case strings.HasPrefix(t, "#") || strings.HasPrefix(t, "//"):
				comment(strings.TrimSpace(strings.TrimLeft(t, "#/")))
			default:
				n++
				words, perr := parse(t)
				if perr != nil {
					return fmt.Errorf("line %d: %w", n, perr)
				}
				if err := command(n, words); err != nil {
					return err
				}
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// refusedIn says why a script's command cannot run in a restore.
func refusedIn(words []word) string {
	name := strings.ToUpper(words[0].text)
	if unsafe[name] {
		return fmt.Sprintf("The script runs %s, which reaches past the database it is restored into or empties it.", name)
	}
	if name == "COPY" {
		for _, w := range words[1:] {
			if strings.EqualFold(w.text, "DB") {
				return "The script copies keys into another database."
			}
		}
	}
	return ""
}

func (c *rdConn) ReadDump(ctx context.Context, r io.Reader) (driver.DumpSummary, error) {
	sum := driver.DumpSummary{Counts: map[string]int{}}
	at := map[string]int{}
	last := ""
	err := scriptLines(r, func(t string) {
		last = t
		if v, ok := strings.CutPrefix(t, "Server version"); ok && sum.From == "" {
			sum.From = strings.TrimSpace(v)
		}
	}, func(n int, words []word) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		last = ""
		sum.Statements = n
		if why := refusedIn(words); why != "" && sum.Problem == "" {
			sum.Problem = why
		}
		// Each key of a dump starts with DEL.
		if strings.EqualFold(words[0].text, "DEL") && len(words) == 2 {
			p := patternOf(words[1].text)
			i, ok := at[p]
			if !ok {
				i = len(sum.Tables)
				at[p] = i
				sum.Tables = append(sum.Tables, driver.DumpTable{Name: p})
			}
			sum.Tables[i].Rows++
		}
		return nil
	})
	if err != nil {
		return sum, err
	}
	sum.Counts["TABLE"] = len(sum.Tables)
	sum.Complete = strings.HasPrefix(last, dumpDone)
	return sum, nil
}

func (c *rdConn) Load(ctx context.Context, r io.Reader, progress func(driver.LoadProgress)) error {
	c.mu.Lock()
	ro := c.readOnly
	c.mu.Unlock()
	if ro {
		return ErrWrites
	}
	return scriptLines(r, func(string) {}, func(n int, words []word) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if why := refusedIn(words); why != "" {
			return errors.New(why + " Nothing after it ran.")
		}
		args := make([]any, len(words))
		for i, w := range words {
			args[i] = w.text
		}
		if err := c.client.Do(ctx, args...).Err(); err != nil && !errors.Is(err, goredis.Nil) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("command %d (%s) failed: %w", n, strings.ToUpper(words[0].text), err)
		}
		p := driver.LoadProgress{Statements: n}
		if len(words) > 1 {
			p.Table = patternOf(words[1].text)
		}
		progress(p)
		return nil
	})
}
