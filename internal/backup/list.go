package backup

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	// metaSuffix ends the file Rida keeps beside a backup it took.
	metaSuffix = ".rida.json"
	// partSuffix ends a backup still being written.
	partSuffix = ".partial"
)

// Verified is what reading a backup back found.
type Verified string

const (
	VerifyNone   Verified = ""       // not read back
	VerifyPassed Verified = "passed" // it reads to the end
	VerifyFailed Verified = "failed"
)

// Meta is what Rida records beside a backup it took.
type Meta struct {
	Connection  string `json:"connection"`
	Environment string `json:"environment,omitempty"`
	Database    string `json:"database"`
	Host        string `json:"host,omitempty"`
	// Server and Tool are the server's and pg_dump's versions.
	Server string    `json:"server"`
	Tool   string    `json:"tool"`
	Taken  time.Time `json:"taken"`
	// DurationMs is how long pg_dump took, verifying not included.
	DurationMs int64 `json:"durationMs"`
	// DatabaseSize is the database's size on the server when it was taken.
	DatabaseSize int64   `json:"databaseSize"`
	Options      Options `json:"options"`
	// Roles is the file the roles went to, beside the backup; empty when
	// they were not saved.
	Roles    string   `json:"roles,omitempty"`
	Verified Verified `json:"verified,omitempty"`
	// Entries counts what the archive holds, when it was read back.
	Entries int `json:"entries,omitempty"`
	// Tables are the database's tables when it was taken, with the
	// server's estimates of their rows and sizes.
	Tables []TableStat `json:"tables,omitempty"`
}

// TableStat is a table's estimated rows and size, indexes included.
type TableStat struct {
	// Name is schema.name.
	Name  string `json:"name"`
	Rows  int64  `json:"rows"`
	Bytes int64  `json:"bytes"`
}

// Info is a backup found in a folder.
type Info struct {
	Path   string `json:"path"`
	Name   string `json:"name"`
	Format Format `json:"format"`
	// Size is the file's size, or the sum of a folder backup's files.
	Size int64 `json:"size"`
	// Taken is when it was taken, or the file's time when Rida did not
	// take it.
	Taken time.Time `json:"taken"`
	// Meta is nil for a backup Rida did not take.
	Meta *Meta `json:"meta"`
}

// MetaPath is where a backup's record is kept.
func MetaPath(path string) string { return path + metaSuffix }

// WriteMeta records m beside the backup at path.
func WriteMeta(path string, m Meta) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := MetaPath(path) + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, MetaPath(path))
}

// ReadMeta reads a backup's record; nil when there is none.
func ReadMeta(path string) (*Meta, error) {
	b, err := os.ReadFile(MetaPath(path))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m Meta
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// Describe reads what is known about the backup at path.
func Describe(path string) (Info, error) {
	st, err := os.Stat(path)
	if err != nil {
		return Info{}, err
	}
	info := Info{Path: path, Name: filepath.Base(path), Taken: st.ModTime().UTC()}
	m, _ := ReadMeta(path)
	switch {
	case st.IsDir():
		if _, err := os.Stat(filepath.Join(path, "toc.dat")); err != nil {
			return Info{}, errors.New("this folder is not a backup: it has no toc.dat")
		}
		info.Format = FormatDirectory
		info.Size = dirSize(path)
	case m != nil && m.Options.Format == FormatCopy:
		info.Format = FormatCopy
		info.Size = st.Size()
	default:
		info.Format = sniff(path)
		info.Size = st.Size()
	}
	if m != nil {
		info.Meta = m
		info.Taken = m.Taken
	}
	return info, nil
}

// sniff tells an archive from a script by its first bytes.
func sniff(path string) Format {
	f, err := os.Open(path)
	if err != nil {
		return FormatPlain
	}
	defer f.Close()
	head := make([]byte, 5)
	n, _ := f.Read(head)
	if n == 5 && string(head) == "PGDMP" {
		return FormatCustom
	}
	return FormatPlain
}

func dirSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// backupExts are the file endings listed as backups.
var backupExts = []string{".dump", ".backup", ".sql", ".pgdump"}

// List lists the backups in dir, newest first. A folder that does not
// exist yet holds none.
func List(dir string) ([]Info, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return []Info{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []Info{}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, partSuffix) || strings.HasSuffix(name, ".roles.sql") {
			continue
		}
		path := filepath.Join(dir, name)
		if e.IsDir() {
			if _, err := os.Stat(filepath.Join(path, "toc.dat")); err != nil {
				continue
			}
		} else if !slices.Contains(backupExts, strings.ToLower(filepath.Ext(name))) {
			// A copy an engine took ends as the engine's files do; its
			// record beside it says it is a backup.
			if _, err := os.Stat(MetaPath(path)); err != nil || strings.HasSuffix(name, metaSuffix) {
				continue
			}
		}
		info, err := Describe(path)
		if err != nil {
			continue
		}
		out = append(out, info)
	}
	slices.SortStableFunc(out, func(a, b Info) int { return b.Taken.Compare(a.Taken) })
	return out, nil
}
