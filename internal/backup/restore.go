package backup

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Into says where a restore goes.
type Into string

const (
	// IntoNew creates a database and restores into it; nothing that
	// exists is touched.
	IntoNew Into = "new"
	// IntoCurrent replaces the objects in the database connected to, in
	// one transaction.
	IntoCurrent Into = "current"
)

// RestoreOptions says what to restore, and where.
type RestoreOptions struct {
	// Path is the backup: a file, or a folder for the folder format.
	Path string `json:"path"`
	Into Into   `json:"into"`
	// Database is the new database's name; into the current database, its
	// name typed to confirm.
	Database string `json:"database"`
	// Skip are tables, as schema.name, left out, with what needs them.
	Skip []string `json:"skip"`
	// Data restores the rows; without it only the structure.
	Data bool `json:"data"`
	// Post restores indexes, constraints and triggers.
	Post bool `json:"post"`
	// Privileges restores owners and grants.
	Privileges bool `json:"privileges"`
	// Jobs is how many items a restore into a new database runs at once.
	Jobs int `json:"jobs"`
}

// Archive is what a backup holds, read without a server.
type Archive struct {
	Info Info `json:"info"`
	// DumpedFrom and DumpedBy are the versions of the server it was taken
	// from and of the pg_dump that took it, as "16.4".
	DumpedFrom string `json:"dumpedFrom"`
	DumpedBy   string `json:"dumpedBy"`
	// Entries is the table of contents; a SQL script has none.
	Entries []TOCEntry `json:"-"`
	// Tables are the tables it creates, in its order.
	Tables []ArchiveTable `json:"tables"`
	// Counts are how many it holds of each kind, as "TABLE": 7.
	Counts map[string]int `json:"counts"`
	// Roles are those it names, as owners or in grants.
	Roles      []string `json:"roles"`
	Extensions []string `json:"extensions"`
	Schemas    []string `json:"schemas"`
}

// ArchiveTable is a table in an archive.
type ArchiveTable struct {
	Schema string `json:"schema"`
	Name   string `json:"name"`
	// Data says its rows are in the archive.
	Data bool `json:"data"`
	// Rows and Bytes are estimates from when the backup was taken; -1 when
	// not known.
	Rows  int64 `json:"rows"`
	Bytes int64 `json:"bytes"`
}

// Key is the table as schema.name.
func (t ArchiveTable) Key() string { return t.Schema + "." + t.Name }

// MissingSchemas are the schemas the archive's objects are in that it
// does not create, as when it holds chosen tables only, less those in
// have. A new database has public already.
func MissingSchemas(entries []TOCEntry, have []string) []string {
	made := map[string]bool{"public": true}
	for _, e := range entries {
		if e.Kind == "SCHEMA" {
			made[e.Name] = true
		}
	}
	for _, h := range have {
		made[h] = true
	}
	var out []string
	for _, e := range entries {
		if e.Schema != "" && !made[e.Schema] && !slices.Contains(out, e.Schema) {
			out = append(out, e.Schema)
		}
	}
	return out
}

// quoteIdent quotes a name for SQL.
func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// schemaSQL creates schemas.
func schemaSQL(schemas []string) string {
	var b strings.Builder
	for i, s := range schemas {
		if i > 0 {
			b.WriteString(" ")
		}
		b.WriteString("CREATE SCHEMA IF NOT EXISTS " + quoteIdent(s) + ";")
	}
	return b.String()
}

// SchemaArgs are psql's arguments, without the connection, to create the
// schemas a restore needs first.
func SchemaArgs(database string, schemas []string) []string {
	return []string{"--dbname=" + dbArg(database), "--no-psqlrc", "--quiet", "--no-password", "--set=ON_ERROR_STOP=1", "--command=" + schemaSQL(schemas)}
}

var (
	dumpedFromRe = regexp.MustCompile(`(?m)Dumped from database version:? (\S+)`)
	dumpedByRe   = regexp.MustCompile(`(?m)Dumped by pg_dump version:? (\S+)`)
)

// ReadArchive reads what the backup at path holds. An archive is read with
// pg_restore; of a SQL script only the versions in its first lines are.
func ReadArchive(ctx context.Context, t Tools, path string) (Archive, error) {
	info, err := Describe(path)
	if err != nil {
		return Archive{}, err
	}
	a := Archive{Info: info, Counts: map[string]int{}, Tables: []ArchiveTable{}, Roles: []string{}, Extensions: []string{}, Schemas: []string{}}
	if info.Format == FormatPlain {
		head, err := readHead(path, 8*1024)
		if err != nil {
			return a, err
		}
		a.DumpedFrom, a.DumpedBy = firstMatch(dumpedFromRe, head), firstMatch(dumpedByRe, head)
		if !strings.Contains(head, "PostgreSQL database dump") {
			return a, errors.New("this file is not a pg_dump script")
		}
		return a, nil
	}
	if t.Restore.Path == "" {
		return a, errors.New("pg_restore was not found on this computer")
	}
	out, err := listArchive(ctx, t, path)
	if err != nil {
		return a, err
	}
	a.DumpedFrom, a.DumpedBy = firstMatch(dumpedFromRe, out), firstMatch(dumpedByRe, out)
	a.Entries = ParseTOC(out)
	grantees, err := readDeps(ctx, t, path, a.Entries)
	if err != nil {
		return a, err
	}

	stats := map[string]TableStat{}
	if info.Meta != nil {
		for _, s := range info.Meta.Tables {
			stats[s.Name] = s
		}
	}
	roles := map[string]bool{}
	for _, g := range grantees {
		roles[g] = true
	}
	withData := map[string]bool{}
	for _, e := range a.Entries {
		a.Counts[e.Kind]++
		if e.Owner != "" {
			roles[e.Owner] = true
		}
		switch e.Kind {
		case "TABLE DATA":
			withData[e.Schema+"."+e.Name] = true
		case "EXTENSION":
			a.Extensions = append(a.Extensions, e.Name)
		case "SCHEMA":
			a.Schemas = append(a.Schemas, e.Name)
		}
	}
	for _, e := range a.Entries {
		if e.Kind != "TABLE" {
			continue
		}
		tb := ArchiveTable{Schema: e.Schema, Name: e.Name, Rows: -1, Bytes: -1}
		tb.Data = withData[tb.Key()]
		if s, ok := stats[tb.Key()]; ok {
			tb.Rows, tb.Bytes = s.Rows, s.Bytes
		}
		a.Tables = append(a.Tables, tb)
	}
	for r := range roles {
		a.Roles = append(a.Roles, r)
	}
	slices.Sort(a.Roles)
	return a, nil
}

func readHead(path string, n int) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b := make([]byte, n)
	m, err := io.ReadFull(f, b)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return "", err
	}
	return string(b[:m]), nil
}

func firstMatch(re *regexp.Regexp, s string) string {
	if m := re.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
}

// readDeps fills in what each entry needs, from the headers of the script
// pg_restore writes for the archive's structure, and returns the roles
// named in its grants. No server is involved.
func readDeps(ctx context.Context, t Tools, path string, entries []TOCEntry) ([]string, error) {
	cmd := exec.CommandContext(ctx, t.Restore.Path, "--verbose", "--section=pre-data", "--section=post-data", "--file=-", path)
	cmd.Env = append(os.Environ(), "PGAPPNAME=rida-restore")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr strings.Builder
	cmd.Stderr = &limitWriter{w: &stderr, n: 64 * 1024}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	deps, grantees := ParseDeps(stdout)
	_, _ = io.Copy(io.Discard, stdout)
	if err := cmd.Wait(); err != nil {
		if msg := tidy(problemLines(stderr.String())); msg != "" {
			return nil, errors.New(msg)
		}
		return nil, err
	}
	for i := range entries {
		entries[i].Deps = deps[entries[i].ID]
	}
	return grantees, nil
}

// problemLines are the lines of a tool's stderr worth showing.
func problemLines(s string) []string {
	var out []string
	for l := range strings.SplitSeq(strings.TrimSpace(s), "\n") {
		if isProblem(l) {
			out = append(out, l)
		}
	}
	return out
}

type limitWriter struct {
	w io.Writer
	n int
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if l.n > 0 {
		k := min(len(p), l.n)
		_, _ = l.w.Write(p[:k])
		l.n -= k
	}
	return len(p), nil
}

var grantRe = regexp.MustCompile(`^GRANT .+ TO ((?:"(?:[^"]|"")*"|[^ ,;"]+)(?:, (?:"(?:[^"]|"")*"|[^ ,;"]+))*)(?: WITH GRANT OPTION)?(?: GRANTED BY .*)?;$`)

// ParseDeps reads the "-- TOC entry" and "-- Dependencies:" headers of a
// pg_restore --verbose script, and the roles its GRANTs name.
func ParseDeps(r io.Reader) (map[int][]int, []string) {
	deps := map[int][]int{}
	seen := map[string]bool{}
	var grantees []string
	br := bufio.NewReaderSize(r, 64*1024)
	cur := 0
	for {
		line, err := br.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		switch {
		case strings.HasPrefix(line, "-- TOC entry "):
			f := strings.Fields(strings.TrimPrefix(line, "-- TOC entry "))
			cur = 0
			if len(f) > 0 {
				cur, _ = strconv.Atoi(f[0])
			}
		case strings.HasPrefix(line, "-- Dependencies: ") && cur != 0:
			for _, d := range strings.Fields(strings.TrimPrefix(line, "-- Dependencies: ")) {
				if n, err := strconv.Atoi(d); err == nil && !slices.Contains(deps[cur], n) {
					deps[cur] = append(deps[cur], n)
				}
			}
		case strings.HasPrefix(line, "GRANT "):
			if m := grantRe.FindStringSubmatch(line); m != nil {
				for _, g := range splitRoles(m[1]) {
					if g != "PUBLIC" && !seen[g] {
						seen[g] = true
						grantees = append(grantees, g)
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	return deps, grantees
}

// splitRoles splits `a, "B c"` into a and B c.
func splitRoles(s string) []string {
	var out []string
	for {
		s = strings.TrimLeft(s, " ")
		if s == "" {
			return out
		}
		var r string
		if s[0] == '"' {
			var b strings.Builder
			i := 1
			for i < len(s) {
				if s[i] == '"' {
					if i+1 < len(s) && s[i+1] == '"' {
						b.WriteByte('"')
						i += 2
						continue
					}
					i++
					break
				}
				b.WriteByte(s[i])
				i++
			}
			r, s = b.String(), s[i:]
		} else {
			i := strings.IndexByte(s, ',')
			if i < 0 {
				i = len(s)
			}
			r, s = strings.TrimSpace(s[:i]), s[i:]
		}
		out = append(out, r)
		s = strings.TrimPrefix(strings.TrimLeft(s, " "), ",")
	}
}

// Existing is what the target database has already, for a restore into
// it; zero for a new database.
type Existing struct {
	Schemas    []string
	Extensions []string
}

// dataKinds are the entries in the data section.
var dataKinds = []string{"TABLE DATA", "SEQUENCE SET", "BLOB DATA", "BLOBS", "LARGE OBJECTS"}

// postKinds are the entries in the post-data section.
var postKinds = []string{
	"INDEX", "CONSTRAINT", "FK CONSTRAINT", "TRIGGER", "RULE", "EVENT TRIGGER", "INDEX ATTACH", "POLICY",
	"MATERIALIZED VIEW DATA", "PUBLICATION TABLE", "PUBLICATION TABLES IN SCHEMA", "STATISTICS",
}

// Chosen is what a restore runs from entries: all but the tables in skip
// and what needs them. Into an existing database it also leaves out the
// schemas and extensions there already, which a clean restore would
// otherwise try to drop. cut says whether anything was left out.
func Chosen(entries []TOCEntry, skip []string, have Existing) (chosen []TOCEntry, cut bool) {
	skipped := map[string]bool{}
	for _, s := range skip {
		skipped[s] = true
	}
	out := map[int]bool{}
	outNames := map[string]bool{}
	for _, e := range entries {
		if (e.Kind == "TABLE" || e.Kind == "TABLE DATA") && skipped[e.Schema+"."+e.Name] {
			out[e.ID] = true
		}
	}
	// What needs a table left out is left out too, and so on.
	for changed := len(out) > 0; changed; {
		changed = false
		for _, e := range entries {
			if out[e.ID] {
				continue
			}
			for _, d := range e.Deps {
				if out[d] {
					out[e.ID], changed = true, true
					break
				}
			}
		}
	}
	for _, e := range entries {
		if out[e.ID] && (e.Kind == "TABLE" || e.Kind == "SEQUENCE" || e.Kind == "MATERIALIZED VIEW") {
			outNames[e.Kind+" "+e.Schema+"."+e.Name] = true
		}
	}
	kept := map[int]bool{} // existing schemas and extensions, kept out
	for _, e := range entries {
		if (e.Kind == "SCHEMA" && slices.Contains(have.Schemas, e.Name)) ||
			(e.Kind == "EXTENSION" && slices.Contains(have.Extensions, e.Name)) {
			kept[e.ID] = true
		}
	}
	for _, e := range entries {
		key := e.Schema + "." + e.Name
		switch {
		case out[e.ID] || kept[e.ID]:
			cut = true
			continue
		// Data entries list no dependencies; they go with their object.
		case e.Kind == "TABLE DATA" && outNames["TABLE "+key],
			e.Kind == "SEQUENCE SET" && outNames["SEQUENCE "+key],
			e.Kind == "MATERIALIZED VIEW DATA" && outNames["MATERIALIZED VIEW "+key]:
			cut = true
			continue
		case e.Kind == "COMMENT" && slices.ContainsFunc(e.Deps, func(d int) bool { return kept[d] && isExtension(entries, d) }):
			// Commenting on an extension needs to own it.
			cut = true
			continue
		}
		chosen = append(chosen, e)
	}
	return chosen, cut
}

func isExtension(entries []TOCEntry, id int) bool {
	i := slices.IndexFunc(entries, func(e TOCEntry) bool { return e.ID == id })
	return i >= 0 && entries[i].Kind == "EXTENSION"
}

// Steps counts the entries of chosen a restore with o runs.
func Steps(chosen []TOCEntry, o RestoreOptions) int {
	n := 0
	for _, e := range chosen {
		switch {
		case slices.Contains(dataKinds, e.Kind):
			if o.Data {
				n++
			}
		case slices.Contains(postKinds, e.Kind):
			if o.Post {
				n++
			}
		default:
			n++
		}
	}
	return n
}

// UseList is the list file pg_restore --use-list reads.
func UseList(chosen []TOCEntry) string {
	var b strings.Builder
	for _, e := range chosen {
		b.WriteString(e.Line)
		b.WriteString("\n")
	}
	return b.String()
}

var newDBName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_$-]*$`)

// Check reports what is wrong with o for a restore into the database
// current, if anything.
func (o RestoreOptions) Check(current string) error {
	if strings.TrimSpace(o.Path) == "" {
		return errors.New("choose a backup to restore")
	}
	name := strings.TrimSpace(o.Database)
	switch o.Into {
	case IntoNew:
		switch {
		case name == "":
			return errors.New("name the new database")
		case len(name) > 63:
			return errors.New("a database name can be at most 63 bytes")
		case !newDBName.MatchString(name):
			return errors.New("use letters, digits, _ and - in the new database's name, starting with a letter")
		case name == current:
			return fmt.Errorf("%s is the current database; choose a new name", name)
		}
	case IntoCurrent:
		if name != current {
			return fmt.Errorf("type %s to restore into it", current)
		}
	default:
		return fmt.Errorf("unknown target %q", o.Into)
	}
	if o.Jobs < 0 || o.Jobs > 32 {
		return errors.New("use 1 to 32 parallel jobs")
	}
	return nil
}

// dbArg is a database name as --dbname and --maintenance-db take it: they
// read a name with = in it as connection settings.
func dbArg(name string) string {
	if !strings.Contains(name, "=") && !strings.HasPrefix(name, "postgres://") && !strings.HasPrefix(name, "postgresql://") {
		return name
	}
	return "dbname='" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(name) + "'"
}

// RestoreArgs are pg_restore's arguments, without the connection, to
// restore o from format; listFile is the --use-list file, if any.
func RestoreArgs(o RestoreOptions, listFile string) []string {
	args := []string{"--dbname=" + dbArg(strings.TrimSpace(o.Database))}
	if o.Into == IntoCurrent {
		// One transaction: if anything fails, nothing changes.
		args = append(args, "--clean", "--if-exists", "--single-transaction")
	} else if o.Jobs > 1 {
		args = append(args, "--jobs="+strconv.Itoa(o.Jobs))
	}
	switch {
	case !o.Data && !o.Post:
		args = append(args, "--section=pre-data")
	case !o.Data:
		args = append(args, "--section=pre-data", "--section=post-data")
	case !o.Post:
		args = append(args, "--section=pre-data", "--section=data")
	}
	if !o.Privileges {
		args = append(args, "--no-owner", "--no-privileges")
	}
	if listFile != "" {
		args = append(args, "--use-list="+listFile)
	}
	return append(args, "--verbose", "--no-password")
}

// PsqlArgs are psql's arguments, without the connection, to run a SQL
// script backup: in one transaction, stopping at the first error.
func PsqlArgs(o RestoreOptions) []string {
	return []string{
		"--dbname=" + dbArg(strings.TrimSpace(o.Database)), "--no-psqlrc", "--set=ON_ERROR_STOP=1",
		"--single-transaction", "--quiet", "--no-password", "--file=" + o.Path,
	}
}

// CreateArgs are createdb's arguments for the new database; it connects
// to current, which the user can reach, rather than to postgres.
func CreateArgs(t Target, current, name string) []string {
	args := append(ConnArgs(t), "--maintenance-db="+dbArg(current), "--no-password")
	return append(args, name)
}

// restoreWidth is how wide a restore's command is wrapped, to fit the
// side of the screen it is shown in.
const restoreWidth = 46

// ListFileShown is how the command shows the list of chosen objects,
// which Rida writes when it runs.
const ListFileShown = "chosen-objects.list"

// RestoreCommand is what a restore runs, as it can be pasted in a shell,
// without the password. cut says some objects are left out, by a list
// Rida writes; schemas are made first.
func RestoreCommand(t Target, o RestoreOptions, format Format, cut bool, schemas []string) string {
	var b strings.Builder
	drop := func(a string) bool {
		return a == "--verbose" || a == "--no-password" || a == "--quiet" || a == "--no-psqlrc"
	}
	if o.Into == IntoNew {
		args := slices.DeleteFunc(CreateArgs(t, t.Database, strings.TrimSpace(o.Database)), drop)
		wrapAt(&b, "createdb", args, restoreWidth)
		b.WriteString("\n")
	}
	if len(schemas) > 0 && format != FormatPlain {
		args := slices.DeleteFunc(SchemaArgs(strings.TrimSpace(o.Database), schemas), drop)
		wrapAt(&b, "psql", append(args, ConnArgs(t)...), restoreWidth)
		b.WriteString("\n")
	}
	if format == FormatPlain {
		args := slices.DeleteFunc(PsqlArgs(o), drop)
		wrapAt(&b, "psql", append(args, ConnArgs(t)...), restoreWidth)
		return b.String()
	}
	list := ""
	if cut {
		list = ListFileShown
	}
	args := slices.DeleteFunc(RestoreArgs(o, list), drop)
	args = append(args, ConnArgs(t)...)
	wrapAt(&b, "pg_restore", append(args, o.Path), restoreWidth)
	return b.String()
}

// Stages of a restore.
const (
	StageCreating  Stage = "creating"
	StageRestoring Stage = "restoring"
	StageCleaning  Stage = "cleaning"
)

// RestoreJob is one restore to run.
type RestoreJob struct {
	Tools Tools
	// Target is the database connected to; a new database is made beside it.
	Target   Target
	Password string
	Options  RestoreOptions
	Archive  Archive
	Existing Existing
	// ServerMajor is the server's major version.
	ServerMajor int
}

// RestoreResult is a restore that ran to its end.
type RestoreResult struct {
	// Errors counts the statements that failed and were skipped, in a
	// restore into a new database; Warning has what they said.
	Errors  int    `json:"errors"`
	Warning string `json:"warning"`
}

var ignoredRe = regexp.MustCompile(`errors ignored on restore: (\d+)`)

// Restore runs j. Into a new database, a restore stopped or failed drops
// the database it made; into the current one it runs in one transaction,
// so it changes all or nothing.
func Restore(ctx context.Context, j RestoreJob, progress func(Progress)) (RestoreResult, error) {
	o := j.Options
	if err := o.Check(j.Target.Database); err != nil {
		return RestoreResult{}, err
	}
	plain := j.Archive.Info.Format == FormatPlain
	switch {
	case plain && j.Tools.Psql.Path == "":
		return RestoreResult{}, errors.New("psql was not found on this computer; a SQL script restores with it")
	case !plain && j.Tools.Restore.Path == "":
		return RestoreResult{}, errors.New("pg_restore was not found on this computer")
	case o.Into == IntoNew && j.Tools.Createdb.Path == "":
		return RestoreResult{}, errors.New("createdb was not found beside pg_restore")
	}
	env, err := Env(j.Target, j.Password)
	if err != nil {
		return RestoreResult{}, err
	}
	env = setEnv(env, "PGAPPNAME", "rida-restore")
	if o.Into == IntoCurrent {
		// Wait at most this long for a table someone is using, then give
		// up, which rolls everything back, rather than wait unseen.
		env = addPGOptions(env, "-c lock_timeout=30s")
	}

	var (
		chosen []TOCEntry
		cut    bool
		list   string
	)
	if !plain {
		have := Existing{}
		if o.Into == IntoCurrent {
			have = j.Existing
		}
		chosen, cut = Chosen(j.Archive.Entries, o.Skip, have)
		if cut {
			f, err := os.CreateTemp("", "rida-restore-*.list")
			if err != nil {
				return RestoreResult{}, err
			}
			list = f.Name()
			defer os.Remove(list)
			_, werr := f.WriteString(UseList(chosen))
			if cerr := f.Close(); werr != nil || cerr != nil {
				return RestoreResult{}, errors.Join(werr, cerr)
			}
		}
	}

	name := strings.TrimSpace(o.Database)
	if o.Into == IntoNew {
		progress(Progress{Stage: StageCreating})
		if err := run(ctx, j.Tools.Createdb.Path, CreateArgs(j.Target, j.Target.Database, name), env, nil, nil); err != nil {
			return RestoreResult{}, err
		}
	}

	target := j.Target
	target.Database = name
	var made []string
	if !plain {
		have := []string(nil)
		if o.Into == IntoCurrent {
			have = j.Existing.Schemas
		}
		made = MissingSchemas(chosen, have)
	}
	if len(made) > 0 {
		if j.Tools.Psql.Path == "" {
			return RestoreResult{}, fmt.Errorf("psql was not found beside pg_restore; it makes the schemas the backup needs: %s", strings.Join(made, ", "))
		}
		progress(Progress{Stage: StageCreating})
		if err := run(ctx, j.Tools.Psql.Path, append(SchemaArgs(name, made), ConnArgs(target)...), env, nil, nil); err != nil {
			if o.Into == IntoNew {
				progress(Progress{Stage: StageCleaning})
				dropDatabase(j, env, name)
			}
			return RestoreResult{}, err
		}
	}
	total := Steps(chosen, o)
	var (
		mu      sync.Mutex
		done    int
		current string
		ignored int
	)
	onLine := func(line string) {
		mu.Lock()
		defer mu.Unlock()
		if m := ignoredRe.FindStringSubmatch(line); m != nil {
			ignored, _ = strconv.Atoi(m[1])
			return
		}
		for _, p := range []string{"pg_restore: creating ", "pg_restore: processing data for table ", "pg_restore: executing "} {
			if rest, ok := strings.CutPrefix(line, p); ok {
				done++
				current = strings.ReplaceAll(rest, `"`, "")
				if p == "pg_restore: processing data for table " {
					current = "data of " + current
				}
				return
			}
		}
	}
	tick := func() {
		mu.Lock()
		p := Progress{Stage: StageRestoring, Done: min(done, total), Total: total, Table: current}
		mu.Unlock()
		progress(p)
	}
	progress(Progress{Stage: StageRestoring, Total: total})
	var tool string
	var args []string
	if plain {
		tool, args = j.Tools.Psql.Path, append(PsqlArgs(o), ConnArgs(target)...)
	} else {
		tool = j.Tools.Restore.Path
		args = append(RestoreArgs(o, list), ConnArgs(target)...)
		args = append(args, o.Path)
	}
	err = run(ctx, tool, args, env, onLine, tick)
	mu.Lock()
	n := ignored
	mu.Unlock()
	if err != nil && n > 0 && ctx.Err() == nil && o.Into == IntoNew {
		return RestoreResult{Errors: n, Warning: err.Error()}, nil
	}
	if err != nil {
		progress(Progress{Stage: StageCleaning})
		if o.Into == IntoNew {
			dropDatabase(j, env, name)
		} else if len(made) > 0 {
			// The rest rolled back; the schemas made for it go too, if
			// nothing else is in them.
			dropSchemas(j, env, target, made)
		}
		return RestoreResult{}, err
	}
	return RestoreResult{}, nil
}

// dropSchemas drops empty schemas a failed restore made, best effort.
func dropSchemas(j RestoreJob, env []string, target Target, schemas []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sql := strings.ReplaceAll(schemaSQL(schemas), "CREATE SCHEMA IF NOT EXISTS", "DROP SCHEMA IF EXISTS")
	args := []string{"--dbname=" + dbArg(target.Database), "--no-psqlrc", "--quiet", "--no-password", "--command=" + sql}
	_ = run(ctx, j.Tools.Psql.Path, append(args, ConnArgs(target)...), env, nil, nil)
}

// dropDatabase drops the database a failed restore made, best effort.
func dropDatabase(j RestoreJob, env []string, name string) {
	if j.Tools.Dropdb.Path == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	args := append(ConnArgs(j.Target), "--if-exists", "--no-password", "--maintenance-db="+dbArg(j.Target.Database))
	if j.ServerMajor >= 13 {
		args = append(args, "--force") // a stopped pg_restore's connections may linger
	}
	_ = run(ctx, j.Tools.Dropdb.Path, append(args, name), env, nil, nil)
}

func setEnv(env []string, key, value string) []string {
	env = slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, key+"=") })
	return append(env, key+"="+value)
}

func addPGOptions(env []string, opt string) []string {
	for i, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PGOPTIONS="); ok {
			env[i] = "PGOPTIONS=" + strings.TrimSpace(v+" "+opt)
			return env
		}
	}
	return append(env, "PGOPTIONS="+opt)
}
