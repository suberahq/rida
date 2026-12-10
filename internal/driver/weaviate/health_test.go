package weaviate

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/policy"
)

func checkOf(h driver.Health, id string) driver.HealthCheck {
	for _, c := range h.Checks {
		if c.ID == id {
			return c
		}
	}
	return driver.HealthCheck{}
}

func TestHealth(t *testing.T) {
	c := open(t)
	ctx := context.Background()
	h, err := c.Health(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Figures) != 4 || h.Figures[0].Label != "Objects" || h.Figures[1].Value != "1 of 1 healthy" {
		t.Errorf("figures %+v", h.Figures)
	}
	if len(h.Largest) == 0 || h.Largest[0].Name != "Article" || h.Largest[0].Count < 300 || h.LargestUnit != "objects" {
		t.Errorf("largest %+v", h.Largest)
	}
	// Shards already read-only, as on a full disk, are left to the person
	// who runs the server; the check is tried on a shard of its own.
	for id, want := range map[string]driver.HealthStatus{"nodes": driver.HealthPass,
		"indexing": driver.HealthPass, "replication": driver.HealthSkipped, "compression": driver.HealthPass} {
		if got := checkOf(h, id); got.Status != want || got.Detail == "" || strings.HasSuffix(got.Detail, ".") {
			t.Errorf("%s: %s %q", id, got.Status, got.Detail)
		}
	}

	// A shard set read-only fails the check, whose lines set it ready.
	editCollection(t, c)
	var shards []struct {
		Name string `json:"name"`
	}
	if err := c.ep.do(ctx, http.MethodGet, "/v1/schema/RidaEdit/shards", nil, &shards); err != nil || len(shards) == 0 {
		t.Fatal(shards, err)
	}
	run(t, c, "PUT /v1/schema/RidaEdit/shards/"+shards[0].Name+` {"status": "READONLY"}`)
	h, err = c.Health(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ro := checkOf(h, "read-only-shards")
	if ro.Status != driver.HealthFail || !hasItem(ro, "RidaEdit") || ro.Action != driver.HealthActionSQL {
		t.Fatalf("read-only %+v", ro)
	}
	if !strings.Contains(h.Figures[2].Note, "read-only") {
		t.Errorf("shards figure %+v", h.Figures[2])
	}
	for _, st := range policy.ClassifyIn(policy.GraphQL, ro.SQL) {
		if st.Kind != policy.KindSchema {
			t.Errorf("%q reads as %s", st.Text, st.Kind)
		}
		if strings.Contains(st.Text, "/RidaEdit/") {
			run(t, c, st.Text)
		}
	}
	h, _ = c.Health(ctx)
	if ro := checkOf(h, "read-only-shards"); hasItem(ro, "RidaEdit") {
		t.Errorf("after setting ready: %+v", ro)
	}
}

func hasItem(ch driver.HealthCheck, name string) bool {
	for _, it := range ch.Items {
		if it.Name == name {
			return true
		}
	}
	return false
}

func TestHealthChecks(t *testing.T) {
	nodes := []node{{Name: "a", Status: "HEALTHY"}, {Name: "b", Status: "UNAVAILABLE"}}
	ch, healthy := checkNodes(nodes)
	if ch.Status != driver.HealthFail || healthy != 1 || ch.Detail != "1 of 2 nodes is not healthy" || ch.Items[0].Detail != "unavailable" {
		t.Errorf("nodes %+v", ch)
	}
	classes := map[string]class{"A": {}, "B": {}}
	b := classes["B"]
	b.ReplicationConfig.Factor = 3
	classes["B"] = b
	if ch := checkReplication(nodes, classes); ch.Status != driver.HealthWarning || len(ch.Items) != 1 || ch.Items[0].Name != "A" {
		t.Errorf("replication %+v", ch)
	}
	shards := []shard{{Class: "A", Name: "s1", ObjectCount: 700_000}, {Class: "A", Name: "s2", ObjectCount: 400_000, VectorQueueLength: 150_000},
		{Class: "B", Name: "s3", ObjectCount: 5_000_000, Compressed: true, VectorQueueLength: 10}}
	if ch := checkCompression(shards); ch.Status != driver.HealthWarning || len(ch.Items) != 1 || ch.Items[0].Name != "A" {
		t.Errorf("compression %+v", ch)
	}
	ch, queued := checkIndexing(shards)
	if ch.Status != driver.HealthWarning || queued != 150_010 || len(ch.Items) != 1 {
		t.Errorf("indexing %+v", ch)
	}
	if ch, _ := checkIndexing(shards[2:]); ch.Status != driver.HealthPass || !strings.Contains(ch.Detail, "importing") {
		t.Errorf("small queue %+v", ch)
	}
	ro := checkReadOnly([]shard{{Class: "A", Name: "s1", VectorIndexingStatus: "READONLY"}, {Class: "B", Name: "s2", VectorIndexingStatus: "READY"}})
	if ro.Status != driver.HealthFail || ro.Detail != "1 shard is read-only and refuses writes; free disk space, then set it ready" ||
		ro.SQL != `PUT /v1/schema/A/shards/s1 {"status": "READY"}` {
		t.Errorf("read-only %+v", ro)
	}
}
