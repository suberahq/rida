package redis

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/suberahq/rida/internal/driver"
)

func ptr(s string) *string { return &s }

// editKeys makes keys of each type, deleted afterwards, and returns their
// DUMPs.
func editKeys(t *testing.T, c *rdConn) map[string]string {
	t.Helper()
	ctx := context.Background()
	r := c.client
	keys := []string{"rida:edit:s", "rida:edit:j", "rida:edit:h", "rida:edit:l", "rida:edit:z", "rida:edit:big", "rida:edit:new", "rida:edit:new2"}
	r.Del(ctx, keys...)
	t.Cleanup(func() { r.Del(context.Background(), keys...) })
	r.Set(ctx, "rida:edit:s", "hello", 100*time.Second)
	r.Set(ctx, "rida:edit:j", `{"name":"Ann","age":30,"tags":["a"],"x":null,"bin":"\u00e9"}`, 0)
	r.HSet(ctx, "rida:edit:h", "a", "1", "b", "2")
	r.RPush(ctx, "rida:edit:l", "x", "y")
	r.Expire(ctx, "rida:edit:l", time.Hour)
	r.ZAdd(ctx, "rida:edit:z", goredis.Z{Score: 1, Member: "one"}, goredis.Z{Score: 2, Member: "two"})
	for i := range 12 {
		r.RPush(ctx, "rida:edit:big", i)
	}
	out := map[string]string{}
	for _, k := range keys[:6] {
		out[k] = r.Dump(ctx, k).Val()
	}
	return out
}

func rowOf(t *testing.T, c *rdConn, key string, cols ...string) map[string]*string {
	t.Helper()
	rec, _, _, _, err := c.fresh(context.Background(), key)
	if err != nil || rec == nil {
		t.Fatalf("%s: %v", key, err)
	}
	return cellsOf(rec, cols)
}

func TestEditKeys(t *testing.T) {
	c := connect(t)
	ctx := context.Background()
	dumps := editKeys(t, c)
	o := driver.Object{Name: "rida:edit:*"}
	j := rowOf(t, c, "rida:edit:j", "name", "age", "tags")
	h := rowOf(t, c, "rida:edit:h", "a", "b")
	changes := []driver.RowChange{
		{Kind: driver.RowUpdate, Key: map[string]string{"key": "rida:edit:s"}, Values: map[string]*string{"value": ptr("world")}, Original: map[string]*string{"value": ptr("hello")}},
		// A JSON string keeps its order and types: age stays a number.
		{Kind: driver.RowUpdate, Key: map[string]string{"key": "rida:edit:j"}, Values: map[string]*string{"age": ptr("31"), "name": nil, "city": ptr("Oslo")},
			Original: map[string]*string{"age": j["age"], "name": j["name"], "city": nil}},
		{Kind: driver.RowUpdate, Key: map[string]string{"key": "rida:edit:h"}, Values: map[string]*string{"a": ptr("10"), "b": nil, "c": ptr("3"), "ttl": ptr("500")},
			Original: map[string]*string{"a": h["a"], "b": h["b"], "c": nil, "ttl": nil}},
		{Kind: driver.RowUpdate, Key: map[string]string{"key": "rida:edit:l"}, Values: map[string]*string{"value": ptr(`["p", "q", 3]`)}, Original: map[string]*string{"value": ptr(`["x","y"]`)}},
		{Kind: driver.RowUpdate, Key: map[string]string{"key": "rida:edit:z"}, Values: map[string]*string{"value": ptr(`{"one": 5, "three": 3.5}`)}, Original: map[string]*string{"value": ptr(`{"one":1,"two":2}`)}},
		{Kind: driver.RowInsert, Values: map[string]*string{"key": ptr("rida:edit:new"), "type": ptr("hash"), "name": ptr("Bo"), "n": ptr("2")}},
		{Kind: driver.RowInsert, Values: map[string]*string{"key": ptr("rida:edit:new2"), "value": ptr("plain \"text\"\n"), "ttl": ptr("50")}},
	}
	plan, err := c.CheckRows(ctx, o, changes)
	if err != nil || len(plan.Problems) != 0 {
		t.Fatalf("check: %v %+v", err, plan.Problems)
	}
	want := []string{
		`SET rida:edit:s world KEEPTTL`,
		`SET rida:edit:j "{\"age\":31,\"tags\":[\"a\"],\"x\":null,\"bin\":\"é\",\"city\":\"Oslo\"}" KEEPTTL`,
		"HSET rida:edit:h a 10\nHDEL rida:edit:h b\nHSET rida:edit:h c 3\nEXPIRE rida:edit:h 500",
	}
	for i, w := range want {
		if plan.Statements[i] != w {
			t.Errorf("statement %d:\n%s\nwant\n%s", i, plan.Statements[i], w)
		}
	}
	res, err := c.ApplyRows(ctx, o, changes, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	r := c.client
	if v := r.Get(ctx, "rida:edit:s").Val(); v != "world" || r.TTL(ctx, "rida:edit:s").Val() <= 0 {
		t.Errorf("string %q, TTL %v", v, r.TTL(ctx, "rida:edit:s").Val())
	}
	if v := r.Get(ctx, "rida:edit:j").Val(); v != `{"age":31,"tags":["a"],"x":null,"bin":"é","city":"Oslo"}` {
		t.Errorf("json %s", v)
	}
	if m := r.HGetAll(ctx, "rida:edit:h").Val(); len(m) != 2 || m["a"] != "10" || m["c"] != "3" || r.TTL(ctx, "rida:edit:h").Val() < 400*time.Second {
		t.Errorf("hash %v", m)
	}
	if l := r.LRange(ctx, "rida:edit:l", 0, -1).Val(); strings.Join(l, ",") != "p,q,3" || r.TTL(ctx, "rida:edit:l").Val() < 50*time.Minute {
		t.Errorf("list %v, TTL %v", l, r.TTL(ctx, "rida:edit:l").Val())
	}
	if z := r.ZRangeWithScores(ctx, "rida:edit:z", 0, -1).Val(); len(z) != 2 || z[0].Member != "three" || z[1].Score != 5 {
		t.Errorf("zset %v", z)
	}
	if m := r.HGetAll(ctx, "rida:edit:new").Val(); m["name"] != "Bo" || m["n"] != "2" {
		t.Errorf("new hash %v", m)
	}
	if v := r.Get(ctx, "rida:edit:new2").Val(); v != "plain \"text\"\n" || r.TTL(ctx, "rida:edit:new2").Val() <= 0 {
		t.Errorf("new string %q", v)
	}
	if len(res.Applied) != len(changes) || *res.Applied[2].Values["a"] != "10" || *res.Applied[2].Original["a"] != "1" {
		t.Errorf("applied %+v", res.Applied)
	}

	// The undo script, run through Rida, puts every key back exactly.
	for _, s := range res.Undo {
		st, err := c.Query(ctx, s)
		if err != nil {
			t.Fatalf("undo %s: %v", s, err)
		}
		st.Close()
	}
	for k, d := range dumps {
		if got := r.Dump(ctx, k).Val(); got != d {
			t.Errorf("%s is not as it was", k)
		}
	}
	if n := r.Exists(ctx, "rida:edit:new", "rida:edit:new2").Val(); n != 0 {
		t.Errorf("%d new keys left", n)
	}
	if r.TTL(ctx, "rida:edit:h").Val() != -1 {
		t.Error("the hash kept its TTL")
	}

	// A delete, put back by its undo.
	del := []driver.RowChange{{Kind: driver.RowDelete, Key: map[string]string{"key": "rida:edit:big"}, Original: rowOf(t, c, "rida:edit:big", "type", "length", "value")}}
	res, err = c.ApplyRows(ctx, o, del, time.Second)
	if err != nil || r.Exists(ctx, "rida:edit:big").Val() != 0 {
		t.Fatalf("delete: %v", err)
	}
	if res.Applied != nil {
		t.Error("a list longer than its cells show was kept for undo from its cells")
	}
	if _, err := c.Query(ctx, res.Undo[0]); err != nil || r.Dump(ctx, "rida:edit:big").Val() != dumps["rida:edit:big"] {
		t.Errorf("restore: %v", err)
	}
}

func TestEditKeysProblems(t *testing.T) {
	c := connect(t)
	ctx := context.Background()
	editKeys(t, c)
	o := driver.Object{Name: "rida:edit:*"}
	j := rowOf(t, c, "rida:edit:j", "age", "tags")
	plan, err := c.CheckRows(ctx, o, []driver.RowChange{
		{Kind: driver.RowUpdate, Key: map[string]string{"key": "rida:edit:s"}, Values: map[string]*string{"value": ptr("x")}, Original: map[string]*string{"value": ptr("not hello")}},
		{Kind: driver.RowUpdate, Key: map[string]string{"key": "rida:edit:j"}, Values: map[string]*string{"age": ptr("old"), "type": ptr("hash"), "ttl": ptr("-1")},
			Original: map[string]*string{"age": j["age"], "type": ptr("string")}},
		{Kind: driver.RowUpdate, Key: map[string]string{"key": "rida:edit:big"}, Values: map[string]*string{"value": ptr("[1]")}},
		{Kind: driver.RowUpdate, Key: map[string]string{"key": "rida:edit:s"}, Values: map[string]*string{"field": ptr("1")}},
		{Kind: driver.RowDelete, Key: map[string]string{"key": "rida:edit:gone"}},
		{Kind: driver.RowInsert, Values: map[string]*string{"key": ptr("rida:edit:h"), "type": ptr("stream")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range plan.Problems {
		got = append(got, p.Column+": "+p.Message)
	}
	for _, w := range []string{
		": The key was changed since it was read; read it again to edit it",
		`age: "old" is not a number`,
		"type: A key's type cannot change; delete it and add it again",
		"ttl: A TTL is a whole number of seconds above 0; clear it to keep the key",
		"value: Rida shows only the first 10 items, so it cannot write the list back; change it with a command",
		"field: The value is not a JSON object, so it has no fields; change the value instead",
		": The key is gone; it was deleted, or expired, since it was read",
		"key: A key with this name exists; edit it instead",
		"type: Rida adds keys of type string, hash, list, set, zset, ReJSON-RL from the grid",
	} {
		found := false
		for _, g := range got {
			found = found || g == w
		}
		if !found {
			t.Errorf("no problem %q in\n%s", w, strings.Join(got, "\n"))
		}
	}

	// A key changed between the check and the commit is left alone.
	ch := []driver.RowChange{{Kind: driver.RowUpdate, Key: map[string]string{"key": "rida:edit:s"}, Values: map[string]*string{"value": ptr("x")}, Original: map[string]*string{"value": ptr("hello")}}}
	if _, err := c.ApplyRows(ctx, o, ch, time.Second); err != nil {
		t.Fatal(err)
	}
	_, err = c.ApplyRows(ctx, o, ch, time.Second)
	if !errors.Is(err, driver.ErrRowProblems) {
		t.Errorf("stale edit: %v", err)
	}
}

func TestBinaryQuote(t *testing.T) {
	s := "a\x00\xff\"\\\n\x80é"
	words, err := parse("RESTORE k 0 " + binaryQuote(s))
	if err != nil || words[3].text != s {
		t.Errorf("%v: %v", words, err)
	}
	if got := commandText([]string{"SET", "user:1", "two words", "é"}); got != `SET user:1 "two words" "é"` {
		t.Errorf("command %s", got)
	}
}
