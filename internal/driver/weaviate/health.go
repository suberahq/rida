package weaviate

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/suberahq/rida/internal/driver"
	hk "github.com/suberahq/rida/internal/driver/healthkit"
)

const (
	// queueWarn is how many objects may wait to be indexed before
	// searches, which compare those one by one, slow down.
	queueWarn = 100_000
	// compressWarn is how many objects a collection holds before its
	// vectors, kept in memory whole, are worth compressing.
	compressWarn = 1_000_000
	// largestShown is how many tables Largest lists.
	largestShown = 10
)

const (
	aboutNodes       = "Whether each node of the cluster answers and is healthy. A node that is down takes the shards it holds with it."
	aboutReadOnly    = "Shards set read-only, which refuse writes. Weaviate sets a shard read-only when its disk fills up past DISK_USE_READONLY_PERCENTAGE, and leaves it so after space is freed."
	aboutIndexing    = "Objects waiting in the vector index's queue. A search compares each of them one by one, so a long queue slows searches."
	aboutReplication = "Collections kept on only one node of a cluster. When that node is down, their objects cannot be read or written."
	aboutCompression = "Large collections whose vectors are not compressed. Weaviate keeps vectors in memory, and PQ, SQ, BQ or RQ compression saves most of it."
)

// shard is a shard as GET /v1/nodes?output=verbose describes it.
type shard struct {
	Name                 string `json:"name"`
	Class                string `json:"class"`
	ObjectCount          int64  `json:"objectCount"`
	VectorIndexingStatus string `json:"vectorIndexingStatus"`
	VectorQueueLength    int64  `json:"vectorQueueLength"`
	Compressed           bool   `json:"compressed"`
}

// node is a node of the cluster, with its shards.
type node struct {
	Name    string  `json:"name"`
	Status  string  `json:"status"`
	Version string  `json:"version"`
	Shards  []shard `json:"shards"`
}

// Health runs the checks on the cluster's nodes and shards, and counts
// each collection's objects.
func (c *wvConn) Health(ctx context.Context) (driver.Health, error) {
	h := hk.New("Weaviate")
	h.LargestLabel, h.LargestUnit = "Largest collections", "objects"

	objs, err := c.Objects(ctx)
	if err != nil {
		return h, err
	}
	var total int64
	tenants := 0
	for _, o := range objs {
		if strings.Contains(o.Name, tenantSep) {
			tenants++
		}
		if o.RowEstimate > 0 {
			total += o.RowEstimate
			h.Largest = append(h.Largest, driver.LargeTable{Schema: Collections, Name: o.Name, Bytes: -1, Count: o.RowEstimate})
		}
	}
	sort.SliceStable(h.Largest, func(i, j int) bool { return h.Largest[i].Count > h.Largest[j].Count })
	if len(h.Largest) > largestShown {
		h.Largest = h.Largest[:largestShown]
	}
	classes, err := c.schema(ctx, false)
	if err != nil {
		return h, err
	}
	collections := len(classes)
	in := plural(collections, "collection")
	if tenants > 0 {
		in += " and " + plural(tenants, "tenant")
	}
	objects := driver.HealthFigure{Label: "Objects", Value: strconv.FormatInt(total, 10), Note: "In " + in}

	var resp struct {
		Nodes []node `json:"nodes"`
	}
	if err := c.ep.do(ctx, http.MethodGet, "/v1/nodes?output=verbose", nil, &resp); err != nil {
		if ctx.Err() != nil {
			return h, ctx.Err()
		}
		why := "The nodes could not be read: " + err.Error()
		h.Figures = []driver.HealthFigure{objects}
		for _, ch := range []struct{ id, name, about string }{
			{"nodes", "Nodes", aboutNodes}, {"read-only-shards", "Read-only shards", aboutReadOnly},
			{"indexing", "Indexing queue", aboutIndexing}, {"replication", "Replication", aboutReplication},
			{"compression", "Vector compression", aboutCompression},
		} {
			h.Checks = append(h.Checks, hk.Skipped(ch.id, ch.name, ch.about, why))
		}
		return h, nil
	}
	nodes := resp.Nodes
	var shards []shard
	for _, n := range nodes {
		shards = append(shards, n.Shards...)
	}

	nodeCheck, healthy := checkNodes(nodes)
	readOnly := checkReadOnly(shards)
	indexing, queued := checkIndexing(shards)
	h.Checks = append(h.Checks, nodeCheck, readOnly, indexing, checkReplication(nodes, classes), checkCompression(shards))

	version := ""
	if len(nodes) > 0 {
		version = "Weaviate " + nodes[0].Version
	}
	nodeNote := "All healthy"
	if healthy < len(nodes) {
		nodeNote = fmt.Sprintf("%d not healthy", len(nodes)-healthy)
	}
	if version != "" {
		nodeNote += " · " + version
	}
	shardNote := "All ready"
	if n := len(readOnly.Items); n > 0 {
		shardNote = fmt.Sprintf("%d read-only", n)
	} else if n := countStatus(shards, "INDEXING"); n > 0 {
		shardNote = fmt.Sprintf("%d indexing", n)
	}
	queueNote := "Nothing waiting"
	if queued > 0 {
		queueNote = "Objects to index"
	}
	h.Figures = []driver.HealthFigure{
		objects,
		{Label: "Nodes", Value: fmt.Sprintf("%d of %d healthy", healthy, len(nodes)), Note: nodeNote},
		{Label: "Shards", Value: strconv.Itoa(len(shards)), Note: shardNote},
		{Label: "Indexing queue", Value: strconv.FormatInt(queued, 10), Note: queueNote},
	}
	return h, nil
}

// checkNodes fails when a node is not healthy.
func checkNodes(nodes []node) (driver.HealthCheck, int) {
	ch := hk.Check("nodes", "Nodes", aboutNodes)
	healthy := 0
	for _, n := range nodes {
		if n.Status == "HEALTHY" {
			healthy++
			continue
		}
		ch.Items = append(ch.Items, driver.HealthItem{Name: n.Name, Detail: strings.ToLower(n.Status), Bytes: -1})
	}
	switch {
	case len(ch.Items) > 0:
		ch.Status = driver.HealthFail
		ch.Detail = fmt.Sprintf("%d of %s %s not healthy", len(ch.Items), plural(len(nodes), "node"), isAre(len(ch.Items)))
	case len(nodes) == 1:
		ch.Detail = "The node is healthy"
	default:
		ch.Detail = fmt.Sprintf("All %d nodes are healthy", len(nodes))
	}
	return ch, healthy
}

// checkReadOnly fails on read-only shards, offering the lines that set
// them ready again.
func checkReadOnly(shards []shard) driver.HealthCheck {
	ch := hk.Check("read-only-shards", "Read-only shards", aboutReadOnly)
	var lines []string
	for _, s := range shards {
		if s.VectorIndexingStatus != "READONLY" {
			continue
		}
		ch.Items = append(ch.Items, driver.HealthItem{Schema: Collections, Name: s.Class, Detail: "shard " + s.Name + " is read-only", Bytes: -1})
		lines = append(lines, "PUT /v1/schema/"+url.PathEscape(s.Class)+"/shards/"+url.PathEscape(s.Name)+` {"status": "READY"}`)
	}
	if len(ch.Items) == 0 {
		ch.Detail = "Every shard takes writes"
		return ch
	}
	ch.Status = driver.HealthFail
	if len(ch.Items) == 1 {
		ch.Detail = "1 shard is read-only and refuses writes; free disk space, then set it ready"
	} else {
		ch.Detail = fmt.Sprintf("%d shards are read-only and refuse writes; free disk space, then set them ready", len(ch.Items))
	}
	ch.Action, ch.ActionLabel, ch.SQL = driver.HealthActionSQL, "Set ready", strings.Join(lines, "\n")
	return ch
}

// checkIndexing warns when many objects wait to be indexed.
func checkIndexing(shards []shard) (driver.HealthCheck, int64) {
	ch := hk.Check("indexing", "Indexing queue", aboutIndexing)
	var queued int64
	var long []shard
	for _, s := range shards {
		queued += s.VectorQueueLength
		if s.VectorQueueLength >= queueWarn {
			long = append(long, s)
		}
	}
	sort.SliceStable(long, func(i, j int) bool { return long[i].VectorQueueLength > long[j].VectorQueueLength })
	for _, s := range long {
		ch.Items = append(ch.Items, driver.HealthItem{Schema: Collections, Name: s.Class,
			Detail: fmt.Sprintf("shard %s has %d objects waiting", s.Name, s.VectorQueueLength), Bytes: -1})
	}
	switch {
	case len(long) > 0:
		ch.Status = driver.HealthWarning
		ch.Detail = fmt.Sprintf("%d objects wait to be indexed, %s at least %d", queued, plural(len(long), "shard"), queueWarn)
		ch.Action, ch.ActionLabel = driver.HealthActionTables, "Open"
	case queued > 0:
		ch.Detail = fmt.Sprintf("%d objects wait to be indexed, as they do while importing", queued)
	default:
		ch.Detail = "No object waits to be indexed"
	}
	return ch, queued
}

// checkReplication warns about collections a cluster keeps on one node.
func checkReplication(nodes []node, classes map[string]class) driver.HealthCheck {
	ch := hk.Check("replication", "Replication", aboutReplication)
	if len(nodes) < 2 {
		ch.Status, ch.Detail = driver.HealthSkipped, "Weaviate runs on one node, so there is nowhere to keep copies"
		return ch
	}
	names := make([]string, 0, len(classes))
	for n := range classes {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if classes[n].ReplicationConfig.Factor < 2 {
			ch.Items = append(ch.Items, driver.HealthItem{Schema: Collections, Name: n, Detail: "kept on one node", Bytes: -1})
		}
	}
	if len(ch.Items) == 0 {
		ch.Detail = fmt.Sprintf("Every collection is kept on at least two of the %d nodes", len(nodes))
		return ch
	}
	ch.Status = driver.HealthWarning
	ch.Detail = fmt.Sprintf("%s %s kept on one node of %d", plural(len(ch.Items), "collection"), isAre(len(ch.Items)), len(nodes))
	ch.Action, ch.ActionLabel = driver.HealthActionTables, "Open"
	return ch
}

// checkCompression warns about large collections with vectors whole in
// memory.
func checkCompression(shards []shard) driver.HealthCheck {
	ch := hk.Check("compression", "Vector compression", aboutCompression)
	whole := map[string]int64{}
	for _, s := range shards {
		if !s.Compressed {
			whole[s.Class] += s.ObjectCount
		}
	}
	var names []string
	for n, count := range whole {
		if count >= compressWarn {
			names = append(names, n)
		}
	}
	sort.Slice(names, func(i, j int) bool { return whole[names[i]] > whole[names[j]] })
	for _, n := range names {
		ch.Items = append(ch.Items, driver.HealthItem{Schema: Collections, Name: n,
			Detail: fmt.Sprintf("%d objects with uncompressed vectors", whole[n]), Bytes: -1})
	}
	if len(ch.Items) == 0 {
		ch.Detail = fmt.Sprintf("No collection holds %d or more objects with uncompressed vectors", compressWarn)
		return ch
	}
	ch.Status = driver.HealthWarning
	ch.Detail = fmt.Sprintf("%s %s large enough that compressing %s vectors would save much memory",
		plural(len(ch.Items), "collection"), isAre(len(ch.Items)), itsTheir(len(ch.Items)))
	ch.Action, ch.ActionLabel = driver.HealthActionTables, "Open"
	return ch
}

func countStatus(shards []shard, status string) int {
	n := 0
	for _, s := range shards {
		if s.VectorIndexingStatus == status {
			n++
		}
	}
	return n
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.Itoa(n) + " " + word + "s"
}

func isAre(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}

func itsTheir(n int) string {
	if n == 1 {
		return "its"
	}
	return "their"
}
