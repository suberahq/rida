package backup

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Tool is a PostgreSQL client program found on this computer.
type Tool struct {
	Path    string `json:"path"`
	Version string `json:"version"` // such as "16.4"
	Major   int    `json:"major"`
}

// Tools are the programs backups and restores use, from one folder.
type Tools struct {
	Dump     Tool `json:"dump"`
	Restore  Tool `json:"restore"`
	DumpAll  Tool `json:"dumpAll"`
	Psql     Tool `json:"psql"`
	Createdb Tool `json:"createdb"`
	Dropdb   Tool `json:"dropdb"`
}

// Dirs are the folders searched for the tools, best first: RIDA_PG_BIN
// when set, then PATH, then where installers put them. An app started
// from the Dock does not see the shell's PATH, so the usual places are
// searched as well.
func Dirs() []string {
	var dirs []string
	if d := os.Getenv("RIDA_PG_BIN"); d != "" {
		dirs = append(dirs, d)
	}
	dirs = append(dirs, filepath.SplitList(os.Getenv("PATH"))...)
	globs := []string{}
	switch runtime.GOOS {
	case "darwin":
		dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin")
		globs = append(globs,
			"/opt/homebrew/opt/postgresql@*/bin",
			"/usr/local/opt/postgresql@*/bin",
			"/Applications/Postgres.app/Contents/Versions/*/bin",
			"/opt/homebrew/opt/libpq/bin",
			"/usr/local/opt/libpq/bin",
		)
	case "linux":
		dirs = append(dirs, "/usr/bin", "/usr/local/bin")
		globs = append(globs, "/usr/lib/postgresql/*/bin", "/usr/pgsql-*/bin")
	case "windows":
		globs = append(globs, `C:\Program Files\PostgreSQL\*\bin`)
	}
	for _, g := range globs {
		m, _ := filepath.Glob(g)
		dirs = append(dirs, m...)
	}
	var out []string
	seen := map[string]bool{}
	for _, d := range dirs {
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	return out
}

func exe(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// Find looks for pg_dump in dirs and returns the tools beside the one
// best suited to a server of major version server: the first new enough,
// or failing that the newest. Dump.Path is empty when there is none.
func Find(ctx context.Context, dirs []string, server int) Tools {
	var found []Tools
	for _, d := range dirs {
		p := filepath.Join(d, exe("pg_dump"))
		if st, err := os.Stat(p); err != nil || st.IsDir() {
			continue
		}
		dump, err := version(ctx, p)
		if err != nil {
			continue
		}
		t := Tools{Dump: dump}
		t.Restore, _ = version(ctx, filepath.Join(d, exe("pg_restore")))
		t.DumpAll, _ = version(ctx, filepath.Join(d, exe("pg_dumpall")))
		t.Psql, _ = version(ctx, filepath.Join(d, exe("psql")))
		t.Createdb, _ = version(ctx, filepath.Join(d, exe("createdb")))
		t.Dropdb, _ = version(ctx, filepath.Join(d, exe("dropdb")))
		found = append(found, t)
	}
	if len(found) == 0 {
		return Tools{}
	}
	for _, t := range found {
		if t.Dump.Major >= server {
			return t
		}
	}
	return slices.MaxFunc(found, func(a, b Tools) int { return a.Dump.Major - b.Dump.Major })
}

var versionRe = regexp.MustCompile(`\(PostgreSQL\)\s+(\d+)(?:\.(\d+))?`)

func version(ctx context.Context, path string) (Tool, error) {
	if _, err := os.Stat(path); err != nil {
		return Tool{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		return Tool{}, err
	}
	v, major, ok := ParseVersion(string(out))
	if !ok {
		return Tool{}, fmt.Errorf("unexpected version %q", strings.TrimSpace(string(out)))
	}
	return Tool{Path: path, Version: v, Major: major}, nil
}

// ParseVersion reads "pg_dump (PostgreSQL) 16.4 (Homebrew)".
func ParseVersion(s string) (v string, major int, ok bool) {
	m := versionRe.FindStringSubmatch(s)
	if m == nil {
		return "", 0, false
	}
	major, _ = strconv.Atoi(m[1])
	v = m[1]
	if m[2] != "" {
		v += "." + m[2]
	}
	return v, major, true
}

// ServerMajor is the major version in server_version_num, such as 160004.
func ServerMajor(num string) int {
	n, err := strconv.Atoi(strings.TrimSpace(num))
	if err != nil {
		return 0
	}
	return n / 10000 // 9.6 is 90600, read as 9
}

// TooOld says why tool cannot work with a server of major version server,
// or "" when it can. pg_dump refuses servers newer than itself.
func TooOld(name string, t Tool, server int) string {
	if t.Path == "" || server == 0 || t.Major >= server {
		return ""
	}
	return fmt.Sprintf("%s %s cannot work with a PostgreSQL %d server. Install the PostgreSQL %d client tools, or set RIDA_PG_BIN to their folder.",
		name, t.Version, server, server)
}
