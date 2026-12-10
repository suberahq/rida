package redis

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func TestKeyIn(t *testing.T) {
	for _, c := range []struct{ pattern, given, want string }{
		{"customer:*", "customer:42", "customer:42"},
		{"customer:*", "42", "customer:42"},
		{"customer:*:tags", "7", "customer:7:tags"},
		{"customer:*:tags", "customer:7:tags", "customer:7:tags"},
		{`odd\*key`, "odd*key", "odd*key"},
		{"a:*:b:*", "a:1:b:2", "a:1:b:2"},
	} {
		got, ok := keyIn(c.pattern, c.given, globRegexp(c.pattern))
		if !ok || got != c.want {
			t.Errorf("%s %s: %q %v", c.pattern, c.given, got, ok)
		}
	}
	for _, c := range []struct{ pattern, given string }{{`odd\*key`, "oddXkey"}, {"a:*:b:*", "1"}, {"exact", "other"}} {
		if got, ok := keyIn(c.pattern, c.given, globRegexp(c.pattern)); ok {
			t.Errorf("%s %s: %q", c.pattern, c.given, got)
		}
	}
}

func TestImport(t *testing.T) {
	c := connect(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("ridaimp%d", time.Now().UnixNano())
	pattern := prefix + ":*"
	t.Cleanup(func() {
		keys, _ := c.client.Keys(context.Background(), prefix+":*").Result()
		if len(keys) > 0 {
			c.client.Del(context.Background(), keys...)
		}
	})
	c.client.HSet(ctx, prefix+":1", "name", "Old", "plan", "free")
	c.client.Expire(ctx, prefix+":1", time.Hour)
	o := driver.Object{Name: pattern}

	in := driver.ImportRows{
		Columns: []string{"key", "name", "plan", "ttl"},
		Rows: [][]*string{
			{ptr("1"), ptr("Ann"), nil, nil},              // there: updated, plan kept
			{ptr("2"), ptr("Bob"), ptr("pro"), ptr("60")}, // new, by the part for *
			{ptr(prefix + ":3"), ptr("Cy"), nil, nil},     // new, whole key
			{ptr("2"), ptr("Bob again"), nil, nil},        // repeats row 1
			{ptr("4"), ptr("Di"), nil, ptr("soon")},       // a bad TTL
			{ptr("other:5"), ptr("Ed"), nil, nil},         // becomes prefix:other:5, still a key of it
		},
		OnMatch: driver.ImportUpdate,
	}
	check, err := c.CheckImport(ctx, o, in)
	if err != nil {
		t.Fatal(err)
	}
	if check.Existing[0] != prefix+":1" || check.Duplicates[3] != 1 || len(check.Problems) != 1 || check.Problems[0].Change != 4 ||
		check.Problems[0].Column != "ttl" || len(check.Preview) != 3 || *check.Preview[0][0] != prefix+":2" {
		t.Fatalf("check %+v", check)
	}
	if _, err := c.ApplyImport(ctx, o, driver.ImportRows{Columns: []string{"name"}, Rows: [][]*string{{ptr("x")}}}, driver.ImportOptions{}); err != driver.ErrImportMissing {
		t.Errorf("no key: %v", err)
	}
	stop := in
	stop.OnMatch = driver.ImportStop
	if _, err := c.ApplyImport(ctx, o, stop, driver.ImportOptions{}); err != driver.ErrImportMatches {
		t.Errorf("stop: %v", err)
	}

	res, err := c.ApplyImport(ctx, o, in, driver.ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(res.Added) != "[1 2 5]" || fmt.Sprint(res.Updated) != "[0]" || res.Statement == "" {
		t.Fatalf("result %+v", res)
	}
	h := c.client.HGetAll(ctx, prefix+":1").Val()
	if h["name"] != "Ann" || h["plan"] != "free" || c.client.TTL(ctx, prefix+":1").Val() <= 0 {
		t.Errorf("updated %v", h)
	}
	if c.client.HGet(ctx, prefix+":2", "plan").Val() != "pro" || c.client.TTL(ctx, prefix+":2").Val() <= 0 {
		t.Error("key 2")
	}
	if c.client.Type(ctx, prefix+":3").Val() != "hash" || c.client.Exists(ctx, prefix+":4").Val() != 0 {
		t.Error("keys 3 and 4")
	}

	// The undo script deletes what was added and puts key 1 back.
	for _, line := range res.Undo {
		st, err := c.Query(ctx, line)
		if err != nil {
			t.Fatalf("%s: %v", line, err)
		}
		st.Close()
	}
	if n := c.client.Exists(ctx, prefix+":2", prefix+":3", prefix+":other:5").Val(); n != 0 {
		t.Errorf("%d added keys left", n)
	}
	if h := c.client.HGetAll(ctx, prefix+":1").Val(); h["name"] != "Old" {
		t.Errorf("key 1 after undo %v", h)
	}

	// Skip leaves keys there alone; plain values go in as strings.
	strs := driver.ImportRows{Columns: []string{"key", "value"}, Rows: [][]*string{{ptr("1"), ptr("x")}, {ptr("9"), ptr("nine")}}, OnMatch: driver.ImportSkip}
	c.client.Del(ctx, prefix+":1")
	c.client.Set(ctx, prefix+":1", "one", 0)
	res, err = c.ApplyImport(ctx, o, strs, driver.ImportOptions{})
	if err != nil || fmt.Sprint(res.Added) != "[1]" || c.client.Get(ctx, prefix+":1").Val() != "one" || c.client.Get(ctx, prefix+":9").Val() != "nine" {
		t.Errorf("skip %+v %v", res, err)
	}
}
