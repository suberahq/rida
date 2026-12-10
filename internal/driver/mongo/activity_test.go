package mongo

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/suberahq/rida/internal/driver"
)

// otherClient connects as another program would, named app.
func otherClient(t *testing.T, app string) *mongo.Client {
	t.Helper()
	cfg := config()
	cl, err := mongo.Connect(options.Client().SetHosts([]string{net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))}).SetDirect(true).
		SetAppName(app).SetMaxPoolSize(1).SetAuth(options.Credential{Username: cfg.User, Password: cfg.Password, AuthSource: cfg.Database}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cl.Disconnect(context.Background()) })
	return cl
}

// slowFind runs a find that sleeps on each document, until stopped.
func slowFind(cl *mongo.Client) chan error {
	done := make(chan error, 1)
	go func() {
		cur, err := cl.Database("rida").Collection("orders").Find(context.Background(), bson.D{{Key: "$where", Value: "sleep(3000) || false"}})
		if err == nil {
			err = cur.All(context.Background(), &[]bson.M{})
		}
		done <- err
	}()
	return done
}

func waitFor(t *testing.T, c *mgConn, app string) driver.ServerSession {
	t.Helper()
	for range 100 {
		a, err := c.Activity(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range a.Sessions {
			if s.Application == app && s.State == "active" && strings.Contains(s.Query, "$where") {
				return s
			}
			if strings.HasPrefix(s.Application, "Rida ") && s.Application == c.app {
				t.Fatalf("Rida's own operation is listed: %+v", s)
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("no running find from %s", app)
	return driver.ServerSession{}
}

func TestActivity(t *testing.T) {
	c := connect(t)
	ctx := context.Background()

	stopped := otherClient(t, "rida-test-cancel")
	done := slowFind(stopped)
	s := waitFor(t, c, "rida-test-cancel")
	if s.User != "rida" || s.Database != "rida" || !strings.Contains(s.Query, `"find":"orders"`) || strings.Contains(s.Query, "lsid") {
		t.Errorf("session %+v", s)
	}
	if err := c.CancelStatement(ctx, s.PID); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Errorf("find ended with %v", err)
	}
	// The connection stays, idle, with nothing to stop.
	if err := c.CancelStatement(ctx, s.PID); !errors.Is(err, errNotRunning) {
		t.Errorf("cancel idle: %v", err)
	}

	ended := otherClient(t, "rida-test-end")
	done = slowFind(ended)
	s = waitFor(t, c, "rida-test-end")
	if err := c.EndSession(ctx, s.PID); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Error("find outlived its session")
	}
	if err := c.CancelStatement(ctx, 1<<29); !errors.Is(err, driver.ErrSessionGone) {
		t.Errorf("cancel gone: %v", err)
	}
}

func TestHealth(t *testing.T) {
	c := connect(t)
	h, err := c.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if h.Engine != "MongoDB" || h.DatabaseBytes <= 0 || h.MaxConnections <= 0 || h.StatsSinceMs <= 0 || len(h.Largest) == 0 ||
		h.LargestLabel != "Largest collections" {
		t.Errorf("figures %+v", h)
	}
	got := map[string]driver.HealthCheck{}
	for _, ch := range h.Checks {
		got[ch.ID] = ch
		if ch.Detail == "" {
			t.Errorf("%s says nothing", ch.ID)
		}
	}
	for _, id := range []string{"slow-queries", "idle-transactions", "unused-indexes", "collection-scans", "replication", "cache-dirty", "connections"} {
		if _, ok := got[id]; !ok {
			t.Errorf("no %s check", id)
		}
	}
	if r := got["replication"]; r.Status != driver.HealthSkipped || r.Detail != "The server is not in a replica set" {
		t.Errorf("replication %+v", r)
	}
	for _, id := range []string{"slow-queries", "unused-indexes", "collection-scans", "cache-dirty"} {
		if got[id].Status == driver.HealthSkipped && id != "unused-indexes" {
			t.Errorf("%s skipped: %s", id, got[id].Detail)
		}
	}
	if u := got["unused-indexes"]; strings.Contains(u.SQL, "-- ") {
		t.Errorf("script has SQL comments: %s", u.SQL)
	}
}

func TestUnusedIndexScript(t *testing.T) {
	c := &mgConn{dbName: "rida"}
	colls := []collStat{{name: "orders", indexSizes: map[string]int64{"_id_": 4 << 20, "status_1": 8 << 20, "email_1": 8 << 20},
		unique: map[string]bool{"email_1": true}, usedSince: map[string]time.Time{}, usedOps: map[string]int64{"_id_": 0, "status_1": 0, "email_1": 0}}}
	ch := c.unusedIndexes(colls, (30 * 24 * time.Hour).Milliseconds())
	if ch.Status != driver.HealthWarning || len(ch.Items) != 1 || ch.Items[0].Name != "status_1" {
		t.Fatalf("check %+v", ch)
	}
	if !strings.Contains(ch.SQL, `db.getCollection("orders").dropIndex("status_1") // 8.0 MB`) || strings.Contains(ch.SQL, "--") {
		t.Errorf("script:\n%s", ch.SQL)
	}
	if _, err := parse(strings.Split(strings.TrimSpace(ch.SQL), "\n")[len(strings.Split(strings.TrimSpace(ch.SQL), "\n"))-1]); err != nil {
		t.Errorf("the shell does not read the script: %v", err)
	}
}
