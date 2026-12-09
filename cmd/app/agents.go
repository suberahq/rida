package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/mcp"
	"github.com/suberahq/rida/internal/policy"
	"github.com/suberahq/rida/internal/store"
)

// Events about agents.
const (
	// EventAgents says agents or their requests changed; it carries how
	// many requests wait for approval.
	EventAgents = "agents:changed"
	// EventAgentRequest carries a new request for approval.
	EventAgentRequest = "agents:request"
	// EventAgentOpen asks the window to show a request: its notification
	// was clicked.
	EventAgentOpen = "agents:open"
)

// requestTTL is how long a request waits for approval; then it expires
// and nothing runs.
const requestTTL = 30 * time.Minute

// helloTimeout bounds how long a bridge takes to say which agent it is.
const helloTimeout = 5 * time.Second

// Request kinds and states.
const (
	RequestWrite  = "write"
	RequestSchema = "schema"

	RequestWaiting  = "waiting"
	RequestApproved = "approved"
	RequestRejected = "rejected"
	RequestExpired  = "expired"
	RequestFailed   = "failed"
)

// diffRowsShown is how many changed rows a request shows.
const diffRowsShown = 1000

// maxSocketPath is the longest socket path every system takes (macOS
// allows 104 bytes).
const maxSocketPath = 100

// MCPSocket is the socket agents' bridges connect to: in dir, or, when
// that path is too long for a socket, in the user's own temporary folder
// under a name made from dir.
func MCPSocket(dir string) string {
	p := filepath.Join(dir, "mcp.sock")
	if len(p) <= maxSocketPath {
		return p
	}
	sum := sha256.Sum256([]byte(dir))
	return filepath.Join(os.TempDir(), "rida-"+hex.EncodeToString(sum[:6])+".sock")
}

// AgentService serves Rida's tools to agents over MCP, on a socket only
// the user can open, and keeps the writes they propose until the user
// approves or rejects them.
type AgentService struct {
	agents   *store.Agents
	activity *store.AgentActivity
	// approvals keeps decided requests, per connection; nil keeps none.
	approvals *store.Approvals
	conns     *store.Connections
	secrets   store.Secrets
	mgr       *core.Manager
	history   *historyRecorder
	policies  *PolicyService
	ai        *AIService
	saved     *store.SavedQueries
	// boards keeps the boards agents make; nil makes none.
	boards  *store.Boards
	notes   *store.NotesStore
	undoDir string
	log     *slog.Logger
	// emit sends an event to the window; nil sends none.
	emit func(name string, data any)
	// notify tells the system about a new request, when the window may
	// not show it; nil tells nothing.
	notify func(WriteRequest)
	// socket is where agents connect; command is how they start the
	// bridge.
	socket  string
	command string
	masker  *masker
	now     func() time.Time

	mu        sync.Mutex
	listener  net.Listener
	listenErr string
	clients   map[*agentClient]bool
	sessions  map[sessionKey]string
	requests  []*agentRequest
	nextReqID int
	// countsTold is when the window was last told the counts changed;
	// countsPending is true while a later telling waits.
	countsTold    time.Time
	countsPending bool
}

type sessionKey struct{ agent, connection string }

type agentClient struct {
	agent  string
	conn   net.Conn
	cancel context.CancelFunc
}

// agentRequest is a write an agent proposed.
type agentRequest struct {
	view WriteRequest
	diff *core.RowDiff
	done chan struct{}
	// asked is closed when the user asks the agent a question, so a
	// request_status that waits returns with it.
	asked chan struct{}
}

// WriteRequest is a write or schema change an agent proposed, as the
// window shows it.
type WriteRequest struct {
	ID          string            `json:"id"`
	Kind        string            `json:"kind"`
	Agent       string            `json:"agent"`
	AgentName   string            `json:"agentName"`
	Connection  string            `json:"connection"`
	ConnID      string            `json:"connectionId"`
	Environment store.Environment `json:"environment"`
	SQL         string            `json:"sql"`
	Reason      string            `json:"reason"`
	Created     time.Time         `json:"created"`
	Expires     time.Time         `json:"expires"`
	Status      string            `json:"status"`
	// What the dry run did, and what the policy said.
	Gate core.Gate `json:"gate"`
	// Diff is the rows the dry run changed, the first diffRowsShown of
	// them; NoDiff says why there is none.
	Diff     *core.RowDiff `json:"diff"`
	DiffRows int           `json:"diffRows"`
	NoDiff   string        `json:"noDiff"`
	Where    bool          `json:"where"`
	Triggers []string      `json:"triggers"`
	// Outcome says what happened once decided; UndoFile is the undo
	// script kept for a write that ran.
	Outcome  string    `json:"outcome"`
	UndoFile string    `json:"undoFile"`
	Decided  time.Time `json:"decided"`
	// Question is what the user asked the agent about the request, and
	// Answer its reply.
	Question string `json:"question"`
	Answer   string `json:"answer"`
	// Entry is the history entry of the write it ran, once approved.
	Entry string `json:"entry"`
	// Kept is true for a request read back from the approvals kept on
	// disk, from before Rida restarted: it has no diff or checks.
	Kept bool `json:"kept"`
}

// AgentView is an agent as the Agents page shows it.
type AgentView struct {
	store.Agent
	Today      store.AgentCounts `json:"today"`
	LastActive time.Time         `json:"lastActive"`
	Connected  bool              `json:"connected"`
	Expired    bool              `json:"expired"`
	// Config is the agent's MCP settings, to paste into it.
	Config string `json:"config"`
}

// AgentConn is a saved connection an agent may be given.
type AgentConn struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Environment store.Environment `json:"environment"`
	Policy      string            `json:"policy"`
}

// AgentsOverview is the Agents page.
type AgentsOverview struct {
	// Serving is true while agents can connect; Problem says why not.
	Serving     bool              `json:"serving"`
	Problem     string            `json:"problem"`
	Agents      []AgentView       `json:"agents"`
	Today       store.AgentCounts `json:"today"`
	Waiting     int               `json:"waiting"`
	Connections []AgentConn       `json:"connections"`
	Policies    []string          `json:"policies"`
}

func (s *AgentService) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *AgentService) send(name string, data any) {
	if s.emit != nil {
		s.emit(name, data)
	}
}

func (s *AgentService) changed() {
	s.send(EventAgents, s.waiting())
}

func (s *AgentService) waiting() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	n := 0
	for _, r := range s.requests {
		if r.view.Status == RequestWaiting {
			n++
		}
	}
	return n
}

// listen starts serving agents on the socket. When another Rida serves
// them already, it says so and serves nothing.
func (s *AgentService) listen() error {
	if s.socket == "" {
		return errors.New("no socket")
	}
	if c, err := net.DialTimeout("unix", s.socket, 300*time.Millisecond); err == nil {
		c.Close()
		s.mu.Lock()
		s.listenErr = "Another Rida window is serving agents."
		s.mu.Unlock()
		return errors.New(s.listenErr)
	}
	_ = os.Remove(s.socket)
	if err := os.MkdirAll(filepath.Dir(s.socket), 0o700); err != nil {
		return err
	}
	l, err := net.Listen("unix", s.socket)
	if err != nil {
		s.mu.Lock()
		s.listenErr = err.Error()
		s.mu.Unlock()
		return err
	}
	_ = os.Chmod(s.socket, 0o600)
	s.mu.Lock()
	s.listener, s.listenErr = l, ""
	s.mu.Unlock()
	go s.accept(l)
	return nil
}

func (s *AgentService) accept(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go s.serve(c)
	}
}

// ServiceShutdown stops serving agents and closes their sessions.
func (s *AgentService) ServiceShutdown() error {
	s.mu.Lock()
	l := s.listener
	s.listener = nil
	s.mu.Unlock()
	if l != nil {
		_ = l.Close()
		_ = os.Remove(s.socket)
	}
	s.disconnect(func(string) bool { return true })
	return nil
}

// serve speaks MCP with one bridge, once it says which agent it is.
func (s *AgentService) serve(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	_ = c.SetReadDeadline(time.Now().Add(helloTimeout))
	hello, err := mcp.ReadHello(br)
	_ = c.SetReadDeadline(time.Time{})
	if err != nil {
		_ = mcp.WriteReply(c, mcp.HelloReply{Error: err.Error()})
		return
	}
	if hello.CLI {
		s.serveCLI(br, c)
		return
	}
	a, err := s.agents.Authenticate(hello.Agent, hello.Token)
	if err != nil {
		msg := err.Error()
		if errors.Is(err, store.ErrNoAgent) {
			msg = fmt.Sprintf("Rida has no agent called %q. Add it on Rida's Agents page and copy its settings.", hello.Agent)
		}
		_ = mcp.WriteReply(c, mcp.HelloReply{Error: msg})
		return
	}
	if why := s.refusal(a); why != "" {
		_ = mcp.WriteReply(c, mcp.HelloReply{Error: why})
		return
	}
	if err := mcp.WriteReply(c, mcp.HelloReply{OK: true}); err != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	client := &agentClient{agent: a.ID, conn: c, cancel: cancel}
	s.mu.Lock()
	if s.clients == nil {
		s.clients = map[*agentClient]bool{}
	}
	s.clients[client] = true
	s.mu.Unlock()
	s.log.Info("agent connected", "agent", a.ID)
	s.changed()
	defer func() {
		cancel()
		s.mu.Lock()
		delete(s.clients, client)
		last := true
		for o := range s.clients {
			if o.agent == a.ID {
				last = false
			}
		}
		s.mu.Unlock()
		if last {
			s.closeSessions(func(k sessionKey) bool { return k.agent == a.ID })
		}
		s.log.Info("agent disconnected", "agent", a.ID)
		s.changed()
	}()
	srv := mcp.Server{Name: "rida", Version: version, Instructions: agentInstructions}
	if err := srv.Serve(ctx, br, c, &agentTools{svc: s, agent: a.ID}); err != nil {
		s.log.Error("agent connection", "agent", a.ID, "err", err)
	}
}

// refusal says why an agent may not use Rida now, or "".
func (s *AgentService) refusal(a store.Agent) string {
	switch {
	case a.Paused:
		return fmt.Sprintf("%s is paused in Rida; resume it on the Agents page.", a.Name)
	case a.Expired(s.clock()):
		return fmt.Sprintf("%s's access expired; rotate it on Rida's Agents page and paste its new settings.", a.Name)
	}
	return ""
}

// disconnect closes the bridges of agents that match.
func (s *AgentService) disconnect(match func(agent string) bool) {
	s.mu.Lock()
	var gone []*agentClient
	for c := range s.clients {
		if match(c.agent) {
			gone = append(gone, c)
		}
	}
	s.mu.Unlock()
	for _, c := range gone {
		c.cancel()
		_ = c.conn.Close()
	}
	s.closeSessions(func(k sessionKey) bool { return match(k.agent) })
}

func (s *AgentService) closeSessions(match func(sessionKey) bool) {
	s.mu.Lock()
	var ids []string
	for k, id := range s.sessions {
		if match(k) {
			ids = append(ids, id)
			delete(s.sessions, k)
		}
	}
	s.mu.Unlock()
	for _, id := range ids {
		s.policies.forgetAgent(id)
		_ = s.mgr.Disconnect(context.Background(), id)
	}
}

// openSession opens a session on a saved connection for an agent: its
// statements follow the policy's rule for AI, and history names the
// agent.
func (s *AgentService) openSession(ctx context.Context, a store.Agent, c store.Connection) (string, error) {
	password, err := s.secrets.Get(c.SecretKey())
	if err != nil && !errors.Is(err, store.ErrSecretNotFound) {
		return "", err
	}
	cfg, err := savedConnConfig(s.secrets, c, password)
	if err != nil {
		return "", err
	}
	info, err := s.mgr.Connect(ctx, c.Driver, cfg)
	if err != nil {
		return "", fmt.Errorf("connect to %s: %w", c.Name, err)
	}
	// The command line's requests are the user's: the connection's own
	// policy applies, as in the app.
	if a.ID != cliAgent.ID {
		s.mgr.SetAgent(info.ID)
		s.policies.setAgent(info.ID, a.Policy)
	}
	s.history.track(info.ID, c)
	return info.ID, nil
}

// session is the agent's session on a connection, opened when first
// needed.
func (s *AgentService) session(ctx context.Context, a store.Agent, c store.Connection) (string, error) {
	k := sessionKey{a.ID, c.ID}
	s.mu.Lock()
	id, ok := s.sessions[k]
	s.mu.Unlock()
	if ok {
		return id, nil
	}
	id, err := s.openSession(ctx, a, c)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	if s.sessions == nil {
		s.sessions = map[sessionKey]string{}
	}
	if other, ok := s.sessions[k]; ok {
		s.mu.Unlock()
		s.policies.forgetAgent(id)
		_ = s.mgr.Disconnect(context.Background(), id)
		return other, nil
	}
	s.sessions[k] = id
	s.mu.Unlock()
	return id, nil
}

// count adds to an agent's counts for today.
func (s *AgentService) count(agent string, f func(*store.AgentCounts)) {
	if s.activity == nil || agent == cliAgent.ID {
		return
	}
	if err := s.activity.Add(agent, s.clock(), f); err != nil {
		s.log.Error("count agent activity", "err", err)
	}
	// The Agents page follows the counts, told at most once a second.
	s.mu.Lock()
	soon := !s.countsTold.IsZero() && time.Since(s.countsTold) < time.Second
	if !soon {
		s.countsTold = time.Now()
	}
	pending := soon && !s.countsPending
	if pending {
		s.countsPending = true
	}
	s.mu.Unlock()
	switch {
	case !soon:
		s.changed()
	case pending:
		time.AfterFunc(time.Second, func() {
			s.mu.Lock()
			s.countsPending, s.countsTold = false, time.Now()
			s.mu.Unlock()
			s.changed()
		})
	}
}

// Overview is the Agents page: the agents, what they did today, and the
// connections and policies they may be given.
func (s *AgentService) Overview() (AgentsOverview, error) {
	out := AgentsOverview{Agents: []AgentView{}, Connections: []AgentConn{}, Policies: []string{}}
	s.mu.Lock()
	out.Serving, out.Problem = s.listener != nil, s.listenErr
	connected := map[string]bool{}
	for c := range s.clients {
		connected[c.agent] = true
	}
	s.mu.Unlock()
	out.Waiting = s.waiting()
	all, err := s.agents.List()
	if err != nil {
		return out, err
	}
	var day store.AgentDay
	if s.activity != nil {
		day = s.activity.Today(s.clock())
	}
	for _, a := range all {
		v := AgentView{Agent: a, Today: day.Counts[a.ID], LastActive: day.Last[a.ID], Connected: connected[a.ID], Expired: a.Expired(s.clock())}
		v.Config = s.config(a)
		out.Agents = append(out.Agents, v)
		t := v.Today
		out.Today.Reads += t.Reads
		out.Today.Proposed += t.Proposed
		out.Today.Approved += t.Approved
		out.Today.Rejected += t.Rejected
		out.Today.Blocked += t.Blocked
	}
	conns, err := s.conns.List()
	if err != nil {
		return out, err
	}
	for _, c := range conns {
		ac := AgentConn{ID: c.ID, Name: c.Name, Environment: c.Environment}
		if p, ok := s.policies.forConnection(c); ok {
			ac.Policy = p.Name
		}
		out.Connections = append(out.Connections, ac)
	}
	ps, err := s.policies.store.Load()
	if err != nil {
		ps = policy.Defaults()
	}
	for _, p := range ps {
		out.Policies = append(out.Policies, p.Name)
	}
	return out, nil
}

// config is the MCP settings an agent pastes in to use Rida.
func (s *AgentService) config(a store.Agent) string {
	cfg := map[string]any{"mcpServers": map[string]any{"rida": map[string]any{
		"command": s.command,
		"args":    []string{"mcp", "--agent", a.ID},
		"env":     map[string]string{"RIDA_AGENT_TOKEN": a.Token},
	}}}
	b, _ := json.MarshalIndent(cfg, "", "  ")
	return string(b)
}

// Add adds an agent. It may use the connections that are not production
// until it is given more.
func (s *AgentService) Add(name string) (AgentView, error) {
	conns, err := s.conns.List()
	if err != nil {
		return AgentView{}, err
	}
	a := store.Agent{Name: name, Tools: store.DefaultAgentTools, Connections: []string{}}
	for _, c := range conns {
		if c.Environment != store.EnvProduction && c.Environment != "" {
			a.Connections = append(a.Connections, c.ID)
		}
	}
	base := store.AgentID(name)
	for i := 2; ; i++ {
		if _, err := s.agents.Get(a.ID); a.ID != "" && errors.Is(err, store.ErrNoAgent) {
			break
		}
		if a.ID == "" {
			a.ID = base
		} else {
			a.ID = fmt.Sprintf("%s-%d", base, i)
		}
	}
	a, err = s.agents.Add(a, s.clock())
	if err != nil {
		return AgentView{}, err
	}
	s.changed()
	return AgentView{Agent: a, Config: s.config(a)}, nil
}

// AgentChange is what the Agents page changes of an agent.
type AgentChange struct {
	Name        string           `json:"name"`
	Tools       store.AgentTools `json:"tools"`
	Connections []string         `json:"connections"`
	Policy      string           `json:"policy"`
	Paused      bool             `json:"paused"`
}

// Save changes an agent. A paused agent's bridges are closed; sessions
// on connections it no longer has are closed.
func (s *AgentService) Save(id string, ch AgentChange) (AgentView, error) {
	a, err := s.agents.Update(id, func(a *store.Agent) error {
		a.Name, a.Tools, a.Connections, a.Policy, a.Paused = ch.Name, ch.Tools, ch.Connections, ch.Policy, ch.Paused
		return nil
	})
	if err != nil {
		return AgentView{}, err
	}
	if a.Paused {
		s.disconnect(func(agent string) bool { return agent == id })
	} else {
		s.closeSessions(func(k sessionKey) bool { return k.agent == id && !slices.Contains(a.Connections, k.connection) })
		// The session's policy follows the agent's.
		s.mu.Lock()
		for k, sid := range s.sessions {
			if k.agent == id {
				s.policies.setAgent(sid, a.Policy)
			}
		}
		s.mu.Unlock()
	}
	s.changed()
	return AgentView{Agent: a, Config: s.config(a)}, nil
}

// Rotate gives an agent a new token; its old settings stop working.
func (s *AgentService) Rotate(id string) (AgentView, error) {
	a, err := s.agents.Rotate(id, s.clock())
	if err != nil {
		return AgentView{}, err
	}
	s.disconnect(func(agent string) bool { return agent == id })
	s.changed()
	return AgentView{Agent: a, Config: s.config(a)}, nil
}

// Remove removes an agent; its token stops working.
func (s *AgentService) Remove(id string) error {
	if err := s.agents.Delete(id); err != nil {
		return err
	}
	s.disconnect(func(agent string) bool { return agent == id })
	s.changed()
	return nil
}

// StopAll pauses every agent and closes their bridges and sessions.
func (s *AgentService) StopAll() error {
	all, err := s.agents.List()
	if err != nil {
		return err
	}
	for _, a := range all {
		if !a.Paused {
			if _, err := s.agents.Update(a.ID, func(a *store.Agent) error { a.Paused = true; return nil }); err != nil {
				return err
			}
		}
	}
	s.disconnect(func(string) bool { return true })
	s.changed()
	return nil
}

// expireLocked marks requests that waited too long. Called with mu held.
func (s *AgentService) expireLocked() {
	now := s.clock()
	for _, r := range s.requests {
		if r.view.Status == RequestWaiting && now.After(r.view.Expires) {
			r.view.Status, r.view.Decided = RequestExpired, now
			r.view.Outcome = "Nobody approved it in time, so nothing ran."
			close(r.done)
			s.keep(r.view)
		}
	}
}

// Requests lists agents' requests, newest first, without their rows.
func (s *AgentService) Requests() []WriteRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	out := make([]WriteRequest, 0, len(s.requests))
	for i := len(s.requests) - 1; i >= 0; i-- {
		v := s.requests[i].view
		v.Diff = nil
		out = append(out, v)
	}
	return out
}

// Request is one request, with the first rows its dry run changed.
func (s *AgentService) Request(id string) (WriteRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	r := s.find(id)
	if r == nil {
		return WriteRequest{}, errors.New("no such request; it may have been from before Rida restarted")
	}
	return r.view, nil
}

func (s *AgentService) find(id string) *agentRequest {
	for _, r := range s.requests {
		if r.view.ID == id {
			return r
		}
	}
	return nil
}

// shownDiff is the first rows of a diff, for the window.
func shownDiff(d *core.RowDiff) *core.RowDiff {
	if d == nil {
		return nil
	}
	out := *d
	out.Changes = d.Changes[:min(len(d.Changes), diffRowsShown)]
	return &out
}

// addRequest keeps a request and tells the window.
func (s *AgentService) addRequest(r *agentRequest) {
	s.mu.Lock()
	s.nextReqID++
	r.view.ID = fmt.Sprintf("r%d-%s", s.nextReqID, newHistoryID()[1:5])
	r.view.Status = RequestWaiting
	r.view.Created = s.clock().UTC()
	r.view.Expires = r.view.Created.Add(requestTTL)
	r.done = make(chan struct{})
	r.asked = make(chan struct{})
	s.requests = append(s.requests, r)
	// Requests decided long ago are forgotten.
	if len(s.requests) > 200 {
		s.requests = s.requests[len(s.requests)-200:]
	}
	view := r.view
	view.Diff = nil
	s.mu.Unlock()
	s.send(EventAgentRequest, view)
	s.changed()
	if s.notify != nil {
		s.notify(view)
	}
}

// decide ends a waiting request.
func (s *AgentService) decide(id string, f func(r *agentRequest) error) (WriteRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	r := s.find(id)
	if r == nil {
		return WriteRequest{}, errors.New("no such request")
	}
	if r.view.Status != RequestWaiting {
		return r.view, fmt.Errorf("this request is %s already", r.view.Status)
	}
	if err := f(r); err != nil {
		return r.view, err
	}
	r.view.Decided = s.clock().UTC()
	close(r.done)
	s.keep(r.view)
	return r.view, nil
}

// keep writes a decided request to the approvals kept on disk.
func (s *AgentService) keep(v WriteRequest) {
	if s.approvals == nil {
		return
	}
	err := s.approvals.Add(store.Approval{
		ID: v.ID, Kind: v.Kind, Agent: v.Agent, AgentName: v.AgentName, ConnectionID: v.ConnID,
		Connection: v.Connection, Environment: v.Environment, SQL: v.SQL, Reason: v.Reason,
		Policy: v.Gate.Policy, Rows: v.Gate.Rows, DryRun: v.Gate.DryRun, Created: v.Created, Decided: v.Decided,
		Status: v.Status, Outcome: v.Outcome, UndoFile: v.UndoFile, Question: v.Question, Answer: v.Answer, Entry: v.Entry,
	})
	if err != nil {
		s.log.Error("keep approval", "err", err)
	}
}

// Inbox is the Approvals page: requests waiting, and those decided today.
type Inbox struct {
	// Requests are newest first, without their diffs.
	Requests []WriteRequest `json:"requests"`
	Waiting  int            `json:"waiting"`
	Approved int            `json:"approved"`
	Rejected int            `json:"rejected"`
	Expired  int            `json:"expired"`
}

// Inbox is the requests waiting and those decided since midnight, here or
// before Rida restarted.
func (s *AgentService) Inbox() (Inbox, error) {
	now := s.clock()
	y, m, d := now.Local().Date()
	midnight := time.Date(y, m, d, 0, 0, 0, 0, time.Local)
	s.mu.Lock()
	s.expireLocked()
	in := Inbox{Requests: []WriteRequest{}}
	seen := map[string]bool{}
	for i := len(s.requests) - 1; i >= 0; i-- {
		v := s.requests[i].view
		if v.Status != RequestWaiting && v.Decided.Before(midnight) {
			continue
		}
		v.Diff = nil
		seen[v.ID] = true
		in.Requests = append(in.Requests, v)
	}
	s.mu.Unlock()
	if s.approvals != nil {
		kept, err := s.approvals.Since(midnight)
		if err != nil {
			return in, err
		}
		for _, a := range kept {
			if seen[a.ID] {
				continue
			}
			seen[a.ID] = true
			in.Requests = append(in.Requests, WriteRequest{
				ID: a.ID, Kind: a.Kind, Agent: a.Agent, AgentName: a.AgentName, Connection: a.Connection,
				ConnID: a.ConnectionID, Environment: a.Environment, SQL: a.SQL, Reason: a.Reason,
				Created: a.Created, Expires: a.Created.Add(requestTTL), Status: a.Status,
				Gate:     core.Gate{Policy: a.Policy, Rows: a.Rows, DryRun: a.DryRun},
				DiffRows: int(a.Rows), Outcome: a.Outcome, UndoFile: a.UndoFile, Decided: a.Decided,
				Question: a.Question, Answer: a.Answer, Entry: a.Entry, Kept: true,
			})
		}
	}
	slices.SortStableFunc(in.Requests, func(a, b WriteRequest) int { return b.Created.Compare(a.Created) })
	for _, v := range in.Requests {
		switch v.Status {
		case RequestWaiting:
			in.Waiting++
		case RequestApproved:
			in.Approved++
		case RequestExpired:
			in.Expired++
		default:
			in.Rejected++
		}
	}
	return in, nil
}

// maxQuestion caps a question to an agent, and its answer.
const maxQuestion = 2000

// Ask puts a question to the agent about a waiting request. The agent reads
// it from request_status and answers with reply_to_user; the request keeps
// waiting.
func (s *AgentService) Ask(id, question string) (WriteRequest, error) {
	q := strings.TrimSpace(question)
	if q == "" {
		return WriteRequest{}, errors.New("write a question for the agent")
	}
	if len([]rune(q)) > maxQuestion {
		return WriteRequest{}, fmt.Errorf("a question can be up to %d characters", maxQuestion)
	}
	s.mu.Lock()
	s.expireLocked()
	r := s.find(id)
	if r == nil {
		s.mu.Unlock()
		return WriteRequest{}, errors.New("no such request")
	}
	if r.view.Status != RequestWaiting {
		v := r.view
		s.mu.Unlock()
		return v, fmt.Errorf("this request is %s already", v.Status)
	}
	r.view.Question, r.view.Answer = q, ""
	close(r.asked)
	r.asked = make(chan struct{})
	v := r.view
	s.mu.Unlock()
	s.changed()
	return v, nil
}

// reply is the agent's answer to the user's question.
func (s *AgentService) reply(agent, id, answer string) error {
	ans := strings.TrimSpace(answer)
	if ans == "" {
		return errors.New("the answer is empty")
	}
	if len([]rune(ans)) > maxQuestion {
		ans = string([]rune(ans)[:maxQuestion]) + "…"
	}
	s.mu.Lock()
	s.expireLocked()
	r := s.find(id)
	switch {
	case r == nil || r.view.Agent != agent:
		s.mu.Unlock()
		return fmt.Errorf("there is no request %q of yours", id)
	case r.view.Status != RequestWaiting:
		st := r.view.Status
		s.mu.Unlock()
		return fmt.Errorf("the request is %s already; there is nothing to answer", st)
	case r.view.Question == "":
		s.mu.Unlock()
		return errors.New("the user has not asked anything about this request")
	}
	r.view.Answer = ans
	s.mu.Unlock()
	s.changed()
	return nil
}

// Reject turns a request down; nothing runs. why goes to the agent.
func (s *AgentService) Reject(id, why string) (WriteRequest, error) {
	v, err := s.decide(id, func(r *agentRequest) error {
		r.view.Status = RequestRejected
		r.view.Outcome = "Rejected"
		if w := strings.TrimSpace(why); w != "" {
			r.view.Outcome += ": " + w
		}
		return nil
	})
	if err == nil {
		s.count(v.Agent, func(c *store.AgentCounts) { c.Rejected++ })
		s.changed()
	}
	return v, err
}

// Resolve records how a schema change an agent proposed ended, once the
// user ran it from Review change.
func (s *AgentService) Resolve(id string, ran bool, outcome string) (WriteRequest, error) {
	v, err := s.decide(id, func(r *agentRequest) error {
		if r.view.Kind != RequestSchema {
			return errors.New("only a schema change is resolved from its review")
		}
		r.view.Status, r.view.Outcome = RequestApproved, outcome
		if !ran {
			r.view.Status = RequestRejected
		}
		return nil
	})
	if err == nil {
		s.count(v.Agent, func(c *store.AgentCounts) {
			if ran {
				c.Approved++
			} else {
				c.Rejected++
			}
		})
		s.changed()
	}
	return v, err
}

// Approve runs a write an agent proposed, after a fresh dry run on its own
// session. If the rows it changes are no longer the ones reviewed, the
// request shows the new dry run and waits again.
func (s *AgentService) Approve(ctx context.Context, id string) (WriteRequest, error) {
	s.mu.Lock()
	s.expireLocked()
	r := s.find(id)
	if r == nil {
		s.mu.Unlock()
		return WriteRequest{}, errors.New("no such request")
	}
	if r.view.Status != RequestWaiting {
		v := r.view
		s.mu.Unlock()
		return v, fmt.Errorf("this request is %s already", v.Status)
	}
	if r.view.Kind != RequestWrite {
		v := r.view
		s.mu.Unlock()
		return v, errors.New("a schema change is approved from Review change")
	}
	view, reviewed := r.view, r.diff
	s.mu.Unlock()

	a, err := s.requester(view.Agent)
	if err != nil {
		return view, fmt.Errorf("the agent is gone: %w", err)
	}
	c, err := s.conns.Get(view.ConnID)
	if err != nil {
		return view, fmt.Errorf("the connection is gone: %w", err)
	}
	sid, err := s.openSession(ctx, a, c)
	if err != nil {
		return view, err
	}
	defer func() {
		s.policies.forgetAgent(sid)
		_ = s.mgr.Disconnect(context.Background(), sid)
	}()
	g, diff, _, err := s.mgr.GateDiff(ctx, sid, view.SQL)
	if err != nil {
		return view, err
	}
	if g.Blocked != "" {
		return view, errors.New(g.Blocked)
	}
	started := time.Now()
	res, err := s.mgr.RunReviewed(ctx, sid, view.SQL, g.Approval, reviewed)
	runBy := a.Name + " (agent), approved by you"
	if a.ID == cliAgent.ID {
		runBy = "you (command line), approved in Rida"
	}
	if errors.Is(err, core.ErrReviewStale) {
		s.mu.Lock()
		r.diff = diff
		r.view.Gate, r.view.Diff = g, shownDiff(diff)
		if diff != nil {
			r.view.DiffRows = len(diff.Changes)
		}
		view = r.view
		s.mu.Unlock()
		s.changed()
		return view, errors.New("the rows it changes are not the ones you reviewed any more, so nothing changed; the review now shows the new dry run")
	}
	if err != nil {
		s.history.add(sid, store.HistoryEntry{RunBy: runBy, SQL: view.SQL, Policy: g.Policy, Request: view.ID, Write: true}, started, err)
		return view, err
	}
	// The history entry and the commit kept for undo share an ID, so the
	// audit can undo the write from its entry.
	entry := store.HistoryEntry{ID: newHistoryID(), RunBy: runBy, SQL: view.SQL, Rows: res.Rows, Tag: res.Tag, Policy: g.Policy, Request: view.ID, Write: true}
	outcome := fmt.Sprintf("Committed: %s", res.Tag)
	undoFile := ""
	if res.Diff != nil && len(res.Diff.Changes) > 0 {
		if f, err := s.keepUndo(ctx, sid, c, res.Diff); err != nil {
			outcome += " (the undo script was not kept: " + err.Error() + ")"
		} else {
			undoFile = f
		}
		// History undoes a commit in one go, which takes at most
		// core.MaxRowChanges; a larger write is undone with its script.
		if len(res.Diff.Changes) > core.MaxRowChanges && undoFile != "" {
			outcome += "; undo it with the script, too many rows to undo from History"
		}
		entry.Undoable = keepCommit(s.history.commits, s.log, entry.ID, started, c, res.Diff)
	}
	entryID := s.history.add(sid, entry, started, nil)
	v, err := s.decide(id, func(r *agentRequest) error {
		r.view.Status, r.view.Outcome, r.view.UndoFile, r.view.Entry = RequestApproved, outcome, undoFile, entryID
		return nil
	})
	s.count(view.Agent, func(c *store.AgentCounts) { c.Approved++ })
	s.changed()
	return v, err
}

// keepCommit keeps a reviewed write's row changes under id, so History
// and the audit can undo it. History undoes a commit in one go, which
// takes at most core.MaxRowChanges; a larger write is undone with its
// script. It reports whether the commit was kept.
func keepCommit(commits *store.Commits, log *slog.Logger, id string, at time.Time, c store.Connection, d *core.RowDiff) bool {
	if commits == nil || d == nil || len(d.Changes) == 0 || len(d.Changes) > core.MaxRowChanges {
		return false
	}
	err := commits.Add(store.Commit{
		ID: id, At: at.UTC(), ConnectionID: c.ID, Connection: c.Name, Environment: c.Environment,
		Object: d.Table, Changes: d.Changes,
	})
	if err != nil && !errors.Is(err, store.ErrCommitTooLarge) {
		log.Error("keep commit for undo", "err", err)
	}
	return err == nil
}

// keepUndo writes the script that puts the rows a write changed back.
func (s *AgentService) keepUndo(ctx context.Context, sessionID string, c store.Connection, d *core.RowDiff) (string, error) {
	return keepDiffUndo(ctx, s.mgr, s.undoDir, sessionID, c, d, s.clock())
}

// keepDiffUndo writes, in undoDir's folder for the connection, the script
// that puts back the rows a reviewed write changed. It returns the file,
// as shown; "" when there was nothing to put back.
func keepDiffUndo(ctx context.Context, mgr *core.Manager, undoDir, sessionID string, c store.Connection, d *core.RowDiff, now time.Time) (string, error) {
	if undoDir == "" {
		return "", errors.New("no folder for undo scripts")
	}
	back := make([]driver.RowChange, 0, len(d.Changes))
	for i := len(d.Changes) - 1; i >= 0; i-- {
		ch := d.Changes[i]
		switch ch.Kind {
		case driver.RowUpdate:
			values, original := map[string]*string{}, map[string]*string{}
			for name, v := range ch.Values {
				values[name], original[name] = ch.Original[name], v
			}
			if len(values) > 0 {
				back = append(back, driver.RowChange{Kind: driver.RowUpdate, Key: ch.Key, Values: values, Original: original})
			}
		case driver.RowInsert:
			back = append(back, driver.RowChange{Kind: driver.RowDelete, Key: ch.Key, Original: ch.Values})
		case driver.RowDelete:
			back = append(back, driver.RowChange{Kind: driver.RowInsert, Values: ch.Values})
		}
	}
	if len(back) == 0 {
		return "", nil
	}
	// The statements are made a batch at a time; the script holds them all.
	var statements []string
	for len(back) > 0 {
		n := min(len(back), core.MaxRowChanges)
		plan, err := mgr.CheckRows(ctx, sessionID, d.Table, back[:n])
		if err != nil {
			return "", err
		}
		statements = append(statements, plan.Statements...)
		back = back[n:]
	}
	f, err := keepUndo(filepath.Join(undoDir, store.ConnectionFolder(c.Name)), d.Table.Schema+"."+d.Table.Name, statements, now)
	if err != nil {
		return "", err
	}
	return shownPath(f), nil
}
