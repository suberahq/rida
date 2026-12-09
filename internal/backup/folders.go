package backup

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// layoutMark is written in the folder of backups once they are kept in a
// folder per connection.
const layoutMark = ".rida-by-connection"

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// move moves a backup and what Rida keeps beside it, its record and its
// roles, into dir under a name not taken there, and returns its new path.
// connection, when not empty, is recorded as the connection it is for.
func move(info Info, dir, connection string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	name := filepath.Base(info.Path)
	ext := filepath.Ext(name)
	if info.Format == FormatDirectory {
		ext = ""
	}
	stem := strings.TrimSuffix(name, ext)
	to := filepath.Join(dir, name)
	for n := 2; exists(to) || exists(MetaPath(to)) || exists(RolesPath(to)); n++ {
		to = filepath.Join(dir, stem+"-"+strconv.Itoa(n)+ext)
	}
	if err := os.Rename(info.Path, to); err != nil {
		return "", err
	}
	if exists(MetaPath(info.Path)) {
		if err := os.Rename(MetaPath(info.Path), MetaPath(to)); err != nil {
			return to, err
		}
	}
	if info.Meta == nil {
		return to, nil
	}
	m := *info.Meta
	if m.Roles != "" && exists(RolesPath(info.Path)) {
		if err := os.Rename(RolesPath(info.Path), RolesPath(to)); err != nil {
			return to, err
		}
		m.Roles = RolesPath(to)
		if !filepath.IsAbs(info.Meta.Roles) {
			m.Roles = filepath.Base(m.Roles)
		}
	}
	if connection != "" {
		m.Connection = connection
	}
	return to, WriteMeta(to, m)
}

// MoveAll moves every backup in src to dst, recording connection as the
// one they are for when it is not empty, and says how many moved.
func MoveAll(src, dst, connection string) (int, error) {
	list, err := List(src)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, info := range list {
		if _, err := move(info, dst, connection); err != nil {
			return n, err
		}
		n++
	}
	if filepath.Clean(src) != filepath.Clean(dst) {
		_ = os.Remove(src)
	}
	return n, nil
}

// Migrate moves backups kept in a folder per database, from before each
// connection had its own folder, into the folder of the connection each
// was taken on: folderFor's answer for the connection its record names.
// A backup Rida did not take stays where it is. It runs once; later calls
// do nothing. It says how many moved.
func Migrate(root string, folderFor func(connection string) string) (int, error) {
	if _, err := os.Stat(filepath.Join(root, layoutMark)); err == nil {
		return 0, nil
	}
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		list, err := List(filepath.Join(root, e.Name()))
		if err != nil {
			return n, err
		}
		for _, info := range list {
			if info.Meta == nil || info.Meta.Connection == "" {
				continue
			}
			folder := safeName(folderFor(info.Meta.Connection))
			if folder == e.Name() {
				continue
			}
			if _, err := move(info, filepath.Join(root, folder), ""); err != nil {
				return n, err
			}
			n++
		}
		_ = os.Remove(filepath.Join(root, e.Name()))
	}
	return n, os.WriteFile(filepath.Join(root, layoutMark), []byte("Backups are kept in a folder per connection.\n"), 0o644)
}
