package redis

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
	hk "github.com/suberahq/rida/internal/driver/healthkit"
)

const (
	memoryWarn = 0.80
	memoryFail = 0.90
	// Fragmentation is worth a look above this ratio, when it wastes at
	// least fragWaste bytes.
	fragWarn  = 1.5
	fragWaste = 100 << 20
	// A command slower than slowlog-log-slower-than, this recently.
	slowRecent = time.Hour
	lagWarn    = 30 * time.Second
	lagFail    = 5 * time.Minute
	// saveStale is how old the last snapshot may be, with changes since
	// and no append-only file, before a restart would lose much.
	saveStale = 24 * time.Hour
)

const (
	aboutMemory      = "Memory in use, against maxmemory, or the machine's memory when there is no limit. At the limit Redis evicts keys, or refuses writes."
	aboutEvictions   = "Keys Redis removed since it started to stay under maxmemory."
	aboutPersistence = "Whether the data is saved to disk, and whether the last save worked. Without either, a restart loses every key."
	aboutFrag        = "Memory the operating system gave Redis that its data does not use, after many keys of varied sizes come and go."
	aboutSlow        = "Commands in the slow log from the last hour. Redis runs one command at a time, so every other client waits for a slow one. Only command names are shown, never their values."
	aboutReplication = "Whether a replica is connected to its primary, and how far behind each replica is."
)

// info reads INFO's sections as one map.
func (c *rdConn) info(ctx context.Context, sections ...string) (map[string]string, error) {
	text, err := c.client.Info(ctx, sections...).Result()
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, ":"); ok {
			out[k] = v
		}
	}
	return out, nil
}

func num(m map[string]string, k string) int64 {
	n, _ := strconv.ParseInt(m[k], 10, 64)
	return n
}

// Health runs the checks on the server's memory, persistence, slow log,
// replication and clients.
func (c *rdConn) Health(ctx context.Context) (driver.Health, error) {
	h := hk.New("Redis")
	h.SizeLabel, h.HitLabel, h.LargestLabel = "Memory in use", "Key hit rate", "Largest key patterns"
	inf, err := c.info(ctx, "server", "clients", "memory", "persistence", "stats", "replication")
	if err != nil {
		return h, err
	}
	h.DatabaseBytes = num(inf, "used_memory")
	h.StatsSinceMs = num(inf, "uptime_in_seconds") * 1000
	h.MaxConnections = int(num(inf, "maxclients"))
	if hits, misses := num(inf, "keyspace_hits"), num(inf, "keyspace_misses"); hits+misses > 0 {
		h.CacheHit = float64(hits) / float64(hits+misses)
	}

	h.Largest = c.largest(ctx)
	act, aerr := c.Activity(ctx)
	sessions := hk.Sessions(act)
	if aerr == nil {
		h.Connections = len(sessions)
	}
	h.Checks = append(h.Checks,
		memoryCheck(inf),
		evictionsCheck(inf),
		c.persistenceCheck(ctx, inf),
		fragmentationCheck(inf),
		c.slowCheck(ctx),
		replicationCheck(inf),
	)
	if aerr != nil {
		h.Checks = append(h.Checks, hk.Skipped("connections", "Connections", hk.AboutConnections, "Rida may not list the clients: "+aerr.Error()))
	} else {
		ch := hk.ConnectionUse(sessions, h.MaxConnections)
		if r := num(inf, "rejected_connections"); r > 0 && ch.Status == driver.HealthPass {
			ch.Status = driver.HealthWarning
			ch.Detail += fmt.Sprintf(" %s refused since the server started, at maxclients.", hk.Many(int(r), "1 connection was", hk.Number(r)+" connections were"))
		}
		h.Checks = append(h.Checks, ch)
	}
	return h, nil
}

// largest are the key patterns holding the most memory, by estimate,
// among the patterns with the most keys.
func (c *rdConn) largest(ctx context.Context) []driver.LargeTable {
	objs, err := c.Objects(ctx)
	if err != nil {
		return []driver.LargeTable{}
	}
	sort.Slice(objs, func(i, j int) bool { return objs[i].RowEstimate > objs[j].RowEstimate })
	out := []driver.LargeTable{}
	for _, o := range objs[:min(len(objs), 20)] {
		if b := c.memory(ctx, o.Name, o.RowEstimate); b > 0 {
			out = append(out, driver.LargeTable{Schema: o.Schema, Name: o.Name, Bytes: b})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Bytes > out[j].Bytes })
	return out[:min(len(out), 8)]
}

func memoryCheck(inf map[string]string) driver.HealthCheck {
	ch := hk.Check("memory", "Memory", aboutMemory)
	used, limit := num(inf, "used_memory"), num(inf, "maxmemory")
	policy := inf["maxmemory_policy"]
	against := "maxmemory"
	if limit == 0 {
		limit, against = num(inf, "total_system_memory"), "the machine's memory"
	}
	if limit <= 0 {
		ch.Detail = hk.ByteSize(used) + " in use; Redis does not say how much it may use."
		return ch
	}
	share := float64(used) / float64(limit)
	ch.Detail = fmt.Sprintf("%s in use, %s of %s (%s).", hk.ByteSize(used), hk.Percent(share), against, hk.ByteSize(limit))
	full := "keys are evicted by " + policy
	if policy == "noeviction" || policy == "" {
		full = "writes are refused"
	}
	switch {
	case share >= memoryFail:
		ch.Status = driver.HealthFail
		ch.Detail += " At the limit " + full + "."
	case share >= memoryWarn:
		ch.Status = driver.HealthWarning
		ch.Detail += " At the limit " + full + "."
	}
	return ch
}

func evictionsCheck(inf map[string]string) driver.HealthCheck {
	ch := hk.Check("evictions", "Evicted keys", aboutEvictions)
	n := num(inf, "evicted_keys")
	if n == 0 {
		ch.Detail = "No key was evicted since the server started."
		return ch
	}
	ch.Status = driver.HealthWarning
	ch.Detail = fmt.Sprintf("%s evicted since the server started, to stay under maxmemory. If Redis holds more than a cache, raise maxmemory.",
		hk.Many(int(n), "1 key was", hk.Number(n)+" keys were"))
	return ch
}

func (c *rdConn) persistenceCheck(ctx context.Context, inf map[string]string) driver.HealthCheck {
	ch := hk.Check("persistence", "Saving to disk", aboutPersistence)
	aof := inf["aof_enabled"] == "1"
	var problems []string
	if inf["rdb_last_bgsave_status"] != "" && inf["rdb_last_bgsave_status"] != "ok" {
		problems = append(problems, "the last snapshot failed")
	}
	if aof && inf["aof_last_write_status"] != "" && inf["aof_last_write_status"] != "ok" {
		problems = append(problems, "the last write to the append-only file failed")
	}
	if aof && inf["aof_last_bgrewrite_status"] != "" && inf["aof_last_bgrewrite_status"] != "ok" {
		problems = append(problems, "the last rewrite of the append-only file failed")
	}
	if len(problems) > 0 {
		ch.Status = driver.HealthFail
		ch.Detail = upperFirst(strings.Join(problems, ", and ")) + "; read the server's log for why."
		return ch
	}
	saves := ""
	if v, err := c.client.ConfigGet(ctx, "save").Result(); err == nil {
		saves = strings.TrimSpace(v["save"])
	} else {
		saves = "unknown"
	}
	changes := num(inf, "rdb_changes_since_last_save")
	age := time.Since(time.Unix(num(inf, "rdb_last_save_time"), 0))
	switch {
	case aof:
		ch.Detail = "Every write goes to the append-only file, and the last writes worked."
	case saves == "":
		ch.Status = driver.HealthWarning
		ch.Detail = "Neither snapshots nor an append-only file are on, so a restart loses every key."
	case changes > 0 && age > saveStale:
		ch.Status = driver.HealthWarning
		ch.Detail = fmt.Sprintf("The last snapshot is %s old, and %s since are not saved.", hk.Duration(age.Milliseconds()),
			hk.Many(int(changes), "1 change", hk.Number(changes)+" changes"))
	default:
		ch.Detail = "Snapshots are on, and the last one worked."
	}
	return ch
}

func fragmentationCheck(inf map[string]string) driver.HealthCheck {
	ch := hk.Check("fragmentation", "Fragmentation", aboutFrag)
	ratio, _ := strconv.ParseFloat(inf["mem_fragmentation_ratio"], 64)
	waste := num(inf, "used_memory_rss") - num(inf, "used_memory")
	ch.Detail = fmt.Sprintf("The server holds %.2f times the memory its data uses.", ratio)
	if ratio > fragWarn && waste >= fragWaste {
		ch.Status = driver.HealthWarning
		ch.Detail += fmt.Sprintf(" %s is unused; activedefrag can give it back.", hk.ByteSize(waste))
	}
	return ch
}

func (c *rdConn) slowCheck(ctx context.Context) driver.HealthCheck {
	ch := hk.Check("slow-commands", "Slow commands", aboutSlow)
	logs, err := c.client.SlowLogGet(ctx, 128).Result()
	if err != nil {
		return hk.Skipped(ch.ID, ch.Name, ch.About, "Rida may not read the slow log: "+err.Error())
	}
	var worst time.Duration
	for _, l := range logs {
		if time.Since(l.Time) > slowRecent || len(l.Args) == 0 {
			continue
		}
		worst = max(worst, l.Duration)
		// The command's name only: its arguments are the user's data.
		name := strings.ToUpper(l.Args[0])
		detail := fmt.Sprintf("took %s, %s ago", durationText(l.Duration), hk.Duration(time.Since(l.Time).Milliseconds()))
		if l.ClientName != "" {
			detail += ", from " + l.ClientName
		}
		ch.Items = append(ch.Items, driver.HealthItem{Name: name, Detail: detail, Bytes: -1})
	}
	if len(ch.Items) == 0 {
		ch.Detail = "No command in the last hour was slow enough for the slow log."
		return ch
	}
	ch.Status = driver.HealthWarning
	ch.Detail = fmt.Sprintf("%s in the last hour; the slowest took %s, while every other client waited.",
		hk.Many(len(ch.Items), "1 slow command", fmt.Sprintf("%d slow commands", len(ch.Items))), durationText(worst))
	ch.Items = hk.Limit(ch.Items)
	return ch
}

func durationText(d time.Duration) string {
	if d < time.Second {
		return strconv.FormatFloat(float64(d.Microseconds())/1000, 'f', 1, 64) + " ms"
	}
	return hk.Duration(d.Milliseconds())
}

func replicationCheck(inf map[string]string) driver.HealthCheck {
	ch := hk.Check("replication", "Replication", aboutReplication)
	if inf["role"] == "slave" {
		ch.Items = append(ch.Items, driver.HealthItem{Name: inf["master_host"] + ":" + inf["master_port"], Bytes: -1})
		if inf["master_link_status"] != "up" {
			ch.Status = driver.HealthFail
			ch.Detail = "This replica is not connected to its primary, so it serves old data."
			if down := num(inf, "master_link_down_since_seconds"); down > 0 {
				ch.Detail = fmt.Sprintf("This replica lost its primary %s ago, so it serves old data.", hk.Duration(down*1000))
			}
			return ch
		}
		ch.Detail = "This replica is connected to its primary."
		return ch
	}
	n := num(inf, "connected_slaves")
	if n == 0 {
		return hk.Skipped(ch.ID, ch.Name, ch.About, "The server has no replicas.")
	}
	var worst int64
	for i := int64(0); i < n; i++ {
		fields := map[string]string{}
		for _, f := range strings.Split(inf[fmt.Sprintf("slave%d", i)], ",") {
			if k, v, ok := strings.Cut(f, "="); ok {
				fields[k] = v
			}
		}
		lag := num(fields, "lag") * 1000
		worst = max(worst, lag)
		item := driver.HealthItem{Name: fields["ip"] + ":" + fields["port"], Detail: fields["state"] + ", " + hk.Duration(lag) + " behind", Bytes: -1}
		ch.Items = append(ch.Items, item)
	}
	ch.Detail = fmt.Sprintf("%s; the furthest is %s behind.", hk.Many(int(n), "1 replica", fmt.Sprintf("%d replicas", n)), hk.Duration(worst))
	switch {
	case worst >= lagFail.Milliseconds():
		ch.Status = driver.HealthFail
	case worst >= lagWarn.Milliseconds():
		ch.Status = driver.HealthWarning
	}
	return ch
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

var _ driver.HealthConn = (*rdConn)(nil)
