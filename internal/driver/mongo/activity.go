package mongo

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/suberahq/rida/internal/driver"
)

func newAppID() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// sessionBase numbers idle sessions above any connection ID in use.
const sessionBase = 1 << 30

// maxCommand bounds a command shown in Activity.
const maxCommand = 4000

// op is one entry of $currentOp.
type op struct {
	Type         string `bson:"type"`
	Desc         string `bson:"desc"`
	ConnectionID int64  `bson:"connectionId"`
	Client       string `bson:"client"`
	AppName      string `bson:"appName"`
	Active       bool   `bson:"active"`
	OpID         any    `bson:"opid"`
	Op           string `bson:"op"`
	NS           string `bson:"ns"`
	Micros       int64  `bson:"microsecs_running"`
	WaitingLock  bool   `bson:"waitingForLock"`
	Users        []struct {
		User string `bson:"user"`
		DB   string `bson:"db"`
	} `bson:"effectiveUsers"`
	LSID *struct {
		ID bson.Binary `bson:"id"`
	} `bson:"lsid"`
	Command     bson.Raw `bson:"command"`
	Transaction *struct {
		TimeOpenMicros     int64 `bson:"timeOpenMicros"`
		TimeInactiveMicros int64 `bson:"timeInactiveMicros"`
	} `bson:"transaction"`
}

func (o op) lsid() string {
	if o.LSID == nil {
		return ""
	}
	return hex.EncodeToString(o.LSID.ID.Data)
}

// ops reads $currentOp: every user's when the login may, its own
// otherwise.
func (c *mgConn) ops(ctx context.Context) ([]op, bool, error) {
	run := func(all bool) ([]op, error) {
		cur, err := c.client.Database("admin").Aggregate(ctx, bson.A{bson.D{{Key: "$currentOp", Value: bson.D{
			{Key: "allUsers", Value: all}, {Key: "idleConnections", Value: true}, {Key: "idleSessions", Value: true}}}}})
		if err != nil {
			return nil, err
		}
		var out []op
		err = cur.All(ctx, &out)
		return out, err
	}
	out, err := run(true)
	if err != nil && strings.Contains(err.Error(), "Unauthorized") {
		out, err = run(false)
		return out, false, err
	}
	return out, true, err
}

// commandText is an operation's command as JSON, without the driver's
// bookkeeping.
func commandText(raw bson.Raw) string {
	if len(raw) == 0 {
		return ""
	}
	var d bson.D
	if bson.Unmarshal(raw, &d) != nil {
		return ""
	}
	keep := d[:0]
	for _, e := range d {
		switch e.Key {
		case "lsid", "$clusterTime", "$db", "$readPreference", "txnNumber", "autocommit", "startTransaction":
			continue
		}
		keep = append(keep, e)
	}
	b, err := bson.MarshalExtJSON(keep, false, false)
	if err != nil {
		return ""
	}
	s := string(b)
	if len(s) > maxCommand {
		s = s[:maxCommand] + "…"
	}
	return s
}

func (c *mgConn) Activity(ctx context.Context) (driver.Activity, error) {
	out := driver.Activity{Sessions: []driver.ServerSession{}}
	ops, _, err := c.ops(ctx)
	if err != nil {
		return out, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, o := range ops {
		if o.AppName == c.app {
			continue
		}
		s := driver.ServerSession{Application: o.AppName, Client: o.Client, Kind: "client", ClientSession: true,
			QueryMs: -1, StateMs: -1, XactMs: -1, BlockedBy: []int32{}, Locks: []driver.SessionLock{}, WaitingLock: o.WaitingLock}
		if len(o.Users) > 0 {
			s.User = o.Users[0].User
		}
		if db, _, ok := strings.Cut(o.NS, "."); ok {
			s.Database = db
		}
		switch {
		case o.ConnectionID > 0:
			s.PID = int32(o.ConnectionID)
		case o.Type == "idleSession" && o.lsid() != "":
			id := o.lsid()
			n, ok := c.sessionNumbers[id]
			if !ok {
				c.lastNumber++
				n = sessionBase + c.lastNumber
				c.sessionNumbers[id] = n
			}
			s.PID, s.Kind = n, "session"
		default:
			// The server's own workers, which cannot be stopped.
			continue
		}
		if o.Active {
			s.State, s.QueryMs, s.StateMs = "active", o.Micros/1000, o.Micros/1000
			s.Query = commandText(o.Command)
			if s.WaitingLock {
				s.WaitEvent = "waiting for a lock"
			}
		} else {
			s.State = "idle"
		}
		if t := o.Transaction; t != nil {
			s.XactMs = t.TimeOpenMicros / 1000
			if !o.Active {
				s.State, s.StateMs = "idle in transaction", t.TimeInactiveMicros/1000
			}
		}
		out.Sessions = append(out.Sessions, s)
	}
	sort.SliceStable(out.Sessions, func(i, j int) bool { return out.Sessions[i].PID < out.Sessions[j].PID })
	return out, nil
}

// opOf is the operation of a session Activity listed.
func (c *mgConn) opOf(ctx context.Context, pid int32) (op, error) {
	ops, _, err := c.ops(ctx)
	if err != nil {
		return op{}, err
	}
	c.mu.Lock()
	lsid := ""
	for id, n := range c.sessionNumbers {
		if n == pid {
			lsid = id
		}
	}
	c.mu.Unlock()
	var best *op
	for i, o := range ops {
		if (pid < sessionBase && o.ConnectionID == int64(pid)) || (lsid != "" && o.lsid() == lsid) {
			if best == nil || o.Active {
				best = &ops[i]
			}
		}
	}
	if best == nil {
		return op{}, driver.ErrSessionGone
	}
	return *best, nil
}

var errNotRunning = errors.New("this client is not running anything to stop")

// CancelStatement stops a client's running operation with killOp.
func (c *mgConn) CancelStatement(ctx context.Context, pid int32) error {
	o, err := c.opOf(ctx, pid)
	if err != nil {
		return err
	}
	if !o.Active || o.OpID == nil {
		return errNotRunning
	}
	return c.client.Database("admin").RunCommand(ctx, bson.D{{Key: "killOp", Value: 1}, {Key: "op", Value: o.OpID}}).Err()
}

// EndSession ends a client's session with killSessions, which stops its
// operations and aborts its transaction. MongoDB cannot close another
// client's connection, so a client without a session cannot be ended.
func (c *mgConn) EndSession(ctx context.Context, pid int32) error {
	o, err := c.opOf(ctx, pid)
	if err != nil {
		return err
	}
	if o.LSID == nil {
		return fmt.Errorf("MongoDB ends sessions, not connections, and this client has no session open")
	}
	err = c.client.Database("admin").RunCommand(ctx, bson.D{{Key: "killSessions", Value: bson.A{bson.D{{Key: "id", Value: o.LSID.ID}}}}}).Err()
	if err == nil && pid >= sessionBase {
		c.mu.Lock()
		delete(c.sessionNumbers, o.lsid())
		c.mu.Unlock()
	}
	return err
}

var _ driver.ActivityConn = (*mgConn)(nil)
