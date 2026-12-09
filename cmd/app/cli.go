package main

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/policy"
	"github.com/suberahq/rida/internal/store"
)

// Exit codes of the command line, as Settings › Command line lists them.
const (
	exitDone    = 0
	exitError   = 1
	exitBlocked = 2
	exitWaiting = 3
	exitFailed  = 4
)

// cliRunBy is who ran a statement from the command line, in history.
const cliRunBy = "you (command line)"

// cliCommands are the commands `rida` runs without opening a window.
var cliCommands = []string{"query", "check", "diff", "apply", "audit", "help", "-h", "--help", "version", "--version"}

func isCLICommand(arg string) bool { return slices.Contains(cliCommands, arg) }

const cliUsage = `Rida's command line: the same connections, policies and history as the app.

Usage:
  rida query <connection> [SQL | -f file | --saved name] [--param name=value]
             [--format table|csv|json] [--limit rows]
  rida check <connection>                 run the health checks
  rida diff  <connection> [SQL | -f file] dry-run a write and print its row diff
  rida apply <connection> [SQL | -f file] [--reason text]
                                          run a write or schema change under the policy
  rida audit [connection] [--since 24h] [--by you|ai|agents|name] [--search text]
             [--writes | --blocked | --agents | --production]
             [--format table|csv|json] [--limit entries]
  rida mcp --agent <id>                   serve tools to an agent (see Agents)

<connection> is a saved connection's name, or a URL such as postgres://
or mysql:// with --env local|staging|production (production when left
out). Passwords come from the keychain, or from the engine's own variable,
such as PGPASSWORD or MYSQL_PWD.

Exit codes:
  0  done
  1  the command could not run
  2  blocked by policy
  3  waiting for approval: a review is open in Rida's Approvals
  4  a health check failed
`

// cliApp is what a command needs: Rida's stores and core, as the app has
// them, without a window.
type cliApp struct {
	in       io.Reader
	out, err io.Writer
	// tty is true when someone at a terminal can answer a question.
	tty bool
	// color is true when out is a terminal.
	color bool

	dir       string
	conns     *store.Connections
	history   *store.History
	approvals *store.Approvals
	recorder  *historyRecorder
	mgr       *core.Manager
	policies  *PolicyService
	saved     *store.SavedQueries
	secrets   store.Secrets
	undoDir   string
	socket    string
	getenv    func(string) string
}

// runCLI runs a command and returns its exit code.
func runCLI(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, cliUsage)
		return exitDone
	}
	if args[0] == "version" || args[0] == "--version" {
		fmt.Fprintln(stdout, "rida", version)
		return exitDone
	}
	a, err := newCLIApp(stdin, stdout, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "rida:", err)
		return exitError
	}
	defer a.mgr.Shutdown(context.Background())
	ctx := context.Background()
	code, err := a.run(ctx, args[0], args[1:])
	if err != nil {
		fmt.Fprintln(stderr, "rida "+args[0]+":", err)
		if code == exitDone {
			code = exitError
		}
	}
	return code
}

func newCLIApp(stdin io.Reader, stdout, stderr io.Writer) (*cliApp, error) {
	dir, err := store.DefaultDir()
	if err != nil {
		return nil, err
	}
	conns, err := store.NewConnections(dir)
	if err != nil {
		return nil, err
	}
	history, err := store.NewHistory(dir, MaxHistory)
	if err != nil {
		return nil, err
	}
	commits, err := store.NewCommits(dir, MaxCommits)
	if err != nil {
		return nil, err
	}
	policiesFile, policiesShown, err := store.DefaultPoliciesFile()
	if err != nil {
		return nil, err
	}
	queriesDir, queriesShown, err := store.DefaultQueriesDir()
	if err != nil {
		return nil, err
	}
	undoDir, _ := store.DefaultUndoDir()
	// The command line logs nothing: what it did is in history.
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	recorder := newHistoryRecorder(history, func(store.HistoryEntry) {}, log)
	recorder.commits, recorder.runBy = commits, cliRunBy
	var policies *PolicyService
	mgr := core.NewManager(core.Options{
		OnQueryEnd: recorder.record,
		Logger:     log,
		Policy:     func(sessionID string) (policy.Policy, bool) { return policies.forSession(sessionID) },
	})
	policies = &PolicyService{store: store.NewPolicies(policiesFile, policiesShown), conns: conns, history: recorder, mgr: mgr, log: log}
	return &cliApp{
		in: stdin, out: stdout, err: stderr, tty: isTerminal(stdin), color: isTerminal(stdout),
		dir: dir, conns: conns, history: history, approvals: store.NewApprovals(dir), recorder: recorder, mgr: mgr, policies: policies,
		saved: store.NewSavedQueries(queriesDir, queriesShown, dir), secrets: store.Keychain{},
		undoDir: undoDir, socket: MCPSocket(dir), getenv: os.Getenv,
	}, nil
}

// isTerminal says whether f is a terminal rather than a pipe or file.
func isTerminal(f any) bool {
	file, ok := f.(*os.File)
	if !ok {
		return false
	}
	fi, err := file.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func (a *cliApp) run(ctx context.Context, cmd string, args []string) (int, error) {
	switch cmd {
	case "query":
		return a.query(ctx, args)
	case "check":
		return a.check(ctx, args)
	case "diff":
		return a.diff(ctx, args)
	case "apply":
		return a.apply(ctx, args)
	case "audit":
		return a.audit(args)
	}
	return exitError, fmt.Errorf("no such command; see rida help")
}

// cliArgs are a command's arguments: positional ones, flags, and for a
// saved query, its parameters as --name value.
type cliArgs struct {
	pos    []string
	flags  map[string]string
	params map[string]string
}

// parseArgs reads args; known names flags that take a value, and bools
// those that take none. Any other --name value is a parameter.
func parseArgs(args []string, known, bools []string) (cliArgs, error) {
	out := cliArgs{flags: map[string]string{}, params: map[string]string{}}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			out.pos = append(out.pos, arg)
			continue
		}
		if arg == "--" {
			out.pos = append(out.pos, args[i+1:]...)
			break
		}
		name, value, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if slices.Contains(bools, name) {
			out.flags[name] = "true"
			continue
		}
		if !hasValue {
			if i+1 >= len(args) {
				return out, fmt.Errorf("--%s needs a value", name)
			}
			i++
			value = args[i]
		}
		switch {
		case slices.Contains(known, name):
			out.flags[name] = value
		case name == "param" || name == "p":
			k, v, ok := strings.Cut(value, "=")
			if !ok {
				return out, fmt.Errorf("--param takes name=value, not %q", value)
			}
			out.params[k] = v
		default:
			out.params[name] = value
		}
	}
	return out, nil
}

// connect opens a session on target: a saved connection's name or ID, or
// a URL of any engine that reads one.
func (a *cliApp) connect(ctx context.Context, target, env string) (string, store.Connection, error) {
	if target == "" {
		return "", store.Connection{}, errors.New("name a connection: a saved connection's name, or a URL such as " + strings.Join(urlExamples(), " or "))
	}
	var c store.Connection
	var cfg driver.ConnConfig
	scheme, _, isURL := strings.Cut(target, "://")
	if isURL {
		d, ok := driver.ForScheme(scheme)
		if !ok {
			return "", c, fmt.Errorf("Rida does not read %s:// URLs; it reads %s", scheme, strings.Join(urlExamples(), ", "))
		}
		info := d.Info()
		u, err := url.Parse(target)
		if err != nil {
			return "", c, errors.New("the connection URL could not be read")
		}
		port := info.DefaultPort
		if p := u.Port(); p != "" {
			if port, err = strconv.Atoi(p); err != nil {
				return "", c, errors.New("the URL's port is not a number")
			}
		}
		password, _ := u.User.Password()
		if password == "" && info.PasswordEnv != "" {
			password = a.getenv(info.PasswordEnv)
		}
		cfg = driver.ConnConfig{Host: u.Hostname(), Port: port, Database: strings.TrimPrefix(u.Path, "/"), User: u.User.Username(), Password: password}
		if info.URLDatabaseParam != "" {
			if cfg.Database != "" && info.URLInstanceSep != "" {
				cfg.Host += info.URLInstanceSep + cfg.Database
			}
			cfg.Database = u.Query().Get(info.URLDatabaseParam)
		}
		for k, v := range u.Query() {
			if k != "password" && k != info.URLDatabaseParam && len(v) > 0 {
				if cfg.Options == nil {
					cfg.Options = map[string]string{}
				}
				cfg.Options[k] = v[0]
			}
		}
		if env == "" {
			env = string(store.EnvProduction)
		}
		if !slices.Contains([]store.Environment{store.EnvLocal, store.EnvStaging, store.EnvProduction}, store.Environment(env)) {
			return "", c, fmt.Errorf("--env is local, staging or production, not %q", env)
		}
		c = store.Connection{Driver: d.Name(), Name: cfg.Database + "@" + cfg.Host, Host: cfg.Host, Port: port, Database: cfg.Database, User: cfg.User, Environment: store.Environment(env)}
	} else {
		all, err := a.conns.List()
		if err != nil {
			return "", c, err
		}
		i := slices.IndexFunc(all, func(s store.Connection) bool { return strings.EqualFold(s.Name, target) || s.ID == target })
		if i < 0 {
			names := make([]string, len(all))
			for j, s := range all {
				names[j] = s.Name
			}
			hint := "Rida has no saved connections"
			if len(names) > 0 {
				hint = "saved connections: " + strings.Join(names, ", ")
			}
			return "", c, fmt.Errorf("no saved connection called %q (%s)", target, hint)
		}
		c = all[i]
		if env != "" && env != string(c.Environment) {
			return "", c, fmt.Errorf("%s is a %s connection; --env applies to a URL", c.Name, c.Environment)
		}
		password, err := a.secrets.Get(c.SecretKey())
		if errors.Is(err, store.ErrSecretNotFound) {
			password, err = "", nil
			if d, err := driver.Lookup(c.Driver); err == nil && d.Info().PasswordEnv != "" {
				password = a.getenv(d.Info().PasswordEnv)
			}
		}
		if err != nil {
			return "", c, err
		}
		if cfg, err = savedConnConfig(a.secrets, c, password); err != nil {
			return "", c, err
		}
	}
	info, err := a.mgr.Connect(ctx, c.Driver, cfg)
	if err != nil {
		return "", c, fmt.Errorf("connect to %s: %w", c.Name, err)
	}
	a.recorder.track(info.ID, c)
	return info.ID, c, nil
}

// statement is the SQL a command runs: its argument, or the file -f names.
func statement(args cliArgs, at int) (string, error) {
	if f := args.flags["f"]; f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(b)), nil
	}
	if len(args.pos) > at {
		return strings.TrimSpace(strings.Join(args.pos[at:], " ")), nil
	}
	return "", errors.New("give the SQL, or a file with -f")
}

// paint colors s for a terminal: green, yellow, red or gray.
func (a *cliApp) paint(s, color string) string {
	if !a.color {
		return s
	}
	code := map[string]string{"green": "32", "yellow": "33", "red": "31", "gray": "90"}[color]
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

// query runs SQL or a saved query that only reads.
func (a *cliApp) query(ctx context.Context, raw []string) (int, error) {
	args, err := parseArgs(raw, []string{"f", "saved", "format", "limit", "timeout", "env"}, nil)
	if err != nil {
		return exitError, err
	}
	limit, timeout := 1000, 5*time.Minute
	if v := args.flags["limit"]; v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 {
			return exitError, errors.New("--limit is a number of rows")
		}
	}
	if v := args.flags["timeout"]; v != "" {
		if timeout, err = time.ParseDuration(v); err != nil {
			return exitError, errors.New("--timeout is a duration, such as 30s")
		}
	}
	format := args.flags["format"]
	if format == "" {
		format = "table"
	}
	if !slices.Contains([]string{"table", "csv", "json"}, format) {
		return exitError, errors.New("--format is table, csv or json")
	}
	if len(args.pos) == 0 {
		return exitError, errors.New("name a connection")
	}
	sid, c, err := a.connect(ctx, args.pos[0], args.flags["env"])
	if err != nil {
		return exitError, err
	}
	defer a.mgr.Disconnect(context.Background(), sid)

	var sql string
	declared := map[string]store.SavedParam{}
	if name := args.flags["saved"]; name != "" {
		q, err := a.savedQuery(c, name)
		if err != nil {
			return exitError, err
		}
		sql = q.SQL
		for _, p := range withParams(q) {
			declared[p.Name] = p
		}
	} else if sql, err = statement(args, 1); err != nil {
		return exitError, err
	}
	for _, st := range a.mgr.Classify(sid, sql) {
		if st.Kind != policy.KindRead {
			return exitError, errors.New("rida query only reads; use rida diff to see what a write changes, and rida apply to run it")
		}
	}
	var values map[string]*string
	types := map[string]string{}
	if names := core.Params(sql); len(names) > 0 {
		values = map[string]*string{}
		for _, n := range names {
			v, ok := args.params[n]
			if !ok {
				p, has := declared[n]
				if !has || (p.Default == "" && len(p.Choices) == 0) {
					return exitError, fmt.Errorf("give :%s a value with --%s value", n, n)
				}
				v = p.Default
				if v == "" {
					v = p.Choices[0]
				}
			}
			values[n] = &v
			if t := declared[n].Type; t != "" {
				types[n] = t
			}
		}
	}
	started := time.Now()
	cols, rows, truncated, err := a.mgr.QueryReadOnlyParams(ctx, sid, sql, values, types, limit, timeout)
	elapsed := time.Since(started)
	a.recorder.recordRun(sid, cliRunBy, sql, started, int64(len(rows)), err)
	if err != nil {
		return exitError, err
	}
	switch format {
	case "csv":
		w := csv.NewWriter(a.out)
		head := make([]string, len(cols))
		for i, col := range cols {
			head[i] = col.Name
		}
		_ = w.Write(head)
		for _, r := range rows {
			rec := make([]string, len(r))
			for i, v := range r {
				if v != nil {
					rec[i] = *v
				}
			}
			_ = w.Write(rec)
		}
		w.Flush()
	case "json":
		out := make([]map[string]*string, len(rows))
		for i, r := range rows {
			m := map[string]*string{}
			for j, col := range cols {
				m[col.Name] = r[j]
			}
			out[i] = m
		}
		enc := json.NewEncoder(a.out)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
	default:
		a.table(cols, rows)
	}
	more := ""
	if truncated {
		more = fmt.Sprintf(" · the first %s; --limit reads more", policy.Count(int64(limit)))
	}
	fmt.Fprintln(a.err, a.paint(fmt.Sprintf("%s · %s · read-only%s", plural(len(rows), "row"), msText(elapsed), more), "gray"))
	return exitDone, nil
}

// savedQuery finds a saved query of the connection by name or path.
func (a *cliApp) savedQuery(c store.Connection, name string) (store.SavedQuery, error) {
	list, err := a.saved.For(c.Name).List()
	if err != nil {
		return store.SavedQuery{}, err
	}
	want := strings.TrimSuffix(strings.ToLower(name), ".sql")
	for _, q := range list.Queries {
		path := strings.TrimSuffix(strings.ToLower(q.Path), ".sql")
		base := path[strings.LastIndex(path, "/")+1:]
		if strings.EqualFold(q.Name, name) || path == want || base == want {
			return q, nil
		}
	}
	return store.SavedQuery{}, fmt.Errorf("%s has no saved query called %q", c.Name, name)
}

// maxCellWidth is the widest a column of a table is printed.
const maxCellWidth = 48

// table prints rows in columns, numbers to the right.
func (a *cliApp) table(cols []driver.Column, rows [][]*string) {
	text := func(v *string) string {
		if v == nil {
			return "NULL"
		}
		s := strings.ReplaceAll(*v, "\n", " ")
		if utf8.RuneCountInString(s) > maxCellWidth {
			s = string([]rune(s)[:maxCellWidth-1]) + "…"
		}
		return s
	}
	widths := make([]int, len(cols))
	numeric := make([]bool, len(cols))
	for i, c := range cols {
		widths[i] = utf8.RuneCountInString(c.Name)
		numeric[i] = isNumericType(c.Type)
	}
	for _, r := range rows {
		for i, v := range r {
			widths[i] = max(widths[i], utf8.RuneCountInString(text(v)))
		}
	}
	pad := func(s string, w int, right bool) string {
		gap := strings.Repeat(" ", max(w-utf8.RuneCountInString(s), 0))
		if right {
			return gap + s
		}
		return s + gap
	}
	line := func(cells []string) string {
		return strings.TrimRight(strings.Join(cells, "   "), " ")
	}
	head := make([]string, len(cols))
	for i, c := range cols {
		head[i] = pad(c.Name, widths[i], numeric[i])
	}
	fmt.Fprintln(a.out, a.paint(line(head), "gray"))
	for _, r := range rows {
		cells := make([]string, len(r))
		for i, v := range r {
			cells[i] = pad(text(v), widths[i], numeric[i])
		}
		fmt.Fprintln(a.out, line(cells))
	}
}

func isNumericType(t string) bool {
	t = strings.ToLower(t)
	for _, n := range []string{"int", "numeric", "decimal", "float", "real", "double", "money", "serial"} {
		if strings.Contains(t, n) {
			return true
		}
	}
	return false
}

func msText(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%d ms", d.Milliseconds())
	}
	return fmt.Sprintf("%.1f s", d.Seconds())
}

// check runs the health checks; a failed check exits with exitFailed.
func (a *cliApp) check(ctx context.Context, raw []string) (int, error) {
	args, err := parseArgs(raw, []string{"env", "format"}, nil)
	if err != nil {
		return exitError, err
	}
	if len(args.pos) == 0 {
		return exitError, errors.New("name a connection")
	}
	sid, _, err := a.connect(ctx, args.pos[0], args.flags["env"])
	if err != nil {
		return exitError, err
	}
	defer a.mgr.Disconnect(context.Background(), sid)
	ctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	h, err := a.mgr.Health(ctx, sid)
	if err != nil {
		return exitError, err
	}
	failed := slices.ContainsFunc(h.Checks, func(c driver.HealthCheck) bool { return c.Status == driver.HealthFail })
	if args.flags["format"] == "json" {
		enc := json.NewEncoder(a.out)
		enc.SetIndent("", "  ")
		_ = enc.Encode(h.Checks)
	} else {
		var passed, skipped []string
		for _, c := range h.Checks {
			switch c.Status {
			case driver.HealthPass:
				passed = append(passed, strings.ToLower(c.Name))
			case driver.HealthSkipped:
				skipped = append(skipped, strings.ToLower(c.Name))
			}
		}
		if len(passed) > 0 {
			fmt.Fprintf(a.out, "%s  %s\n", a.paint("pass", "green"), strings.Join(passed, ", "))
		}
		for _, c := range h.Checks {
			switch c.Status {
			case driver.HealthWarning:
				fmt.Fprintf(a.out, "%s  %s: %s\n", a.paint("warn", "yellow"), c.Name, c.Detail)
			case driver.HealthFail:
				fmt.Fprintf(a.out, "%s  %s: %s\n", a.paint("fail", "red"), c.Name, c.Detail)
			}
		}
		if len(skipped) > 0 {
			fmt.Fprintf(a.out, "%s  %s\n", a.paint("skip", "gray"), strings.Join(skipped, ", "))
		}
	}
	if failed {
		return exitFailed, nil
	}
	return exitDone, nil
}

// diff dry-runs a write and prints the rows it would change. Nothing is
// kept: the dry run is rolled back.
func (a *cliApp) diff(ctx context.Context, raw []string) (int, error) {
	args, err := parseArgs(raw, []string{"f", "env", "limit"}, nil)
	if err != nil {
		return exitError, err
	}
	if len(args.pos) == 0 {
		return exitError, errors.New("name a connection")
	}
	sql, err := statement(args, 1)
	if err != nil {
		return exitError, err
	}
	sid, _, err := a.connect(ctx, args.pos[0], args.flags["env"])
	if err != nil {
		return exitError, err
	}
	defer a.mgr.Disconnect(context.Background(), sid)
	stmts := a.mgr.Classify(sid, sql)
	if len(stmts) != 1 || stmts[0].Kind != policy.KindWrite {
		return exitError, errors.New("rida diff dry-runs one INSERT, UPDATE or DELETE")
	}
	g, d, why, err := a.mgr.DryRunDiff(ctx, sid, sql)
	if err != nil {
		return exitError, err
	}
	if g.Blocked != "" && !g.DryRun {
		a.blocked(g)
		return exitBlocked, nil
	}
	limit := 50
	if v := args.flags["limit"]; v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 0 {
			return exitError, errors.New("--limit is a number of rows")
		}
	}
	a.printDiff(g, d, why, limit)
	if g.Blocked != "" {
		a.blocked(g)
		return exitBlocked, nil
	}
	return exitDone, nil
}

func (a *cliApp) blocked(g core.Gate) {
	fmt.Fprintf(a.out, "%s  %s\n", a.paint("blocked", "red"), g.Blocked)
	if g.Policy != "" {
		fmt.Fprintf(a.out, "Policy %s. It never ran", g.Policy)
		if g.DryRun {
			fmt.Fprint(a.out, "; its dry run was rolled back")
		}
		fmt.Fprintln(a.out, ".")
	}
}

// printDiff prints a dry run and up to limit of the rows it changed.
func (a *cliApp) printDiff(g core.Gate, d *core.RowDiff, why string, limit int) {
	fmt.Fprintf(a.out, "Dry run, rolled back. %s would change:\n", plural(int(g.Rows), "row"))
	if d == nil {
		if why != "" {
			fmt.Fprintf(a.out, "  %s\n", a.paint("Rida cannot show the rows: "+why, "gray"))
		}
		return
	}
	cell := func(v *string) string {
		if v == nil {
			return "NULL"
		}
		s := strings.ReplaceAll(*v, "\n", " ")
		if utf8.RuneCountInString(s) > maxCellWidth {
			s = string([]rune(s)[:maxCellWidth-1]) + "…"
		}
		return s
	}
	shown := 0
	for _, ch := range d.Changes {
		if shown == limit {
			break
		}
		shown++
		keys := make([]string, 0, len(d.Key))
		for _, k := range d.Key {
			keys = append(keys, ch.Key[k])
		}
		where := d.Table.Name + " " + strings.Join(keys, ",")
		switch ch.Kind {
		case driver.RowUpdate:
			for _, col := range d.Columns {
				if v, ok := ch.Values[col]; ok {
					fmt.Fprintf(a.out, "  %s  %s  %s → %s\n", where, col, a.paint(cell(ch.Original[col]), "red"), a.paint(cell(v), "green"))
				}
			}
		case driver.RowInsert:
			fmt.Fprintf(a.out, "  %s  %s\n", where, a.paint("inserted", "green"))
		case driver.RowDelete:
			fmt.Fprintf(a.out, "  %s  %s\n", where, a.paint("deleted", "red"))
		}
	}
	if rest := len(d.Changes) - shown; rest > 0 || !d.Complete {
		more := fmt.Sprintf("  … and %s more", plural(int(g.Rows)-shown, "row"))
		fmt.Fprintln(a.out, a.paint(more, "gray"))
	}
}

// apply runs writes and schema changes under the connection's policy, one
// statement at a time. One that needs approval is confirmed at a
// terminal, or else handed to Rida's Approvals.
func (a *cliApp) apply(ctx context.Context, raw []string) (int, error) {
	args, err := parseArgs(raw, []string{"f", "env", "reason"}, nil)
	if err != nil {
		return exitError, err
	}
	if len(args.pos) == 0 {
		return exitError, errors.New("name a connection")
	}
	sql, err := statement(args, 1)
	if err != nil {
		return exitError, err
	}
	if strings.TrimSpace(sql) == "" {
		return exitError, errors.New("there is no statement to run")
	}
	sid, c, err := a.connect(ctx, args.pos[0], args.flags["env"])
	if err != nil {
		return exitError, err
	}
	defer a.mgr.Disconnect(context.Background(), sid)
	stmts := a.mgr.Classify(sid, sql)
	if len(stmts) == 0 {
		return exitError, errors.New("there is no statement to run")
	}
	for i, st := range stmts {
		if len(stmts) > 1 {
			fmt.Fprintln(a.out, a.paint(fmt.Sprintf("-- %d of %d: %s", i+1, len(stmts), sqlLine(st.Text)), "gray"))
		}
		var code int
		switch st.Kind {
		case policy.KindRead:
			return exitError, errors.New("this statement only reads; use rida query")
		case policy.KindSchema, policy.KindMaintenance:
			code, err = a.applySchema(ctx, sid, c, st.Text, args.flags["reason"])
		default:
			code, err = a.applyWrite(ctx, sid, c, st.Text, args.flags["reason"])
		}
		if err != nil || code != exitDone {
			if len(stmts) > 1 && i+1 < len(stmts) {
				fmt.Fprintf(a.err, "The %s after it did not run.\n", plural(len(stmts)-i-1, "statement"))
			}
			return code, err
		}
	}
	return exitDone, nil
}

func (a *cliApp) applySchema(ctx context.Context, sid string, c store.Connection, sql, reason string) (int, error) {
	g, err := a.mgr.Gate(ctx, sid, sql, nil, nil)
	if err != nil {
		return exitError, err
	}
	if g.Policy != "" {
		fmt.Fprintf(a.out, "Checked against policy %s\n", g.Policy)
	}
	if g.Blocked != "" && !g.Review {
		a.recorder.recordBlocked(sid, cliRunBy, sql, g.Policy, g.Blocked)
		a.blocked(g)
		return exitBlocked, nil
	}
	if review, err := a.mgr.ReviewChange(ctx, sid, sql, driver.ChangeOptions{Production: c.Environment == store.EnvProduction}); err == nil {
		var parts []string
		worst := "green"
		for _, ch := range review.Checks {
			if len(parts) < 4 {
				parts = append(parts, strings.ToLower(ch.Name)+": "+lowerFirst(ch.Value))
			}
			if ch.Level == driver.LevelBad {
				worst = "red"
			} else if ch.Level == driver.LevelWarn && worst == "green" {
				worst = "yellow"
			}
		}
		if len(parts) > 0 {
			word := map[string]string{"green": "pass", "yellow": "warn", "red": "fail"}[worst]
			fmt.Fprintf(a.out, "%s  %s\n", a.paint(word, worst), strings.Join(parts, " · "))
		}
		if review.Blocked != "" {
			fmt.Fprintf(a.out, "%s  %s\n", a.paint("blocked", "red"), review.Blocked)
			return exitBlocked, nil
		}
	}
	if g.Review {
		fmt.Fprintf(a.out, "%s  %s\n", a.paint("hold", "yellow"), g.Blocked)
		return a.handOff(c, sql, reason, false)
	}
	started := time.Now()
	run, err := a.mgr.RunChange(ctx, sid, sql)
	a.recorder.recordRun(sid, cliRunBy, sql, started, 0, err)
	if err != nil {
		if run.Invalid != "" {
			fmt.Fprintf(a.err, "The build left the invalid index %s; drop it before trying again.\n", run.Invalid)
		}
		var pe *core.PolicyError
		if errors.As(err, &pe) {
			fmt.Fprintf(a.out, "%s  %s\n", a.paint("blocked", "red"), pe.Reason)
			return exitBlocked, nil
		}
		return exitError, err
	}
	fmt.Fprintf(a.out, "%s  done in %s\n", a.paint("ok", "green"), msText(time.Duration(run.Ms)*time.Millisecond))
	return exitDone, nil
}

func (a *cliApp) applyWrite(ctx context.Context, sid string, c store.Connection, sql, reason string) (int, error) {
	g, d, why, err := a.mgr.GateDiff(ctx, sid, sql)
	if err != nil {
		return exitError, err
	}
	if g.Policy != "" {
		fmt.Fprintf(a.out, "Checked against policy %s\n", g.Policy)
	}
	if g.Blocked != "" {
		a.recorder.recordBlocked(sid, cliRunBy, sql, g.Policy, g.Blocked)
		if g.DryRun {
			a.printDiff(g, d, why, 20)
		}
		a.blocked(g)
		return exitBlocked, nil
	}
	if g.Approval == "" {
		// The policy lets it commit at once.
		tag, started, err := a.runWrite(sid, sql)
		if err != nil {
			var pe *core.PolicyError
			if errors.As(err, &pe) {
				if !started {
					a.recorder.recordBlocked(sid, cliRunBy, sql, pe.Policy, pe.Reason)
				}
				fmt.Fprintf(a.out, "%s  %s\n", a.paint("blocked", "red"), pe.Reason)
				return exitBlocked, nil
			}
			return exitError, err
		}
		fmt.Fprintf(a.out, "%s  %s\n", a.paint("ok", "green"), tag)
		return exitDone, nil
	}
	a.printDiff(g, d, why, 20)
	fmt.Fprintf(a.out, "%s  writes on %s need approval (policy %s)\n", a.paint("hold", "yellow"), c.Name, g.Policy)
	if !a.tty {
		return a.handOff(c, sql, reason, true)
	}
	if !a.confirm(c) {
		fmt.Fprintln(a.out, "Not committed; nothing changed.")
		return exitWaiting, nil
	}
	started := time.Now()
	res, err := a.mgr.RunReviewed(ctx, sid, sql, g.Approval, d)
	entry := store.HistoryEntry{ID: newHistoryID(), RunBy: cliRunBy + ", approved at the terminal", SQL: sql, Rows: res.Rows, Tag: res.Tag, Policy: g.Policy, Write: true}
	if err == nil {
		entry.Undoable = keepCommit(a.recorder.commits, slog.New(slog.NewTextHandler(io.Discard, nil)), entry.ID, started, c, res.Diff)
	}
	a.recorder.add(sid, entry, started, err)
	if errors.Is(err, core.ErrReviewStale) {
		return exitError, errors.New("the rows it changes are not the ones shown any more, so nothing changed; run it again")
	}
	if err != nil {
		return exitError, err
	}
	fmt.Fprintf(a.out, "%s  committed: %s\n", a.paint("ok", "green"), res.Tag)
	if res.Diff != nil && len(res.Diff.Changes) > 0 {
		if f, err := keepDiffUndo(ctx, a.mgr, a.undoDir, sid, c, res.Diff, time.Now()); err != nil {
			fmt.Fprintf(a.err, "The undo script was not kept: %v\n", err)
		} else if f != "" {
			fmt.Fprintf(a.out, "Undo script: %s\n", f)
		}
	}
	return exitDone, nil
}

// confirm asks the person at the terminal to commit: on production, by
// typing the connection's name.
func (a *cliApp) confirm(c store.Connection) bool {
	r := bufio.NewReader(a.in)
	if c.Environment == store.EnvProduction {
		fmt.Fprintf(a.out, "Type %s to commit on production: ", c.Name)
		line, _ := r.ReadString('\n')
		return strings.TrimSpace(line) == c.Name
	}
	fmt.Fprintf(a.out, "Commit on %s? [y/N] ", c.Name)
	line, _ := r.ReadString('\n')
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes"
}

// runWrite runs a write the policy lets commit at once, and waits.
// started is false when it never started, and so is not in history.
func (a *cliApp) runWrite(sid, sql string) (tag string, started bool, err error) {
	qid, err := a.mgr.Run(sid, sql)
	if err != nil {
		return "", false, err
	}
	defer a.mgr.CloseQuery(qid)
	for {
		p, err := a.mgr.Progress(qid)
		if err != nil {
			return "", true, err
		}
		switch p.State {
		case core.StateDone:
			return p.Tag, true, nil
		case core.StateFailed, core.StateCancelled:
			return "", true, errors.New(p.Error)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// handOff puts a statement that needs approval in Rida's Approvals.
// atTerminal is true for a statement someone at a terminal may approve.
func (a *cliApp) handOff(c store.Connection, sql, reason string, atTerminal bool) (int, error) {
	if c.ID == "" {
		fmt.Fprintln(a.out, "This connection is not saved in Rida, so no review can be opened; nothing ran.")
		return exitWaiting, nil
	}
	if reason == "" {
		reason = "From the command line: " + sqlLine(sql)
	}
	id, err := handOff(a.socket, CLIRequest{ConnectionID: c.ID, SQL: sql, Reason: reason})
	if errors.Is(err, errNotRunning) {
		hint := "Open Rida and run it again."
		if atTerminal {
			hint = "Open Rida and run it again, or run it at a terminal to approve it there."
		}
		fmt.Fprintln(a.out, err.Error()+"; nothing ran. "+hint)
		return exitWaiting, nil
	}
	if err != nil {
		return exitError, err
	}
	fmt.Fprintf(a.out, "Review opened in Rida's Approvals: request %s. Nothing runs until it is approved there.\n", id)
	return exitWaiting, nil
}

// audit prints what ran and what agents asked for, newest first, as the
// Audit log lists it.
func (a *cliApp) audit(raw []string) (int, error) {
	args, err := parseArgs(raw, []string{"since", "by", "format", "limit", "search"}, []string{"writes", "blocked", "agents", "production"})
	if err != nil {
		return exitError, err
	}
	since := 24 * time.Hour
	if v := args.flags["since"]; v != "" {
		if since, err = parseSince(v); err != nil {
			return exitError, err
		}
	}
	limit := 100
	if v := args.flags["limit"]; v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 {
			return exitError, errors.New("--limit is a number of entries")
		}
	}
	f := AuditFilter{Since: time.Now().Add(-since), Show: AuditAll, Search: args.flags["search"]}
	for _, show := range []string{AuditWrites, AuditBlocked, AuditAgents, AuditProduction} {
		if args.flags[show] != "" {
			f.Show = show
		}
	}
	if len(args.pos) > 0 {
		all, err := a.conns.List()
		if err != nil {
			return exitError, err
		}
		i := slices.IndexFunc(all, func(c store.Connection) bool { return strings.EqualFold(c.Name, args.pos[0]) || c.ID == args.pos[0] })
		if i < 0 {
			return exitError, fmt.Errorf("no saved connection called %q", args.pos[0])
		}
		f.Connection = all[i].ID
	}
	entries, err := auditSource{history: a.history, approvals: a.approvals}.entries(f)
	if err != nil {
		return exitError, err
	}
	by := strings.ToLower(args.flags["by"])
	entries = slices.DeleteFunc(entries, func(e AuditEntry) bool { return !runBy(e, by) })
	if len(entries) > limit {
		entries = entries[:limit]
	}
	if args.flags["format"] == "json" {
		enc := json.NewEncoder(a.out)
		enc.SetIndent("", "  ")
		_ = enc.Encode(entries)
		return exitDone, nil
	}
	if args.flags["format"] == "csv" {
		return exitDone, auditCSV(a.out, entries)
	}
	tone := map[string]string{"ok": "green", "bad": "red", "wait": "yellow", "plain": "gray"}
	for _, e := range entries {
		who := e.Who
		if e.Via == "command line" {
			who += " (command line)"
		}
		outcome := fmt.Sprintf("%-24s", e.Outcome)
		fmt.Fprintf(a.out, "%s  %-16s  %-24s  %s  %s\n", e.At.Local().Format("2006-01-02 15:04"), e.Connection, who, a.paint(outcome, tone[e.Tone]), e.Action)
	}
	fmt.Fprintln(a.err, a.paint(plural(len(entries), "entry")+" since "+f.Since.Local().Format("2006-01-02 15:04"), "gray"))
	return exitDone, nil
}

// runBy says whether an entry matches --by: you, ai, agents, or a name.
func runBy(e AuditEntry, by string) bool {
	switch by {
	case "":
		return true
	case "you":
		return e.Who == "You"
	case "ai":
		return e.Who == "Ask Rida"
	case "agents", "agent":
		return e.Agent
	}
	return strings.Contains(strings.ToLower(e.Who), by)
}

// parseSince reads 24h, 7d or a date.
func parseSince(v string) (time.Duration, error) {
	if n, ok := strings.CutSuffix(v, "d"); ok {
		days, err := strconv.Atoi(n)
		if err == nil && days > 0 {
			return time.Duration(days) * 24 * time.Hour, nil
		}
	}
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return d, nil
	}
	if t, err := time.ParseInLocation("2006-01-02", v, time.Local); err == nil {
		return time.Since(t), nil
	}
	return 0, errors.New("--since is a duration such as 24h or 7d, or a date such as 2026-12-01")
}

// CommandLine is how to run Rida's command line, for Settings.
type CommandLine struct {
	// Command is Rida's executable, which the commands run as.
	Command string `json:"command"`
	// Install puts `rida` on the PATH, to paste in a terminal.
	Install string `json:"install"`
}

// CommandLine says where Rida's executable is and how to put it on the
// PATH.
func (s *SettingsService) CommandLine() CommandLine {
	exe, err := os.Executable()
	if err != nil {
		return CommandLine{Command: "rida"}
	}
	return CommandLine{Command: exe, Install: installCommand(runtime.GOOS, exe)}
}

// installCommand links exe as `rida` on the PATH, on goos.
func installCommand(goos, exe string) string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	switch goos {
	case "windows":
		return `setx PATH "%PATH%;` + filepath.Dir(exe) + `"`
	case "darwin":
		return "sudo mkdir -p /usr/local/bin && sudo ln -sf " + quote(exe) + " /usr/local/bin/rida"
	}
	return "mkdir -p ~/.local/bin && ln -sf " + quote(exe) + " ~/.local/bin/rida"
}

// sqlLine is a statement's first line that is not a comment, to list it.
func sqlLine(sql string) string {
	for _, line := range strings.Split(sql, "\n") {
		if t := strings.TrimSpace(line); t != "" && !strings.HasPrefix(t, "--") {
			return firstLine(t)
		}
	}
	return firstLine(sql)
}

func lowerFirst(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 || (len(s) > n && unicode.IsUpper(rune(s[n]))) {
		return s // an acronym such as MB keeps its case
	}
	return string(unicode.ToLower(r)) + s[n:]
}

// urlExamples are the URL schemes the registered engines read, as
// "postgres://".
func urlExamples() []string {
	var out []string
	for _, s := range driver.Schemes() {
		out = append(out, s+"://")
	}
	return out
}
