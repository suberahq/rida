package backup

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Job is one backup to take.
type Job struct {
	Tools    Tools
	Target   Target
	Password string
	Options  Options
	// Meta is recorded beside the backup; Run fills in the times, the
	// tool's version and what verifying found.
	Meta Meta
}

// Stage is what a running backup is doing.
type Stage string

const (
	StageDumping   Stage = "dumping"
	StageRoles     Stage = "roles"
	StageVerifying Stage = "verifying"
)

// Progress is how far a backup has got.
type Progress struct {
	Stage Stage `json:"stage"`
	// Bytes written so far.
	Bytes int64 `json:"bytes"`
	// Table is the table being dumped, as schema.name, when pg_dump says;
	// for a restore, the object being created.
	Table string `json:"table"`
	// Done and Total count a restore's items; Total is 0 when not known.
	Done  int `json:"done"`
	Total int `json:"total"`
}

// Result is a backup taken.
type Result struct {
	Info Info `json:"info"`
	// Warning says what went wrong besides, such as roles not saved.
	Warning string `json:"warning"`
}

// ErrCancelled is returned when the backup was stopped.
var ErrCancelled = errors.New("it was stopped")

// ErrExists is returned when the file is already there.
var ErrExists = errors.New("a backup with this name is already there; choose another name")

// Run takes the backup, reporting progress about twice a second. A
// backup stopped or failed leaves nothing behind.
func Run(ctx context.Context, j Job, progress func(Progress)) (Result, error) {
	o := j.Options
	if err := o.Check(); err != nil {
		return Result{}, err
	}
	if j.Tools.Dump.Path == "" {
		return Result{}, errors.New("pg_dump was not found on this computer")
	}
	path, err := o.Path()
	if err != nil {
		return Result{}, err
	}
	if _, err := os.Lstat(path); err == nil {
		return Result{}, ErrExists
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return Result{}, err
	}
	part := path + partSuffix
	_ = os.RemoveAll(part)
	env, err := Env(j.Target, j.Password)
	if err != nil {
		return Result{}, err
	}

	started := time.Now()
	args := append(DumpArgs(o, part), ConnArgs(j.Target)...)
	args = append(args, j.Target.Database)
	var table string
	var mu sync.Mutex
	err = run(ctx, j.Tools.Dump.Path, args, env, func(line string) {
		if t, ok := dumpingTable(line); ok {
			mu.Lock()
			table = t
			mu.Unlock()
		}
	}, func() {
		mu.Lock()
		t := table
		mu.Unlock()
		progress(Progress{Stage: StageDumping, Bytes: size(part), Table: t})
	})
	if err != nil {
		_ = os.RemoveAll(part)
		return Result{}, err
	}
	took := time.Since(started)

	var warning string
	m := j.Meta
	if o.Roles {
		progress(Progress{Stage: StageRoles, Bytes: size(part)})
		if w := dumpRoles(ctx, j, path, env); w != "" {
			warning = w
		} else {
			m.Roles = filepath.Base(RolesPath(path))
		}
		if ctx.Err() != nil {
			_ = os.RemoveAll(part)
			_ = os.Remove(RolesPath(path))
			return Result{}, ErrCancelled
		}
	}
	if err := os.Rename(part, path); err != nil {
		_ = os.RemoveAll(part)
		return Result{}, err
	}

	m.Taken = started.UTC()
	m.DurationMs = took.Milliseconds()
	m.Tool = j.Tools.Dump.Version
	m.Options = o
	if o.Verify {
		progress(Progress{Stage: StageVerifying, Bytes: size(path)})
		n, err := Verify(ctx, j.Tools, path, o.Format)
		switch {
		case ctx.Err() != nil:
			// Stopped while reading back: the backup itself is whole.
		case err != nil:
			m.Verified = VerifyFailed
			warning = "Reading the backup back failed: " + err.Error()
		default:
			m.Verified, m.Entries = VerifyPassed, n
		}
	}
	if err := WriteMeta(path, m); err != nil {
		warning = "The backup is saved, but Rida could not keep its notes beside it: " + err.Error()
	}
	info, err := Describe(path)
	if err != nil {
		return Result{}, err
	}
	return Result{Info: info, Warning: warning}, nil
}

func dumpRoles(ctx context.Context, j Job, path string, env []string) string {
	if j.Tools.DumpAll.Path == "" {
		return "Roles were not saved: pg_dumpall was not found beside pg_dump."
	}
	args := []string{"--roles-only", "--no-role-passwords", "--no-password", "--file=" + RolesPath(path)}
	args = append(args, ConnArgs(j.Target)...)
	args = append(args, "--database="+j.Target.Database)
	if err := run(ctx, j.Tools.DumpAll.Path, args, env, nil, nil); err != nil {
		_ = os.Remove(RolesPath(path))
		return "Roles were not saved: " + err.Error()
	}
	return ""
}

// run runs a tool, passing its stderr lines to onLine and calling tick
// twice a second. Its error is the tool's own last error lines.
func run(ctx context.Context, path string, args, env []string, onLine func(string), tick func()) error {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = env
	cmd.Stdout = io.Discard
	if runtime.GOOS != "windows" {
		// pg_dump stops its workers and closes its connections on an
		// interrupt; a kill would leave them to time out.
		cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
		cmd.WaitDelay = 10 * time.Second
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		if ctx.Err() != nil {
			return ErrCancelled
		}
		return err
	}
	var problems []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if onLine != nil {
				onLine(line)
			}
			if isProblem(line) {
				problems = append(problems, line)
				if len(problems) > 20 {
					problems = problems[1:]
				}
			}
		}
		_ = sc.Err() // a line too long to read; the exit status still tells
		_, _ = io.Copy(io.Discard, stderr)
	}()
	if tick != nil {
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
	loop:
		for {
			select {
			case <-done:
				break loop
			case <-t.C:
				tick()
			}
		}
	}
	<-done
	err = cmd.Wait()
	if ctx.Err() != nil {
		return ErrCancelled
	}
	if err != nil {
		if len(problems) == 0 {
			return fmt.Errorf("%s ended with %v", filepath.Base(path), err)
		}
		return errors.New(tidy(problems))
	}
	return nil
}

// isProblem picks the lines worth showing from a tool's stderr: errors
// and what follows them, not the --verbose chatter.
func isProblem(line string) bool {
	for _, p := range []string{"error:", "fatal:", "FATAL:", "ERROR:", "DETAIL:", "HINT:", "warning:", "connection to server"} {
		if strings.Contains(line, p) {
			return true
		}
	}
	return !strings.HasPrefix(line, "pg_") && strings.TrimSpace(line) != ""
}

// tidy turns "pg_dump: error: x" lines into one message.
func tidy(lines []string) string {
	var out []string
	for _, l := range lines {
		for _, p := range []string{"pg_dump: ", "pg_dumpall: ", "pg_restore: "} {
			l = strings.TrimPrefix(l, p)
		}
		l = strings.TrimPrefix(l, "error: ")
		l = strings.TrimSpace(l)
		if l != "" {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// dumpingTable reads `pg_dump: dumping contents of table "public.orders"`.
func dumpingTable(line string) (string, bool) {
	_, rest, ok := strings.Cut(line, "dumping contents of table ")
	if !ok {
		return "", false
	}
	return strings.Trim(rest, `"`), true
}

// size is a file's size, or the sum of a folder's.
func size(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	if st.IsDir() {
		return dirSize(path)
	}
	return st.Size()
}

// plainEnd is the last comment pg_dump writes in a script.
const plainEnd = "-- PostgreSQL database dump complete"

// Verify reads a backup back and counts what it holds. An archive is
// listed with pg_restore; a script is checked for the line pg_dump ends
// it with.
func Verify(ctx context.Context, t Tools, path string, f Format) (int, error) {
	if f == FormatPlain {
		return 0, verifyPlain(path)
	}
	if t.Restore.Path == "" {
		return 0, errors.New("pg_restore was not found beside pg_dump")
	}
	toc, err := ReadTOC(ctx, t, path)
	if err != nil {
		return 0, err
	}
	return len(toc), nil
}

func verifyPlain(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	const tail = 64 * 1024
	off := max(st.Size()-tail, 0)
	b := make([]byte, st.Size()-off)
	if _, err := f.ReadAt(b, off); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if !bytes.Contains(b, []byte(plainEnd)) {
		return errors.New("the script stops before its end")
	}
	return nil
}

// TOCEntry is one item of an archive's table of contents.
type TOCEntry struct {
	// ID is the entry's number in the archive.
	ID int `json:"id"`
	// Line is pg_restore's line for it, to pass back with --use-list.
	Line string `json:"line"`
	// Kind is such as "TABLE", "TABLE DATA", "INDEX" or "FUNCTION".
	Kind   string `json:"kind"`
	Schema string `json:"schema"`
	Name   string `json:"name"`
	Owner  string `json:"owner"`
	// Deps are the IDs of the entries it needs, when read with ReadDeps.
	Deps []int `json:"-"`
}

// ReadTOC reads an archive's table of contents with pg_restore --list.
func ReadTOC(ctx context.Context, t Tools, path string) ([]TOCEntry, error) {
	out, err := listArchive(ctx, t, path)
	if err != nil {
		return nil, err
	}
	return ParseTOC(out), nil
}

// listArchive is pg_restore --list's output for an archive.
func listArchive(ctx context.Context, t Tools, path string) (string, error) {
	cmd := exec.CommandContext(ctx, t.Restore.Path, "--list", path)
	cmd.Env = append(os.Environ(), "PGAPPNAME=rida-backup")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := tidy(strings.Split(strings.TrimSpace(stderr.String()), "\n")); msg != "" {
			return "", errors.New(msg)
		}
		return "", err
	}
	return string(out), nil
}

// ParseTOC reads pg_restore --list output. A line is
// "id; tableoid oid KIND schema name owner", where KIND can be two words.
func ParseTOC(out string) []TOCEntry {
	var toc []TOCEntry
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, ";") {
			continue
		}
		id, rest, ok := strings.Cut(line, "; ")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(id))
		if err != nil {
			continue
		}
		f := strings.Fields(rest)
		if len(f) < 3 {
			continue
		}
		f = f[2:] // tableoid, oid
		e := TOCEntry{ID: n, Line: line}
		for _, k := range multiWordKinds {
			n := strings.Count(k, " ") + 1
			if len(f) >= n && strings.Join(f[:n], " ") == k {
				e.Kind, f = k, f[n:]
				break
			}
		}
		if e.Kind == "" && len(f) > 0 {
			e.Kind, f = f[0], f[1:]
		}
		// schema name owner; schema is "-" for objects without one, and
		// the name can hold spaces, as for a function's arguments.
		if len(f) >= 1 {
			e.Schema = f[0]
			if e.Schema == "-" {
				e.Schema = ""
			}
		}
		if len(f) >= 3 {
			e.Name, e.Owner = strings.Join(f[1:len(f)-1], " "), f[len(f)-1]
		} else if len(f) == 2 {
			e.Name = f[1]
		}
		toc = append(toc, e)
	}
	return toc
}

// multiWordKinds are the kinds of more than one word, longest first.
var multiWordKinds = []string{
	"SEQUENCE OWNED BY", "MATERIALIZED VIEW DATA", "TEXT SEARCH CONFIGURATION", "TEXT SEARCH DICTIONARY",
	"TEXT SEARCH PARSER", "TEXT SEARCH TEMPLATE", "FOREIGN DATA WRAPPER", "LARGE OBJECTS",
	"TABLE DATA", "SEQUENCE SET", "FK CONSTRAINT", "DEFAULT ACL", "MATERIALIZED VIEW",
	"FOREIGN TABLE", "EVENT TRIGGER", "PUBLICATION TABLE", "ROW SECURITY",
	"DATABASE PROPERTIES", "BLOB DATA", "BLOB METADATA", "LARGE OBJECT", "USER MAPPING", "INDEX ATTACH",
	"TABLE ATTACH", "STATISTICS DATA", "PUBLICATION TABLES IN SCHEMA", "SEQUENCE OWNED",
}

func init() {
	slices.SortStableFunc(multiWordKinds, func(a, b string) int {
		return strings.Count(b, " ") - strings.Count(a, " ")
	})
}

// Free is the free space where dir is, or would be; false when it is
// not known.
func Free(dir string) (int64, bool) {
	for d := dir; ; {
		if _, err := os.Stat(d); err == nil {
			return freeSpace(d)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return 0, false
		}
		up := filepath.Dir(d)
		if up == d {
			return 0, false
		}
		d = up
	}
}
