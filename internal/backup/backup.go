// Package backup takes and lists PostgreSQL backups with the pg_dump and
// pg_restore found on this computer. The password reaches them through the
// environment of the process, never its arguments, so it is not in a
// command shown, copied or recorded.
package backup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Format is how pg_dump writes a backup.
type Format string

const (
	// FormatCustom is a compressed archive that restores selectively.
	FormatCustom Format = "custom"
	// FormatPlain is a readable SQL script.
	FormatPlain Format = "plain"
	// FormatDirectory is a folder of files that dumps and restores in parallel.
	FormatDirectory Format = "directory"
	// FormatCopy is a copy of the whole database in the engine's own
	// file format, which the engine takes and restores itself.
	FormatCopy Format = "copy"
)

// Ext is the file name ending for a format; a folder has none.
func (f Format) Ext() string {
	switch f {
	case FormatCustom:
		return ".dump"
	case FormatPlain:
		return ".sql"
	}
	return ""
}

// Jobs is how many tables a folder backup dumps at once.
const Jobs = 4

// Options says what a backup holds and where it goes.
type Options struct {
	// Tables limits the backup to these tables, as schema.name; none means
	// the whole database.
	Tables []string `json:"tables"`
	// Data keeps the rows; without it only the structure is saved.
	Data bool `json:"data"`
	// Post keeps indexes, constraints and triggers.
	Post bool `json:"post"`
	// Privileges keeps owners and grants.
	Privileges bool `json:"privileges"`
	// Roles also saves the server's roles, without passwords, to a file of
	// their own beside the backup.
	Roles  bool   `json:"roles"`
	Format Format `json:"format"`
	// ExcludeData are table patterns whose rows are left out; their
	// structure is still saved.
	ExcludeData []string `json:"excludeData"`
	// Dir is the folder the backup is written to; ~ is the home folder.
	Dir      string `json:"dir"`
	FileName string `json:"fileName"`
	// Verify reads the backup back once it is written.
	Verify bool `json:"verify"`
}

// Target is the database a tool connects to. It has no password.
type Target struct {
	Host     string
	Port     int
	Database string
	User     string
	// SSLMode is libpq's sslmode; empty leaves libpq's default.
	SSLMode string
	// Options are further libpq connection settings.
	Options map[string]string
}

var errNoFile = errors.New("give the backup a file name")

// Check reports what is wrong with o, if anything.
func (o Options) Check() error {
	switch o.Format {
	case FormatCustom, FormatPlain, FormatDirectory, FormatCopy:
	default:
		return fmt.Errorf("unknown format %q", o.Format)
	}
	name := strings.TrimSpace(o.FileName)
	switch {
	case name == "":
		return errNoFile
	case strings.ContainsAny(name, `/\`) || name == "." || name == "..":
		return errors.New("the file name cannot contain a folder")
	case strings.HasPrefix(name, "."):
		return errors.New("the file name cannot start with a dot")
	case strings.HasSuffix(name, metaSuffix) || strings.HasSuffix(name, partSuffix):
		return errors.New("that file name is kept for Rida's own files")
	}
	if strings.TrimSpace(o.Dir) == "" {
		return errors.New("choose a folder to save to")
	}
	for _, t := range o.Tables {
		if _, _, ok := splitTable(t); !ok {
			return fmt.Errorf("%q is not a schema.table name", t)
		}
	}
	return nil
}

// Path is where the backup is written, with ~ expanded.
func (o Options) Path() (string, error) {
	dir, err := ExpandHome(strings.TrimSpace(o.Dir))
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, strings.TrimSpace(o.FileName)), nil
}

// RolesPath is where the roles go when Roles is set.
func RolesPath(path string) string {
	return strings.TrimSuffix(path, filepath.Ext(path)) + ".roles.sql"
}

// ExpandHome replaces a leading ~ with the home folder.
func ExpandHome(p string) (string, error) {
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, strings.TrimPrefix(p, "~")), nil
}

// DumpArgs are pg_dump's arguments, without the connection, to write
// o to file.
func DumpArgs(o Options, file string) []string {
	args := []string{"--format=" + string(o.Format)}
	if o.Format == FormatDirectory {
		args = append(args, "--jobs="+strconv.Itoa(Jobs))
	}
	switch {
	case !o.Data && !o.Post:
		args = append(args, "--section=pre-data")
	case !o.Data:
		args = append(args, "--schema-only")
	case !o.Post:
		args = append(args, "--section=pre-data", "--section=data")
	}
	if !o.Privileges {
		args = append(args, "--no-owner", "--no-privileges")
	}
	for _, t := range o.Tables {
		args = append(args, "--table="+tablePattern(t))
	}
	if o.Data {
		for _, p := range o.ExcludeData {
			if p = strings.TrimSpace(p); p != "" {
				args = append(args, "--exclude-table-data="+p)
			}
		}
	}
	return append(args, "--verbose", "--no-password", "--file="+file)
}

// ConnArgs are the arguments that pick the server and database.
func ConnArgs(t Target) []string {
	var args []string
	if t.Host != "" {
		args = append(args, "--host="+t.Host)
	}
	if t.Port != 0 && t.Port != 5432 {
		args = append(args, "--port="+strconv.Itoa(t.Port))
	}
	if t.User != "" {
		args = append(args, "--username="+t.User)
	}
	return args
}

// libpqEnv maps connection settings to the variables libpq reads.
var libpqEnv = map[string]string{
	"sslmode":              "PGSSLMODE",
	"sslcert":              "PGSSLCERT",
	"sslkey":               "PGSSLKEY",
	"sslrootcert":          "PGSSLROOTCERT",
	"sslcrl":               "PGSSLCRL",
	"sslnegotiation":       "PGSSLNEGOTIATION",
	"sslsni":               "PGSSLSNI",
	"connect_timeout":      "PGCONNECT_TIMEOUT",
	"options":              "PGOPTIONS",
	"target_session_attrs": "PGTARGETSESSIONATTRS",
	"gssencmode":           "PGGSSENCMODE",
	"channel_binding":      "PGCHANNELBINDING",
	"require_auth":         "PGREQUIREAUTH",
	"krbsrvname":           "PGKRBSRVNAME",
	"hostaddr":             "PGHOSTADDR",
	"load_balance_hosts":   "PGLOADBALANCEHOSTS",
	"passfile":             "PGPASSFILE",
	"service":              "PGSERVICE",
}

// Env is the environment a tool runs with: this process's, less any
// PG variables that could point it elsewhere, plus the target's settings
// and the password.
func Env(t Target, password string) ([]string, error) {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PG") {
			env = append(env, kv)
		}
	}
	env = append(env, "PGAPPNAME=rida-backup", "PGCONNECT_TIMEOUT=15")
	if t.SSLMode != "" {
		env = append(env, "PGSSLMODE="+t.SSLMode)
	}
	keys := make([]string, 0, len(t.Options))
	for k := range t.Options {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if k == "password" || k == "application_name" {
			continue
		}
		name, ok := libpqEnv[k]
		if !ok {
			return nil, fmt.Errorf("pg_dump cannot take the connection setting %s", k)
		}
		env = append(env, name+"="+t.Options[k])
	}
	if password != "" {
		env = append(env, "PGPASSWORD="+password)
	}
	return env, nil
}

// Command is the command that takes the backup, as it can be pasted in a
// shell. It has no password: run by hand, it asks for one.
func Command(tool string, t Target, o Options) string {
	file := strings.TrimSpace(o.FileName)
	if o.Format == "" {
		o.Format = FormatCustom
	}
	args := DumpArgs(o, file)
	args = slices.DeleteFunc(args, func(a string) bool { return a == "--verbose" || a == "--no-password" })
	args = append(args, ConnArgs(t)...)
	var b strings.Builder
	wrap(&b, tool, append(args, t.Database))
	if o.Roles {
		roles := append([]string{"--roles-only", "--no-role-passwords"}, ConnArgs(t)...)
		b.WriteString("\n")
		wrap(&b, strings.Replace(tool, "pg_dump", "pg_dumpall", 1), append(roles, "--file="+filepath.Base(RolesPath(file))))
	}
	return b.String()
}

// wrap writes a command, breaking lines with a backslash before 68 columns,
// so it fits where it is shown.
func wrap(b *strings.Builder, tool string, args []string) { wrapAt(b, tool, args, 68) }

// wrapAt is wrap at width columns; an argument longer than that has a
// line of its own.
func wrapAt(b *strings.Builder, tool string, args []string, width int) {
	b.WriteString(tool)
	line := len(tool)
	for _, a := range args {
		q := ShellQuote(a)
		if line+1+len(q) > width-2 {
			b.WriteString(" \\\n ")
			line = 1
		}
		b.WriteString(" ")
		b.WriteString(q)
		line += 1 + len(q)
	}
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// ShellQuote quotes s for a POSIX shell when it needs it.
func ShellQuote(s string) string {
	if s != "" && shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

var plainIdent = regexp.MustCompile(`^[a-z_][a-z0-9_$]*$`)

// tablePattern is a pg_dump pattern matching exactly one table.
func tablePattern(t string) string {
	schema, name, _ := splitTable(t)
	return identPattern(schema) + "." + identPattern(name)
}

func identPattern(s string) string {
	if plainIdent.MatchString(s) {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// splitTable splits schema.name at its first dot.
func splitTable(t string) (schema, name string, ok bool) {
	schema, name, ok = strings.Cut(t, ".")
	return schema, name, ok && schema != "" && name != ""
}

// DefaultFileName is a file name for a backup of database taken now.
func DefaultFileName(database string, f Format, stamp string) string {
	return safeName(database) + "_" + stamp + f.Ext()
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

func safeName(s string) string {
	s = unsafeName.ReplaceAllString(s, "_")
	if s == "" || s == "." || s == ".." {
		return "database"
	}
	return s
}

// Root is the folder that holds a folder of backups per connection, and
// how it is shown.
func Root() (dir, shown string, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", err
	}
	return filepath.Join(home, "rida", "backups"), "~/rida/backups", nil
}

// DefaultDir is the folder a connection's backups go to, by its folder
// name, and how it is shown.
func DefaultDir(folder string) (dir, shown string, err error) {
	root, shown, err := Root()
	if err != nil {
		return "", "", err
	}
	name := safeName(folder)
	return filepath.Join(root, name), shown + "/" + name, nil
}
