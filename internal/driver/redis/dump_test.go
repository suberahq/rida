package redis

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

var _ driver.DumpConn = (*rdConn)(nil)

func TestDumpQuote(t *testing.T) {
	for _, s := range []string{"plain", "say \"hi\"\n\ttab", "caf\xc3\xa9", "\x00\xff\xfe raw", ""} {
		words, err := parse("SET k " + dumpQuote(s))
		if err != nil || len(words) != 3 || words[2].text != s {
			t.Errorf("%q: %v %+v", s, err, words)
		}
		if !utf8Valid(dumpQuote(s)) {
			t.Errorf("%q quoted is not text", s)
		}
	}
	sum, err := (&rdConn{}).ReadDump(context.Background(), strings.NewReader("# Server version\t8.2.1\nDEL a:1\nSET a:1 x\nSELECT 2\n# Dump completed on now\n"))
	if err != nil || sum.Problem == "" || !sum.Complete || sum.From != "8.2.1" || len(sum.Tables) != 1 || sum.Tables[0].Rows != 1 {
		t.Errorf("%+v %v", sum, err)
	}
}

func utf8Valid(s string) bool { return strings.ToValidUTF8(s, "?") == s }

// TestDumpAndLoad dumps keys of every type, removes them, and loads them
// back.
func TestDumpAndLoad(t *testing.T) {
	c := connect(t)
	ctx := context.Background()
	p := fmt.Sprintf("rida_dump_%d:", time.Now().UnixNano())
	do := func(args ...any) {
		t.Helper()
		if err := c.client.Do(ctx, args...).Err(); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	t.Cleanup(func() {
		keys, _ := c.client.Keys(context.Background(), p+"*").Result()
		if len(keys) > 0 {
			c.client.Del(context.Background(), keys...)
		}
	})
	do("SET", p+"str", "line one\nline \"two\" \x00\xff")
	do("PEXPIRE", p+"str", 3_600_000)
	do("HSET", p+"hash", "name", "Ann", "empty", "")
	do("RPUSH", p+"list", "b", "a", "b")
	do("SADD", p+"set", "x", "y")
	do("ZADD", p+"zset", "1.5", "one", "-inf", "low", "+inf", "high")
	do("XADD", p+"stream", "1-1", "z", "last", "a", "first")
	do("XADD", p+"stream", "2-0", "k", "v")
	hasJSON := c.client.Do(ctx, "JSON.SET", p+"json", "$", `{"a":[1,"x;y"],"b":null}`).Err() == nil
	hasTS := c.client.Do(ctx, "TS.CREATE", p+"ts").Err() == nil
	if hasTS {
		do("TS.ADD", p+"ts", 1000, 1.25)
	}

	var buf bytes.Buffer
	var last driver.DumpProgress
	if err := c.Dump(ctx, &buf, driver.DumpOptions{Tables: []string{"db0." + p + "*"}, Data: true}, func(d driver.DumpProgress) { last = d }); err != nil {
		t.Fatal(err)
	}
	want := 6
	if hasJSON {
		want++
	}
	if hasTS {
		want++
	}
	if last.Rows != int64(want) {
		t.Errorf("dumped %d keys, want %d", last.Rows, want)
	}
	sum, err := c.ReadDump(ctx, bytes.NewReader(buf.Bytes()))
	if err != nil || !sum.Complete || sum.Problem != "" {
		t.Fatalf("%+v %v", sum, err)
	}
	var keys int64
	for _, tb := range sum.Tables {
		keys += tb.Rows
	}
	if keys != int64(want) {
		t.Errorf("the script holds %d keys", keys)
	}

	read := func() map[string]string {
		out := map[string]string{}
		for _, k := range []string{"str", "hash", "list", "set", "zset", "stream", "json", "ts"} {
			var v any
			var err error
			switch typ, _ := c.client.Type(ctx, p+k).Result(); typ {
			case "string":
				v, err = c.client.Get(ctx, p+k).Result()
			case "hash":
				v, err = c.client.HGetAll(ctx, p+k).Result()
			case "list":
				v, err = c.client.LRange(ctx, p+k, 0, -1).Result()
			case "set":
				v, err = c.client.SMembers(ctx, p+k).Result()
			case "zset":
				v, err = c.client.ZRangeWithScores(ctx, p+k, 0, -1).Result()
			case "stream":
				v, err = c.client.Do(ctx, "XRANGE", p+k, "-", "+").Result()
			case "ReJSON-RL":
				v, err = c.client.Do(ctx, "JSON.GET", p+k, "$").Result()
			case "TSDB-TYPE":
				v, err = c.client.Do(ctx, "TS.RANGE", p+k, "-", "+").Result()
			default:
				v = typ
			}
			if err != nil {
				t.Fatal(err)
			}
			out[k] = fmt.Sprint(v)
		}
		return out
	}
	before := read()
	ttl := c.client.PTTL(ctx, p+"str").Val()

	// Change and remove keys, then load the script.
	do("DEL", p+"hash", p+"list", p+"zset", p+"stream")
	do("SET", p+"set", "not a set")
	if err := c.Load(ctx, bytes.NewReader(buf.Bytes()), func(driver.LoadProgress) {}); err != nil {
		t.Fatal(err)
	}
	after := read()
	for k, v := range before {
		if after[k] != v {
			t.Errorf("%s: before %s, after %s", k, v, after[k])
		}
	}
	if got := c.client.PTTL(ctx, p+"str").Val(); got <= 0 || got > ttl+time.Second {
		t.Errorf("expiry %v, was %v", got, ttl)
	}

	// A script that reaches past its database does not run.
	if err := c.Load(ctx, strings.NewReader("SET "+p+"a 1\nFLUSHDB\n"), func(driver.LoadProgress) {}); err == nil {
		t.Error("FLUSHDB ran")
	}
}
