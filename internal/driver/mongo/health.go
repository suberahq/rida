package mongo

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/suberahq/rida/internal/driver"
	hk "github.com/suberahq/rida/internal/driver/healthkit"
)

const (
	lagWarn = 30 * time.Second
	lagFail = 5 * time.Minute
	// A collection read whole this often, with this many documents, is
	// worth an index.
	scansWarn = 100
	scanDocs  = 10_000
	dirtyWarn = 0.20
)

const (
	aboutScans       = "Collections read whole, document by document, since the server started. A query that filters a large collection without an index reads every document."
	aboutReplication = "Whether each member of the replica set is healthy, and how far behind the primary each secondary is."
	aboutCache       = "Changed data in WiredTiger's cache not yet written to disk. Past a fifth of the cache, writes slow while it is written out."
)

// collStat is one collection's $collStats.
type collStat struct {
	name                     string
	count, bytes, indexBytes int64
	scans                    int64
	indexSizes               map[string]int64
	unique                   map[string]bool
	usedSince                map[string]time.Time
	usedOps                  map[string]int64
}

func (c *mgConn) collStats(ctx context.Context) ([]collStat, error) {
	specs, err := c.db.ListCollectionSpecifications(ctx, bson.D{{Key: "type", Value: "collection"}})
	if err != nil {
		return nil, err
	}
	var out []collStat
	for _, sp := range specs {
		if strings.HasPrefix(sp.Name, "system.") {
			continue
		}
		cs := collStat{name: sp.Name, indexSizes: map[string]int64{}, unique: map[string]bool{}, usedSince: map[string]time.Time{}, usedOps: map[string]int64{}}
		coll := c.db.Collection(sp.Name)
		cur, err := coll.Aggregate(ctx, bson.A{bson.D{{Key: "$collStats", Value: bson.D{{Key: "storageStats", Value: bson.D{}}, {Key: "queryExecStats", Value: bson.D{}}}}}})
		if err != nil {
			continue
		}
		var stats []struct {
			Storage struct {
				Count       int64            `bson:"count"`
				StorageSize int64            `bson:"storageSize"`
				IndexSize   int64            `bson:"totalIndexSize"`
				IndexSizes  map[string]int64 `bson:"indexSizes"`
			} `bson:"storageStats"`
			Query struct {
				Scans struct {
					Total int64 `bson:"total"`
				} `bson:"collectionScans"`
			} `bson:"queryExecStats"`
		}
		if cur.All(ctx, &stats) != nil || len(stats) == 0 {
			continue
		}
		st := stats[0]
		cs.count, cs.bytes, cs.indexBytes, cs.scans = st.Storage.Count, st.Storage.StorageSize, st.Storage.IndexSize, st.Query.Scans.Total
		for k, v := range st.Storage.IndexSizes {
			cs.indexSizes[k] = v
		}
		if cur, err := coll.Aggregate(ctx, bson.A{bson.D{{Key: "$indexStats", Value: bson.D{}}}}); err == nil {
			var ix []struct {
				Name     string `bson:"name"`
				Accesses struct {
					Ops   int64     `bson:"ops"`
					Since time.Time `bson:"since"`
				} `bson:"accesses"`
				Spec bson.M `bson:"spec"`
			}
			if cur.All(ctx, &ix) == nil {
				for _, i := range ix {
					cs.usedOps[i.Name], cs.usedSince[i.Name] = i.Accesses.Ops, i.Accesses.Since
					if u, ok := i.Spec["unique"].(bool); ok && u {
						cs.unique[i.Name] = true
					}
				}
			}
		}
		out = append(out, cs)
	}
	return out, nil
}

// Health runs the checks on the server's running operations and
// transactions, the database's indexes and collection scans, its replica
// set and its cache.
func (c *mgConn) Health(ctx context.Context) (driver.Health, error) {
	h := hk.New("MongoDB")
	var status struct {
		Uptime      int64 `bson:"uptime"`
		Connections struct {
			Current   int64 `bson:"current"`
			Available int64 `bson:"available"`
			Rejected  int64 `bson:"rejected"`
		} `bson:"connections"`
		WiredTiger struct {
			Cache bson.M `bson:"cache"`
		} `bson:"wiredTiger"`
	}
	if err := c.client.Database("admin").RunCommand(ctx, bson.D{{Key: "serverStatus", Value: 1}}).Decode(&status); err != nil {
		return h, err
	}
	h.StatsSinceMs = status.Uptime * 1000
	h.MaxConnections = int(status.Connections.Current + status.Connections.Available)
	cache := func(k string) int64 { return toInt(status.WiredTiger.Cache[k]) }
	if req := cache("pages requested from the cache"); req > 0 {
		h.CacheHit = 1 - float64(cache("pages read into cache"))/float64(req)
	}

	act, aerr := c.Activity(ctx)
	sessions := hk.Sessions(act)
	if aerr == nil {
		hk.Figures(&h, sessions)
	}
	// The server's count, with Rida's own and other users' connections.
	h.Connections = int(status.Connections.Current)
	colls, cerr := c.collStats(ctx)
	if cerr == nil {
		h.DatabaseBytes = 0
		for _, cs := range colls {
			h.DatabaseBytes += cs.bytes + cs.indexBytes
			h.Largest = append(h.Largest, driver.LargeTable{Schema: c.dbName, Name: cs.name, Bytes: cs.bytes + cs.indexBytes})
		}
		sort.Slice(h.Largest, func(i, j int) bool { return h.Largest[i].Bytes > h.Largest[j].Bytes })
		h.Largest = h.Largest[:min(len(h.Largest), 8)]
	}
	h.LargestLabel = "Largest collections"

	if aerr != nil {
		why := "Rida may not list the server's operations: " + aerr.Error()
		h.Checks = append(h.Checks, hk.Skipped("slow-queries", "Long-running queries", hk.AboutSlow, why),
			hk.Skipped("idle-transactions", "Idle transactions", hk.AboutIdle, why))
	} else {
		h.Checks = append(h.Checks, hk.SlowQueries(sessions, "Open Activity"), hk.IdleTransactions(sessions))
	}
	if cerr != nil {
		why := "Rida may not read the collections' statistics: " + cerr.Error()
		h.Checks = append(h.Checks, hk.Skipped("unused-indexes", "Unused indexes", hk.AboutUnused, why),
			hk.Skipped("collection-scans", "Collection scans", aboutScans, why))
	} else {
		h.Checks = append(h.Checks, c.unusedIndexes(colls, h.StatsSinceMs), scansCheck(c.dbName, colls))
	}
	h.Checks = append(h.Checks, c.replicationCheck(ctx), cacheCheck(cache("tracked dirty bytes in the cache"), cache("maximum bytes configured")))
	if aerr == nil {
		ch := hk.ConnectionCount(sessions, h.Connections, h.MaxConnections)
		if r := status.Connections.Rejected; r > 0 && ch.Status == driver.HealthPass {
			ch.Status = driver.HealthWarning
			ch.Detail += fmt.Sprintf("; %s refused since the server started", hk.Many(int(r), "1 connection was", hk.Number(r)+" connections were"))
		}
		h.Checks = append(h.Checks, ch)
	}
	return h, nil
}

func toInt(v any) int64 {
	switch n := v.(type) {
	case int32:
		return int64(n)
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}

// shellComment turns the SQL comments of a health script into the
// shell's.
var shellComment = regexp.MustCompile(`(?m)(^|\s)-- `)

func (c *mgConn) unusedIndexes(colls []collStat, uptimeMs int64) driver.HealthCheck {
	var rows []hk.Index
	statsMs := uptimeMs
	for _, cs := range colls {
		for name, ops := range cs.usedOps {
			// The statistics restart with the server, or with the index.
			if since := cs.usedSince[name]; !since.IsZero() {
				statsMs = min(statsMs, time.Since(since).Milliseconds())
			}
			if ops > 0 || name == "_id_" || cs.unique[name] {
				continue
			}
			size, ok := cs.indexSizes[name]
			if !ok {
				size = -1
			}
			rows = append(rows, hk.Index{Schema: c.dbName, Name: name, Table: cs.name, Bytes: size})
		}
	}
	ch := hk.UnusedIndexes(rows, statsMs, "Counts restart when the server restarts.", func(i hk.Index) string {
		return fmt.Sprintf("db.getCollection(%s).dropIndex(%s)", strconv.Quote(i.Table), strconv.Quote(i.Name))
	})
	ch.About = "Indexes no query has used since the statistics began, leaving out _id and unique indexes. Each one slows writes and takes space."
	ch.SQL = shellComment.ReplaceAllString(ch.SQL, "$1// ")
	return ch
}

func scansCheck(db string, colls []collStat) driver.HealthCheck {
	ch := hk.Check("collection-scans", "Collection scans", aboutScans)
	sort.Slice(colls, func(i, j int) bool { return colls[i].scans*colls[i].count > colls[j].scans*colls[j].count })
	for _, cs := range colls {
		if cs.scans >= scansWarn && cs.count >= scanDocs {
			ch.Items = append(ch.Items, driver.HealthItem{Schema: db, Name: cs.name, Bytes: cs.bytes,
				Detail: fmt.Sprintf("read whole %s times, %s documents", hk.Number(cs.scans), hk.Number(cs.count))})
		}
	}
	if len(ch.Items) == 0 {
		ch.Detail = "No large collection is read whole often"
		return ch
	}
	ch.Status = driver.HealthWarning
	ch.Detail = fmt.Sprintf("%s read whole often; explain the queries on them to find the filter an index would serve",
		hk.Many(len(ch.Items), "1 large collection is", fmt.Sprintf("%d large collections are", len(ch.Items))))
	ch.Items = hk.Limit(ch.Items)
	ch.Action, ch.ActionLabel = driver.HealthActionTables, "Open"
	return ch
}

func (c *mgConn) replicationCheck(ctx context.Context) driver.HealthCheck {
	ch := hk.Check("replication", "Replica set", aboutReplication)
	var rs struct {
		Set     string `bson:"set"`
		Members []struct {
			Name   string    `bson:"name"`
			State  string    `bson:"stateStr"`
			Health float64   `bson:"health"`
			Optime time.Time `bson:"optimeDate"`
		} `bson:"members"`
	}
	err := c.client.Database("admin").RunCommand(ctx, bson.D{{Key: "replSetGetStatus", Value: 1}}).Decode(&rs)
	if err != nil {
		if strings.Contains(err.Error(), "NoReplicationEnabled") || strings.Contains(err.Error(), "not running with --replSet") {
			return hk.Skipped(ch.ID, ch.Name, ch.About, "The server is not in a replica set")
		}
		return hk.Skipped(ch.ID, ch.Name, ch.About, "Rida may not read the replica set's status: "+err.Error())
	}
	var primary time.Time
	for _, m := range rs.Members {
		if m.State == "PRIMARY" {
			primary = m.Optime
		}
	}
	var worst time.Duration
	var down []string
	for _, m := range rs.Members {
		item := driver.HealthItem{Name: m.Name, Detail: strings.ToLower(m.State), Bytes: -1}
		switch m.State {
		case "PRIMARY", "ARBITER":
		case "SECONDARY":
			if !primary.IsZero() {
				lag := primary.Sub(m.Optime)
				worst = max(worst, lag)
				item.Detail += ", " + hk.Duration(lag.Milliseconds()) + " behind"
			}
		default:
			down = append(down, m.Name)
		}
		if m.Health == 0 {
			down = append(down, m.Name)
		}
		ch.Items = append(ch.Items, item)
	}
	switch {
	case primary.IsZero():
		ch.Status, ch.Detail = driver.HealthFail, "The replica set "+rs.Set+" has no primary, so it takes no writes"
	case len(down) > 0:
		ch.Status, ch.Detail = driver.HealthFail, fmt.Sprintf("%s of %s not healthy: %s", hk.Many(len(down), "1 member", fmt.Sprintf("%d members", len(down))),
			rs.Set, strings.Join(down, ", "))
	default:
		ch.Detail = fmt.Sprintf("%s in %s; the furthest secondary is %s behind", hk.Many(len(rs.Members), "1 member", fmt.Sprintf("%d members", len(rs.Members))),
			rs.Set, hk.Duration(worst.Milliseconds()))
		switch {
		case worst >= lagFail:
			ch.Status = driver.HealthFail
		case worst >= lagWarn:
			ch.Status = driver.HealthWarning
		}
	}
	return ch
}

func cacheCheck(dirty, max int64) driver.HealthCheck {
	ch := hk.Check("cache-dirty", "Unwritten cache", aboutCache)
	if max <= 0 {
		return hk.Skipped(ch.ID, ch.Name, ch.About, "The server does not use WiredTiger's cache")
	}
	share := float64(dirty) / float64(max)
	ch.Detail = fmt.Sprintf("%s of the %s cache holds changes not yet on disk", hk.Percent(share), hk.ByteSize(max))
	if share >= dirtyWarn {
		ch.Status = driver.HealthWarning
		ch.Detail += "; writes slow while it is written out, as the disk may not keep up"
	}
	return ch
}

var _ driver.HealthConn = (*mgConn)(nil)
