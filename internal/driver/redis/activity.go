package redis

import (
	"context"
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/suberahq/rida/internal/driver"
)

// client is one line of CLIENT LIST, by field.
type client map[string]string

func (cl client) num(k string) int64 { n, _ := strconv.ParseInt(cl[k], 10, 64); return n }

// clients reads CLIENT LIST. It shows each client's last command by name
// only, never its arguments.
func (c *rdConn) clients(ctx context.Context) ([]client, error) {
	text, err := c.client.ClientList(ctx).Result()
	if err != nil {
		return nil, err
	}
	var out []client
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		cl := client{}
		for _, f := range strings.Fields(line) {
			if k, v, ok := strings.Cut(f, "="); ok {
				cl[k] = v
			}
		}
		if cl["id"] != "" {
			out = append(out, cl)
		}
	}
	return out, nil
}

// commandName is CLIENT LIST's cmd as written: "client|list" is CLIENT LIST.
func commandName(cmd string) string {
	if cmd == "" || cmd == "NULL" {
		return ""
	}
	return strings.ToUpper(strings.ReplaceAll(cmd, "|", " "))
}

func (c *rdConn) Activity(ctx context.Context) (driver.Activity, error) {
	out := driver.Activity{Sessions: []driver.ServerSession{}}
	own, err := c.client.ClientID(ctx).Result()
	if err != nil {
		return out, err
	}
	list, err := c.clients(ctx)
	if err != nil {
		return out, err
	}
	for _, cl := range list {
		id := cl.num("id")
		if id == own {
			continue
		}
		flags := cl["flags"]
		s := driver.ServerSession{
			PID: int32(min(id, math.MaxInt32)), User: cl["user"], Application: cl["name"], Client: cl["addr"],
			Database: "db" + cl["db"], Query: commandName(cl["cmd"]), StateMs: cl.num("idle") * 1000,
			QueryMs: -1, XactMs: -1, ClientSession: true, Kind: "client", BlockedBy: []int32{}, Locks: []driver.SessionLock{},
		}
		if s.Application == "" && cl["lib-name"] != "" {
			s.Application = cl["lib-name"]
		}
		switch {
		case strings.ContainsAny(flags, "SM"):
			s.Kind, s.ClientSession = "replication", false
		case cl.num("sub")+cl.num("psub")+cl.num("ssub") > 0 || strings.Contains(flags, "P"):
			s.Kind = "subscriber"
		}
		switch {
		case strings.Contains(flags, "b"):
			// Waiting on a list, stream or key, as BLPOP and XREAD do.
			s.State, s.WaitEvent, s.QueryMs = "blocked", "waiting for data", s.StateMs
		case cl.num("multi") >= 0:
			// Inside MULTI: the queued commands run at EXEC.
			s.State, s.XactMs = "idle in transaction", s.StateMs
		case s.Kind == "subscriber":
			s.State = "subscribed"
		case cl.num("idle") == 0:
			s.State, s.QueryMs = "active", 0
		default:
			s.State = "idle"
		}
		out.Sessions = append(out.Sessions, s)
	}
	sort.SliceStable(out.Sessions, func(i, j int) bool { return out.Sessions[i].PID < out.Sessions[j].PID })
	return out, nil
}

// errNotBlocked is CancelStatement's answer for a client not waiting:
// Redis runs one command at a time, so only a waiting one can be stopped.
var errNotBlocked = errors.New("Redis stops only a command that waits, such as BLPOP or XREAD; this client is not waiting")

// CancelStatement ends a blocked command with an error; the client stays.
func (c *rdConn) CancelStatement(ctx context.Context, pid int32) error {
	n, err := c.client.ClientUnblockWithError(ctx, int64(pid)).Result()
	if err != nil {
		return err
	}
	if n == 0 {
		if !c.exists(ctx, pid) {
			return driver.ErrSessionGone
		}
		return errNotBlocked
	}
	return nil
}

// EndSession closes a client's connection; commands it queued after
// MULTI are dropped.
func (c *rdConn) EndSession(ctx context.Context, pid int32) error {
	n, err := c.client.ClientKillByFilter(ctx, "ID", strconv.Itoa(int(pid))).Result()
	if err != nil {
		if strings.Contains(err.Error(), "No such client") {
			return driver.ErrSessionGone
		}
		return err
	}
	if n == 0 {
		return driver.ErrSessionGone
	}
	return nil
}

func (c *rdConn) exists(ctx context.Context, pid int32) bool {
	list, err := c.clients(ctx)
	if err != nil {
		return true
	}
	for _, cl := range list {
		if cl.num("id") == int64(pid) {
			return true
		}
	}
	return false
}

var _ driver.ActivityConn = (*rdConn)(nil)
