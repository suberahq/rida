package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/policy"
	"github.com/suberahq/rida/internal/store"
)

// PolicyService serves the policies screen, and tells the core which
// policy each session's connection uses. Policies live in one YAML file;
// models and agents have no tool that reads or changes them.
type PolicyService struct {
	store   *store.Policies
	conns   *store.Connections
	history *historyRecorder
	mgr     *core.Manager
	log     *slog.Logger

	// agents are the sessions agents run: each follows its agent's policy,
	// by name, or its connection's when the name is empty.
	agentMu sync.Mutex
	agents  map[string]string
}

// agentFallback is the policy of an agent's session when its connection
// has none: writes wait for a dry run and approval.
var agentFallback = policy.Policy{
	Name: "agents", You: policy.YouCommit, AI: policy.AIApprove, Schema: policy.SchemaApproval,
	RequireWhere: true, Timeout: "30s",
}

// setAgent ties a session to an agent's policy; forgetAgent unties it.
func (s *PolicyService) setAgent(sessionID, policyName string) {
	s.agentMu.Lock()
	defer s.agentMu.Unlock()
	if s.agents == nil {
		s.agents = map[string]string{}
	}
	s.agents[sessionID] = policyName
}

func (s *PolicyService) forgetAgent(sessionID string) {
	s.agentMu.Lock()
	defer s.agentMu.Unlock()
	delete(s.agents, sessionID)
}

// named is the policy called name, from the file or the defaults.
func (s *PolicyService) named(name string) (policy.Policy, bool) {
	ps, err := s.store.Load()
	if err != nil {
		ps = policy.Defaults()
	}
	for _, p := range ps {
		if p.Name == name {
			return p, true
		}
	}
	return policy.Policy{}, false
}

// forConnection is the policy a saved connection uses. When the file
// cannot be read, Rida's defaults apply, so a broken file never loosens
// the rules.
func (s *PolicyService) forConnection(c store.Connection) (policy.Policy, bool) {
	if s == nil {
		return policy.Policy{}, false
	}
	ps, err := s.store.Load()
	if err != nil {
		if s.log != nil {
			s.log.Error("policies not read; using the defaults", "err", err)
		}
		ps = policy.Defaults()
	}
	return policy.For(ps, c.Name, string(c.Environment))
}

// forSession is the policy of the saved connection behind a session. A
// session opened without a saved connection has none.
func (s *PolicyService) forSession(sessionID string) (policy.Policy, bool) {
	if s == nil {
		return policy.Policy{}, false
	}
	s.agentMu.Lock()
	agentPolicy, agent := s.agents[sessionID]
	s.agentMu.Unlock()
	if agent && agentPolicy != "" {
		if p, ok := s.named(agentPolicy); ok {
			return p, true
		}
		// A policy that is gone is refused, never loosened.
		p := agentFallback
		p.Name, p.AI = agentPolicy, policy.ReadOnly
		return p, true
	}
	c, ok := s.history.connection(sessionID)
	if !ok {
		if agent {
			return agentFallback, true
		}
		return policy.Policy{}, false
	}
	if s.conns != nil {
		if now, err := s.conns.Get(c.ID); err == nil {
			c = now // its name or environment may have changed since
		}
	}
	p, ok := s.forConnection(c)
	if !ok && agent {
		return agentFallback, true
	}
	return p, ok
}

// PolicyConn is a saved connection and the policy it uses.
type PolicyConn struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Environment store.Environment `json:"environment"`
	Policy      string            `json:"policy"`
	// Named is true when the policy names it, rather than applying to its
	// environment.
	Named bool `json:"named"`
}

// PolicyView is a policy with the connections that use it.
type PolicyView struct {
	policy.Policy
	Uses []PolicyConn `json:"uses"`
}

// PoliciesView is everything the policies screen shows.
type PoliciesView struct {
	// File is where the policies are kept, as shown to the user.
	File string `json:"file"`
	// Saved is false while Rida's defaults apply and no file is written.
	Saved       bool         `json:"saved"`
	Policies    []PolicyView `json:"policies"`
	Connections []PolicyConn `json:"connections"`
}

// List reads the policies and which connections use each.
func (s *PolicyService) List() (PoliciesView, error) {
	ps, err := s.store.Load()
	if err != nil {
		return PoliciesView{}, err
	}
	return s.view(ps), nil
}

func (s *PolicyService) view(ps []policy.Policy) PoliciesView {
	v := PoliciesView{File: s.store.Shown(), Policies: []PolicyView{}, Connections: []PolicyConn{}}
	v.Saved = s.store.Saved()
	var conns []store.Connection
	if s.conns != nil {
		conns, _ = s.conns.List()
	}
	for _, c := range conns {
		pc := PolicyConn{ID: c.ID, Name: c.Name, Environment: c.Environment}
		if p, ok := policy.For(ps, c.Name, string(c.Environment)); ok {
			pc.Policy, pc.Named = p.Name, slices.Contains(p.Connections, c.Name)
		}
		v.Connections = append(v.Connections, pc)
	}
	for _, p := range ps {
		pv := PolicyView{Policy: p, Uses: []PolicyConn{}}
		for _, c := range v.Connections {
			if c.Policy == p.Name {
				pv.Uses = append(pv.Uses, c)
			}
		}
		v.Policies = append(v.Policies, pv)
	}
	return v
}

// Save keeps a policy, replacing the one named was, or adding it when was
// is empty. A connection it names leaves any other policy that named it.
func (s *PolicyService) Save(p policy.Policy, was string) (PoliciesView, error) {
	p = p.Tidy()
	if err := p.Validate(); err != nil {
		return PoliciesView{}, err
	}
	ps, err := s.store.Update(func(ps []policy.Policy) ([]policy.Policy, error) {
		at := -1
		for i, q := range ps {
			if was != "" && q.Name == was {
				at = i
			} else if q.Name == p.Name {
				return nil, fmt.Errorf("another policy is named %s", p.Name)
			}
		}
		if was != "" && at < 0 {
			return nil, fmt.Errorf("no policy is named %s", was)
		}
		if at >= 0 && ps[at].For != p.For {
			return nil, fmt.Errorf("%s is the policy for %s connections; that cannot change", was, ps[at].For)
		}
		if at < 0 && p.For != "" {
			return nil, fmt.Errorf("only Rida's default policies are for an environment; name the connections instead")
		}
		for i, q := range ps {
			if i == at {
				continue
			}
			ps[i].Connections = slices.DeleteFunc(slices.Clone(q.Connections), func(c string) bool { return slices.Contains(p.Connections, c) })
		}
		if at < 0 {
			return append(ps, p), nil
		}
		ps[at] = p
		return ps, nil
	})
	if err != nil {
		return PoliciesView{}, err
	}
	s.log.Info("policy saved", "policy", p.Name)
	return s.view(ps), nil
}

// Delete removes a policy; its connections go back to the policy for
// their environment. The policy for an environment stays.
func (s *PolicyService) Delete(name string) (PoliciesView, error) {
	ps, err := s.store.Update(func(ps []policy.Policy) ([]policy.Policy, error) {
		i := slices.IndexFunc(ps, func(p policy.Policy) bool { return p.Name == name })
		if i < 0 {
			return nil, fmt.Errorf("no policy is named %s", name)
		}
		if ps[i].For != "" {
			return nil, fmt.Errorf("%s is the policy for %s connections; change it instead", name, ps[i].For)
		}
		return slices.Delete(ps, i, i+1), nil
	})
	if err != nil {
		return PoliciesView{}, err
	}
	s.log.Info("policy deleted", "policy", name)
	return s.view(ps), nil
}

// Import asks for a policies YAML file and adds its policies, replacing
// those of the same name. It returns nil when the dialog was cancelled.
func (s *PolicyService) Import() (*PoliciesView, error) {
	path, err := application.Get().Dialog.OpenFile().
		SetTitle("Import policies").
		CanChooseFiles(true).
		AddFilter("Policies", "*.yaml;*.yml").
		PromptForSingleSelection()
	if err != nil || path == "" {
		return nil, err
	}
	v, err := s.importFile(path)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (s *PolicyService) importFile(path string) (PoliciesView, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return PoliciesView{}, err
	}
	in, err := store.ParsePolicies(b)
	if err != nil {
		return PoliciesView{}, err
	}
	if len(in) == 0 {
		return PoliciesView{}, errors.New("the file has no policies")
	}
	ps, err := s.store.Update(func(ps []policy.Policy) ([]policy.Policy, error) {
		for _, p := range in {
			// An imported policy for an environment replaces the one for
			// that environment.
			i := slices.IndexFunc(ps, func(q policy.Policy) bool { return q.Name == p.Name || (p.For != "" && q.For == p.For) })
			for j, q := range ps {
				if j != i {
					ps[j].Connections = slices.DeleteFunc(slices.Clone(q.Connections), func(c string) bool { return slices.Contains(p.Connections, c) })
				}
			}
			if i < 0 {
				ps = append(ps, p)
			} else {
				ps[i] = p
			}
		}
		return ps, nil
	})
	if err != nil {
		return PoliciesView{}, err
	}
	s.log.Info("policies imported", "policies", len(in))
	return s.view(ps), nil
}

// SessionPolicy is the policy a session's connection uses; Name is empty
// when none does.
func (s *PolicyService) SessionPolicy(sessionID string) policy.Policy {
	p, _ := s.forSession(sessionID)
	if p.Connections == nil {
		p.Connections = []string{}
	}
	if p.Blocked == nil {
		p.Blocked = []string{}
	}
	return p
}

// PolicyTest is a statement to test a policy with, as edited.
type PolicyTest struct {
	Policy policy.Policy `json:"policy"`
	SQL    string        `json:"sql"`
	Actor  policy.Actor  `json:"actor"`
	// SessionID, when set, is the session whose database plans the
	// statement, for its cost and rows.
	SessionID string `json:"sessionId"`
}

// PolicyStep is one check of a test, in order.
type PolicyStep struct {
	Check policy.Check `json:"check"`
	// State is passed, failed, skipped (it does not apply) or later (it
	// happens when the statement runs).
	State  string `json:"state"`
	Detail string `json:"detail"`
}

// PolicyTestResult is what a policy would do with a statement.
type PolicyTestResult struct {
	// Outcome is blocked, review, approval or runs.
	Outcome string       `json:"outcome"`
	Title   string       `json:"title"`
	Detail  string       `json:"detail"`
	Steps   []PolicyStep `json:"steps"`
	// PlannedOn names the connection that planned it, or "" when it was
	// not planned.
	PlannedOn string `json:"plannedOn"`
}

// Test says what a policy, as edited, would do with a statement, without
// running it. When a session is given, its database plans the statement
// for its cost and the rows it would change.
func (s *PolicyService) Test(ctx context.Context, t PolicyTest) (PolicyTestResult, error) {
	p := t.Policy.Tidy()
	if err := p.Validate(); err != nil {
		return PolicyTestResult{}, err
	}
	stmts := policy.Classify(t.SQL)
	if t.SessionID != "" && s.mgr != nil {
		stmts = s.mgr.Classify(t.SessionID, t.SQL)
	}
	if len(stmts) == 0 {
		return PolicyTestResult{}, errors.New("write a statement to test")
	}
	actor := policy.ActorYou
	if t.Actor == policy.ActorAI {
		actor = policy.ActorAI
	}
	v := p.Check(stmts, actor)
	res := PolicyTestResult{}
	step := func(c policy.Check, state, detail string) {
		res.Steps = append(res.Steps, PolicyStep{Check: c, State: state, Detail: detail})
	}
	if v.Blocked != "" {
		at := slices.Index(policy.Checks, v.Check)
		for i, c := range policy.Checks {
			switch {
			case i < at:
				step(c, "passed", "")
			case i == at:
				step(c, "failed", v.Blocked)
			default:
				step(c, "skipped", "")
			}
		}
		res.Outcome, res.Title, res.Detail = "blocked", "Blocked before reaching the database", v.Blocked
		if v.Review {
			res.Outcome, res.Title = "review", "Runs from Review change"
		}
		return res, nil
	}
	for _, c := range policy.Checks[:3] {
		step(c, "passed", "")
	}

	write := len(stmts) == 1 && stmts[0].Kind == policy.KindWrite
	var problems []string
	costStep, rowsStep := PolicyStep{Check: policy.CheckCost, State: "skipped"}, PolicyStep{Check: policy.CheckRows, State: "skipped"}
	if write && (p.MaxCost > 0 || p.MaxRows > 0 || v.Approval) && t.SessionID != "" && s.mgr != nil {
		ectx, cancel := context.WithTimeout(ctx, 15*time.Second)
		cost, rows, err := s.mgr.Estimate(ectx, t.SessionID, t.SQL)
		cancel()
		if err == nil {
			if c, ok := s.history.connection(t.SessionID); ok {
				res.PlannedOn = c.Name
			}
			costStep.State, costStep.Detail = "passed", "Estimated cost "+policy.Count(int64(cost+0.5))
			if p.MaxCost > 0 && cost > p.MaxCost {
				costStep.State = "failed"
				problems = append(problems, fmt.Sprintf("Its plan costs %s, over the budget of %s.", policy.Count(int64(cost+0.5)), policy.Count(int64(p.MaxCost))))
			}
			n := int64(rows + 0.5)
			rowsStep.State, rowsStep.Detail = "later", fmt.Sprintf("About %s rows, as planned; counted again as it runs", policy.Count(n))
			if p.MaxRows > 0 && n > p.MaxRows {
				rowsStep.State = "failed"
				problems = append(problems, fmt.Sprintf("It would change about %s rows, over the limit of %s.", policy.Count(n), policy.Count(p.MaxRows)))
			}
		} else {
			costStep.State, costStep.Detail = "later", "Planned when it runs: "+err.Error()
			rowsStep.State = "later"
		}
	} else if write && (p.MaxCost > 0 || p.MaxRows > 0) {
		costStep.State, rowsStep.State = "later", "later"
		costStep.Detail = "Planned when it runs; open a connection to estimate it here"
	}
	res.Steps = append(res.Steps, costStep, rowsStep)
	switch {
	case len(problems) > 0:
		step(policy.CheckApprove, "skipped", "")
		res.Outcome, res.Title, res.Detail = "blocked", "Blocked before reaching the database", strings.Join(problems, " ")
	case v.Approval:
		step(policy.CheckApprove, "later", "A dry run, then your approval")
		res.Outcome, res.Title = "approval", "Runs after a dry run and your approval"
		res.Detail = "It runs first in a transaction that is rolled back; you see the rows it changed, then commit it."
	default:
		step(policy.CheckApprove, "skipped", "")
		res.Outcome, res.Title = "runs", "Runs"
		switch {
		case !v.Writes:
			res.Detail = "It only reads."
		case v.Guard:
			res.Detail = "It runs in a transaction that is rolled back if it goes over the limits."
		default:
			res.Detail = "It runs as written."
		}
	}
	return res, nil
}
