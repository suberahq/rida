package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/policy"
)

// PolicyError is a statement a policy refused before it reached the
// database.
type PolicyError struct {
	Policy string
	Check  policy.Check
	Reason string
	// Review is true for a schema change to run from a review instead.
	Review bool
}

func (e *PolicyError) Error() string { return e.Reason }

// ErrNeedsApproval is returned for a write run without the approval its
// policy asks for: a dry run, then your approval.
var ErrNeedsApproval = errors.New("this write needs a dry run and your approval first")

// approvalTTL is how long an approval from a dry run stays good.
const approvalTTL = 10 * time.Minute

// stagedTTL is how long a schema change made on staging lets the same
// change run on a connection whose policy asks for a staging run.
const stagedTTL = 7 * 24 * time.Hour

// dryRunTimeout bounds a dry run when the policy sets no timeout.
const dryRunTimeout = 30 * time.Second

// policies is what the Manager remembers for policies: statements Ask
// Rida proposed, approvals from dry runs, and changes made on staging.
type policies struct {
	mu        sync.Mutex
	proposed  map[string]map[string]time.Time // session → statement key → when
	agents    map[string]bool                 // sessions agents run
	approvals map[string]approval             // token → approval
	staged    map[string]time.Time            // statement key → when
}

type approval struct {
	session, key string
	until        time.Time
}

// queryGuard is a write that runs inside a transaction that checks it.
type queryGuard struct {
	pol  policy.Policy
	stmt policy.Statement
}

// policyFor is the policy of the session's connection.
// Classify splits text into its statements and says what each does, read
// in the language of the session's engine; SQL without a session.
func (m *Manager) Classify(sessionID, text string) []policy.Statement {
	if m == nil {
		return policy.Classify(text)
	}
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if !ok {
		return policy.Classify(text)
	}
	return policy.ClassifyIn(s.drv.Info().QueryLanguage, text)
}

// ClassifyFor is Classify for an engine by its driver's name.
func ClassifyFor(driverName, text string) []policy.Statement {
	if d, err := driver.Lookup(driverName); err == nil {
		return policy.ClassifyIn(d.Info().QueryLanguage, text)
	}
	return policy.Classify(text)
}

func (m *Manager) policyFor(sessionID string) (policy.Policy, bool) {
	if m.opts.Policy == nil {
		return policy.Policy{}, false
	}
	return m.opts.Policy(sessionID)
}

// statementKey identifies a statement however it is spaced or cased.
func statementKey(sql string) string {
	sql = strings.TrimRight(strings.TrimSpace(sql), "; \t\r\n")
	return strings.ToLower(strings.Join(strings.Fields(sql), " "))
}

func hashKey(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h[:])
}

// Proposed remembers that Ask Rida or an agent proposed sql in a
// session, so running it later follows the policy's rule for AI writes.
func (m *Manager) Proposed(sessionID, sql string) {
	m.pol.mu.Lock()
	defer m.pol.mu.Unlock()
	if m.pol.proposed == nil {
		m.pol.proposed = map[string]map[string]time.Time{}
	}
	if m.pol.proposed[sessionID] == nil {
		m.pol.proposed[sessionID] = map[string]time.Time{}
	}
	m.pol.proposed[sessionID][statementKey(sql)] = time.Now()
}

// Actor is who sql in a session comes from: AI when Ask Rida or an agent
// proposed it, as written; you otherwise.
func (m *Manager) Actor(sessionID, sql string) policy.Actor {
	m.pol.mu.Lock()
	defer m.pol.mu.Unlock()
	if m.pol.agents[sessionID] {
		return policy.ActorAI
	}
	if _, ok := m.pol.proposed[sessionID][statementKey(sql)]; ok {
		return policy.ActorAI
	}
	return policy.ActorYou
}

func (m *Manager) giveApproval(sessionID, key string) string {
	m.pol.mu.Lock()
	defer m.pol.mu.Unlock()
	if m.pol.approvals == nil {
		m.pol.approvals = map[string]approval{}
	}
	now := time.Now()
	for t, a := range m.pol.approvals {
		if now.After(a.until) {
			delete(m.pol.approvals, t)
		}
	}
	token := newID() + newID()
	m.pol.approvals[token] = approval{session: sessionID, key: key, until: now.Add(approvalTTL)}
	return token
}

// takeApproval uses up an approval given for this statement in this
// session.
func (m *Manager) takeApproval(token, sessionID, key string) bool {
	if token == "" {
		return false
	}
	m.pol.mu.Lock()
	defer m.pol.mu.Unlock()
	a, ok := m.pol.approvals[token]
	delete(m.pol.approvals, token)
	return ok && a.session == sessionID && a.key == key && time.Now().Before(a.until)
}

// Staged remembers that statement ran on a staging connection.
func (m *Manager) Staged(statement string) {
	m.pol.mu.Lock()
	defer m.pol.mu.Unlock()
	if m.pol.staged == nil {
		m.pol.staged = map[string]time.Time{}
	}
	m.pol.staged[statementKey(statement)] = time.Now()
}

// WasStaged says whether statement ran on a staging connection lately.
func (m *Manager) WasStaged(statement string) bool {
	m.pol.mu.Lock()
	defer m.pol.mu.Unlock()
	at, ok := m.pol.staged[statementKey(statement)]
	return ok && time.Since(at) < stagedTTL
}

func approvalKey(typed string, args []any) string {
	return hashKey(statementKey(typed), fmt.Sprintf("%#v", args))
}

// admit runs the checks that need no database on what the user typed and
// takes the approval a write needs. It says whether the write runs
// guarded.
func (m *Manager) admit(sessionID, typed string, args []any, token string) (*queryGuard, error) {
	pol, ok := m.policyFor(sessionID)
	if !ok || typed == "" {
		return nil, nil
	}
	stmts := m.Classify(sessionID, typed)
	v := pol.Check(stmts, m.Actor(sessionID, typed))
	if v.Blocked != "" {
		return nil, &PolicyError{Policy: pol.Name, Check: v.Check, Reason: v.Blocked, Review: v.Review}
	}
	if v.Approval && !m.takeApproval(token, sessionID, approvalKey(typed, args)) {
		return nil, ErrNeedsApproval
	}
	if v.Guard {
		return &queryGuard{pol: pol, stmt: stmts[0]}, nil
	}
	return nil, nil
}

// RunApproved starts a write that a dry run checked and you approved,
// with the token Gate gave. values bind :names as in RunParams; nil when
// there are none.
func (m *Manager) RunApproved(sessionID, sql string, values map[string]*string, types map[string]string, token string) (string, error) {
	if values == nil {
		return m.run(sessionID, sql, nil, sql, token)
	}
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if !ok {
		return "", ErrNoSession
	}
	bound, args, err := BindParams(sql, values, types, s.drv.Dialect())
	if err != nil {
		return "", err
	}
	return m.run(sessionID, bound, args, sql, token)
}

// Gate is what a session's policy says about a statement before it runs.
type Gate struct {
	// Policy names the policy; empty when the connection has none.
	Policy string       `json:"policy"`
	Actor  policy.Actor `json:"actor"`
	// Blocked says why it cannot run, and Check which check said so.
	Blocked string       `json:"blocked"`
	Check   policy.Check `json:"check"`
	// Review is true for a schema change to run from a review instead.
	Review bool `json:"review"`
	// Approval is the token to run it with, when it needs your approval
	// and its dry run passed.
	Approval string `json:"approval"`
	// What the dry run did, in a transaction that was rolled back.
	DryRun bool `json:"dryRun"`
	// NoDryRun says why there was none: the engine would commit the
	// statement however it ran.
	NoDryRun string  `json:"noDryRun"`
	Rows     int64   `json:"rows"`
	Tag      string  `json:"tag"`
	DryRunMs float64 `json:"dryRunMs"`
	// Cost is the plan's cost, or -1 when it was not planned.
	Cost    float64 `json:"cost"`
	MaxRows int64   `json:"maxRows"`
	MaxCost float64 `json:"maxCost"`
}

// Gate checks sql against the session's policy without changing anything.
// A write that needs approval runs in a transaction that is rolled back,
// to count the rows it changes; when that passes, Gate.Approval lets
// RunApproved run it.
func (m *Manager) Gate(ctx context.Context, sessionID, sql string, values map[string]*string, types map[string]string) (Gate, error) {
	return m.gate(ctx, sessionID, sql, values, types, nil, false)
}

// dryRunFunc runs a write inside the guard of a dry run, which is rolled
// back after it (it may roll back sooner itself).
type dryRunFunc func(ctx context.Context, c driver.Conn, d driver.Dialect, st policy.Statement, guard driver.Guarded) (driver.Result, error)

// gate checks sql against the policy; a write that needs approval is
// dry-run, and with force any write the policy allows is.
func (m *Manager) gate(ctx context.Context, sessionID, sql string, values map[string]*string, types map[string]string, run dryRunFunc, force bool) (Gate, error) {
	pol, ok := m.policyFor(sessionID)
	g := Gate{Cost: -1}
	if !ok {
		return g, nil
	}
	g.Policy, g.MaxRows, g.MaxCost = pol.Name, pol.MaxRows, pol.MaxCost
	g.Actor = m.Actor(sessionID, sql)
	stmts := m.Classify(sessionID, sql)
	v := pol.Check(stmts, g.Actor)
	if v.Blocked != "" {
		g.Blocked, g.Check, g.Review = v.Blocked, v.Check, v.Review
		return g, nil
	}
	if !v.Approval && !(force && len(stmts) == 1 && stmts[0].Kind == policy.KindWrite) {
		return g, nil
	}
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if !ok {
		return g, ErrNoSession
	}
	dialect := s.drv.Dialect()
	bound, args := sql, []any(nil)
	if values != nil {
		var err error
		if bound, args, err = BindParams(sql, values, types, dialect); err != nil {
			return g, err
		}
	}
	if run == nil {
		run = func(ctx context.Context, c driver.Conn, _ driver.Dialect, _ policy.Statement, _ driver.Guarded) (driver.Result, error) {
			st, err := c.Query(ctx, bound, args...)
			if err != nil {
				return driver.Result{}, err
			}
			for st.Next() {
			}
			err = st.Err()
			if cerr := st.Close(); err == nil {
				err = cerr
			}
			return st.Result(), err
		}
	}
	timeout := pol.TimeoutDuration()
	if timeout <= 0 {
		timeout = dryRunTimeout
	}
	err := m.withIdleConn(ctx, sessionID, func(c driver.Conn) error {
		gc, guards := c.(driver.GuardConn)
		inTx := guards && gc.InTransaction()
		if stmts[0].Kind == policy.KindWrite && !inTx {
			if cost, err := planCost(ctx, c, bound, args); err == nil {
				g.Cost = cost
			} else if pol.MaxCost > 0 {
				return fmt.Errorf("planning it failed: %w", err)
			}
		}
		if pol.MaxCost > 0 && g.Cost > pol.MaxCost {
			g.Blocked, g.Check = fmt.Sprintf("Its plan costs %s, over the budget of %s.", costWords(g.Cost), costWords(pol.MaxCost)), policy.CheckCost
			return nil
		}
		caps := s.drv.Capabilities()
		if !caps.Transactions {
			g.NoDryRun = fmt.Sprintf("%s has no transactions, so a statement cannot be tried first and rolled back.", s.drv.Info().Label)
			return nil
		}
		// An engine that commits a schema change as it runs, as MySQL
		// does, would make the change in its dry run; a procedure may
		// commit too. Only a plain write is tried there.
		if stmts[0].Kind != policy.KindWrite && !caps.TransactionalDDL {
			g.NoDryRun = fmt.Sprintf("%s commits this kind of statement as it runs, so it cannot be tried first and rolled back.", s.drv.Info().Label)
			return nil
		}
		if !guards {
			return errors.New("this database cannot dry-run a write, so its policy cannot approve one")
		}
		started := time.Now()
		guard, err := gc.Guard(ctx, timeout)
		if err != nil {
			return err
		}
		defer guard.Rollback(ctx)
		res, err := run(ctx, c, dialect, stmts[0], guard)
		g.DryRun, g.DryRunMs = true, float64(time.Since(started).Microseconds())/1000
		if err != nil {
			g.Blocked, g.Check = "The dry run failed: "+err.Error(), policy.CheckRows
			return nil
		}
		g.Rows, g.Tag = max(res.RowsAffected, 0), res.Tag
		if pol.MaxRows > 0 && g.Rows > pol.MaxRows {
			g.Blocked, g.Check = fmt.Sprintf("It would change %s rows, over the limit of %s.", policy.Count(g.Rows), policy.Count(pol.MaxRows)), policy.CheckRows
		}
		return nil
	})
	if err != nil {
		return g, err
	}
	if g.Blocked == "" {
		g.Approval = m.giveApproval(sessionID, approvalKey(sql, args))
	}
	return g, nil
}

// Estimate plans sql on the session without running it: its cost and
// how many rows it would change, as the planner guesses them.
func (m *Manager) Estimate(ctx context.Context, sessionID, sql string) (cost, rows float64, err error) {
	err = m.withIdleConn(ctx, sessionID, func(c driver.Conn) error {
		ec, ok := c.(driver.ExplainConn)
		if !ok {
			return ErrNoExplain
		}
		p, err := ec.Explain(ctx, sql, nil, false, 10*time.Second)
		if err != nil {
			return err
		}
		if p.NoShares {
			return ErrNoCost
		}
		cost, rows = p.TotalCost, changedRows(p.Root)
		return nil
	})
	return cost, rows, err
}

// changedRows is how many rows a write's plan expects to change: the rows
// fed to its ModifyTable step, which itself reports none.
func changedRows(n driver.PlanNode) float64 {
	switch n.Op {
	case "ModifyTable", "Insert", "Update", "Delete", "Merge":
		if len(n.Children) > 0 {
			return n.Children[0].EstRows
		}
	}
	return n.EstRows
}

// planCost is the total cost of a write's plan, planned without running.
func planCost(ctx context.Context, c driver.Conn, sql string, args []any) (float64, error) {
	ec, ok := c.(driver.ExplainConn)
	if !ok {
		return 0, ErrNoExplain
	}
	p, err := ec.Explain(ctx, sql, args, false, 10*time.Second)
	if err != nil {
		return 0, err
	}
	if p.NoShares {
		return 0, ErrNoCost
	}
	return p.TotalCost, nil
}

func costWords(c float64) string {
	return policy.Count(int64(c + 0.5))
}

// applyReadOnly makes the session's connection read-only when its policy
// keeps writes from you read-only, and writable again when it no longer
// does. Called with the session lock held, before a statement.
func (m *Manager) applyReadOnly(ctx context.Context, s *session) error {
	pol, ok := m.policyFor(s.id)
	want := ok && pol.You == policy.ReadOnly
	ro, ok := s.conn.(driver.ReadOnlySetter)
	if !ok {
		return nil
	}
	if gc, isGuard := s.conn.(driver.GuardConn); isGuard && gc.InTransaction() {
		return nil
	}
	has := s.readOnly != nil && s.readOnly == s.conn
	if want == has {
		return nil
	}
	if err := ro.SetReadOnly(ctx, want); err != nil {
		return err
	}
	if want {
		s.readOnly = s.conn
	} else {
		s.readOnly = nil
	}
	return nil
}

// WriteAllowed says whether the session's policy lets you change rows or
// structure outside a query tab: grid edits, imports, restores, structure
// changes. rows is how many rows the change touches, or 0 when unknown;
// schema is true for a structure change.
func (m *Manager) WriteAllowed(sessionID string, rows int64, schema bool) error {
	pol, ok := m.policyFor(sessionID)
	if !ok {
		return nil
	}
	refuse := func(why string, c policy.Check) error {
		return &PolicyError{Policy: pol.Name, Check: c, Reason: why}
	}
	if pol.You == policy.ReadOnly {
		return refuse(fmt.Sprintf("The policy %s keeps this connection read-only.", pol.Name), policy.CheckType)
	}
	if schema && pol.Schema == policy.SchemaBlocked {
		return refuse(fmt.Sprintf("The policy %s blocks schema changes on this connection.", pol.Name), policy.CheckType)
	}
	if schema && pol.Schema == policy.SchemaStaging {
		return refuse(fmt.Sprintf("The policy %s runs schema changes on a staging connection first: review each statement with Review change.", pol.Name), policy.CheckApprove)
	}
	if pol.MaxRows > 0 && rows > pol.MaxRows {
		return refuse(fmt.Sprintf("It changes %s rows, over the limit of %s per statement (policy %s).", policy.Count(rows), policy.Count(pol.MaxRows), pol.Name), policy.CheckRows)
	}
	return nil
}

// ChangeAllowed says whether a reviewed schema change may run on the
// session's connection: its policy must allow schema changes, and the
// blocked list must not name it. When the policy asks for a staging run
// first, the same statement must have run on staging.
func (m *Manager) ChangeAllowed(sessionID, statement string) error {
	pol, ok := m.policyFor(sessionID)
	if !ok {
		return nil
	}
	return changeAllowed(pol, m.Classify(sessionID, statement), m.WasStaged(statement))
}

func changeAllowed(pol policy.Policy, stmts []policy.Statement, staged bool) error {
	refuse := func(why string, c policy.Check) error {
		return &PolicyError{Policy: pol.Name, Check: c, Reason: why}
	}
	if pol.You == policy.ReadOnly {
		return refuse(fmt.Sprintf("The policy %s keeps this connection read-only.", pol.Name), policy.CheckType)
	}
	if pol.Schema == policy.SchemaBlocked {
		return refuse(fmt.Sprintf("The policy %s blocks schema changes on this connection.", pol.Name), policy.CheckType)
	}
	for _, s := range stmts {
		for _, b := range pol.Blocked {
			if s.Matches(b) {
				return refuse(fmt.Sprintf("%s is always blocked on this connection; no approval can override it.", b), policy.CheckBlocked)
			}
		}
	}
	if pol.Schema == policy.SchemaStaging && !staged {
		return refuse(fmt.Sprintf("The policy %s runs schema changes on a staging connection first; run it there, then here.", pol.Name), policy.CheckApprove)
	}
	return nil
}

// beginGuard checks a write's plan cost, then begins the transaction it
// runs in. Called with the session lock held.
func (m *Manager) beginGuard(ctx context.Context, s *session, q *queryGuard, sql string, args []any) (driver.Guarded, error) {
	gc, ok := s.conn.(driver.GuardConn)
	if !ok {
		return nil, cannotGuard(s.drv, q.pol)
	}
	if q.pol.MaxCost > 0 && q.stmt.Kind == policy.KindWrite && !gc.InTransaction() {
		cost, err := planCost(ctx, s.conn, sql, args)
		if err != nil {
			return nil, err
		}
		if cost > q.pol.MaxCost {
			return nil, &PolicyError{Policy: q.pol.Name, Check: policy.CheckCost,
				Reason: fmt.Sprintf("Its plan costs %s, over the budget of %s (policy %s); nothing ran.", costWords(cost), costWords(q.pol.MaxCost), q.pol.Name)}
		}
	}
	return gc.Guard(ctx, q.pol.TimeoutDuration())
}

// cannotGuard refuses a write that a policy's limits apply to, on an
// engine that cannot undo one.
func cannotGuard(d driver.Driver, pol policy.Policy) error {
	return &PolicyError{Policy: pol.Name, Check: policy.CheckType,
		Reason: fmt.Sprintf("%s cannot undo a write, so it cannot hold one to the row, time or cost limits of the policy %s, which refuses writes here.", d.Info().Label, pol.Name)}
}

// guardedOutcome ends a guarded write: it commits when the row count is
// within the limit, and rolls back otherwise. It returns why the write was
// refused, or "".
func guardedOutcome(ctx context.Context, g driver.Guarded, q *queryGuard, rows int64) (string, error) {
	if q.pol.MaxRows > 0 && rows > q.pol.MaxRows {
		if err := g.Rollback(ctx); err != nil {
			return "", err
		}
		return fmt.Sprintf("It changed %s rows, over the limit of %s per statement (policy %s), so it was rolled back; nothing changed.",
			policy.Count(rows), policy.Count(q.pol.MaxRows), q.pol.Name), nil
	}
	return "", g.Commit(ctx)
}
