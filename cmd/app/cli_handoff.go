package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/mcp"
	"github.com/suberahq/rida/internal/policy"
	"github.com/suberahq/rida/internal/store"
)

// cliAgent is who a request from Rida's command line is from. It is the
// user's own: its session follows the connection's policy, as in the app.
var cliAgent = store.Agent{ID: "cli", Name: "Command line"}

// requester is the agent a request is from.
func (s *AgentService) requester(id string) (store.Agent, error) {
	if id == cliAgent.ID {
		return cliAgent, nil
	}
	return s.agents.Get(id)
}

// CLIRequest is what the command line hands to the app: a write or schema
// change that needs approval, with no one at the terminal to give it.
type CLIRequest struct {
	// ConnectionID is the saved connection's.
	ConnectionID string `json:"connectionId"`
	SQL          string `json:"sql"`
	Reason       string `json:"reason"`
}

// CLIReply answers a CLIRequest: the request waiting in Approvals, or why
// there is none.
type CLIReply struct {
	ID    string `json:"id,omitempty"`
	Text  string `json:"text,omitempty"`
	Error string `json:"error,omitempty"`
}

// cliHandoffTimeout bounds a handoff: the dry run and the reply.
const cliHandoffTimeout = 2 * time.Minute

// serveCLI takes one request from the command line and puts it in
// Approvals.
func (s *AgentService) serveCLI(br *bufio.Reader, c net.Conn) {
	reply := func(r CLIReply) {
		b, _ := json.Marshal(r)
		_, _ = c.Write(append(b, '\n'))
	}
	if err := mcp.WriteReply(c, mcp.HelloReply{OK: true}); err != nil {
		return
	}
	_ = c.SetDeadline(time.Now().Add(cliHandoffTimeout))
	line, err := br.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return
	}
	var req CLIRequest
	if err := json.Unmarshal(line, &req); err != nil {
		reply(CLIReply{Error: "Rida could not read the request."})
		return
	}
	conn, err := s.conns.Get(req.ConnectionID)
	if err != nil {
		reply(CLIReply{Error: "Rida has no such saved connection."})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), cliHandoffTimeout)
	defer cancel()
	var sid string
	open := func() (string, store.Connection, error) {
		id, err := s.openSession(ctx, cliAgent, conn)
		sid = id
		return id, conn, err
	}
	defer func() {
		if sid != "" {
			_ = s.mgr.Disconnect(context.Background(), sid)
		}
	}()
	t := &agentTools{svc: s, agent: cliAgent.ID}
	propose := t.proposeWriteID
	if st := core.ClassifyFor(conn.Driver, req.SQL); len(st) == 1 && (st[0].Kind == policy.KindSchema || st[0].Kind == policy.KindMaintenance) {
		propose = t.proposeSchemaID
	}
	text, id, err := propose(ctx, cliAgent, req.SQL, req.Reason, open)
	if err != nil {
		reply(CLIReply{Error: err.Error()})
		return
	}
	s.log.Info("command line request", "request", id)
	reply(CLIReply{ID: id, Text: text})
}

// handOff gives a request to the running app, over its socket. It returns
// the request's ID in Approvals.
func handOff(socket string, req CLIRequest) (string, error) {
	conn, err := net.DialTimeout("unix", socket, 2*time.Second)
	if err != nil {
		return "", errNotRunning
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(cliHandoffTimeout + 10*time.Second))
	br := bufio.NewReader(conn)
	b, _ := json.Marshal(mcp.Hello{CLI: true})
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return "", err
	}
	line, err := br.ReadBytes('\n')
	if err != nil {
		return "", err
	}
	var hr mcp.HelloReply
	if err := json.Unmarshal(line, &hr); err != nil || !hr.OK {
		if hr.Error != "" {
			return "", errors.New(hr.Error)
		}
		return "", errors.New("Rida refused the request")
	}
	b, _ = json.Marshal(req)
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return "", err
	}
	line, err = br.ReadBytes('\n')
	if err != nil {
		return "", fmt.Errorf("Rida did not answer: %w", err)
	}
	var r CLIReply
	if err := json.Unmarshal(line, &r); err != nil {
		return "", errors.New("Rida's answer could not be read")
	}
	if r.Error != "" {
		return "", errors.New(r.Error)
	}
	return r.ID, nil
}

// errNotRunning is a handoff with no app to take it.
var errNotRunning = errors.New("Rida is not running on this computer, so no review was opened")
