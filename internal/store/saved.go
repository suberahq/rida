package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SavedQuery is a query kept as a plain .sql file, so a folder of them works
// with git. What it is called, says and takes is in "-- key: value" comment
// lines at the top of the file; the rest is the SQL:
//
//	-- name: Unpaid orders older than N days
//	-- connection: shop-prod
//	-- description: Orders still waiting for payment, newest first.
//	-- tags: orders, support
//	-- param: status = pending | payment_failed
//	-- param: days int = 7
//
//	SELECT … WHERE status = :status AND created_at < now() - :days * interval '1 day'
//
// The connection line ties the query to the connection it was written for,
// by name; it is listed only there. Whether it is a favorite and how it
// last ran are kept on this computer, not in the file.
type SavedQuery struct {
	// Path is the file, relative to the folder of saved queries, with "/"
	// between parts: "support/unpaid-orders.sql".
	Path string `json:"path"`
	// Folder is the directory Path is in; empty at the top.
	Folder string `json:"folder"`
	Name   string `json:"name"`
	// Connection is the connection the query is for, by name; empty in a
	// file written before queries were tied to one.
	Connection  string       `json:"connection"`
	Description string       `json:"description"`
	Tags        []string     `json:"tags"`
	Params      []SavedParam `json:"params"`
	SQL         string       `json:"sql"`
	Changed     time.Time    `json:"changed"`
	Favorite    bool         `json:"favorite"`
	LastRun     *SavedRun    `json:"lastRun"`
}

// SavedParam describes a :name parameter of a saved query.
type SavedParam struct {
	Name string `json:"name"`
	// Type is what the value is read as ("int", "date"); empty lets the
	// database decide.
	Type    string `json:"type"`
	Default string `json:"default"`
	// Choices, when there are any, are the values to pick from; the first
	// is the default.
	Choices []string `json:"choices"`
}

// SavedRun is how a saved query last ran. It holds no parameter values.
type SavedRun struct {
	At         time.Time `json:"at"`
	State      string    `json:"state"`
	Rows       int64     `json:"rows"`
	ElapsedMs  float64   `json:"elapsedMs"`
	Connection string    `json:"connection"`
}

// SavedList is every saved query and every folder, even empty ones.
type SavedList struct {
	// Dir is the folder of saved queries, as the user would write it.
	Dir     string       `json:"dir"`
	Queries []SavedQuery `json:"queries"`
	Folders []string     `json:"folders"`
}

// MaxSavedFile caps the size of a .sql file read or imported.
const MaxSavedFile = 1 << 20

var (
	ErrSavedName   = errors.New("a saved query needs a name")
	ErrSavedFolder = errors.New("folder names cannot start with a dot or leave the folder of saved queries")
	ErrSavedPath   = errors.New("no saved query at that path")
	ErrSavedLarge  = fmt.Errorf("the file is larger than %d KB", MaxSavedFile>>10)
)

// SavedQueries keeps saved queries as files under root, and favorites and
// last runs in a JSON file beside the app's other settings.
type SavedQueries struct {
	root  string
	shown string
	state string
	mu    sync.Mutex
}

// savedState is what is kept on this computer only, by query path.
type savedState struct {
	Favorites []string            `json:"favorites"`
	Runs      map[string]SavedRun `json:"runs"`
}

// NewSavedQueries keeps queries under root, shown to the user as shown, and
// their local state in stateDir.
func NewSavedQueries(root, shown, stateDir string) *SavedQueries {
	return &SavedQueries{root: root, shown: shown, state: filepath.Join(stateDir, "saved-queries.json")}
}

// DefaultQueriesDir is ~/rida/queries, and how to show it.
func DefaultQueriesDir() (dir, shown string, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", err
	}
	return filepath.Join(home, "rida", "queries"), "~/rida/queries", nil
}

// List reads every saved query. A missing folder has none.
func (s *SavedQueries) List() (SavedList, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := SavedList{Dir: s.shown, Queries: []SavedQuery{}, Folders: []string{}}
	st, err := s.loadState()
	if err != nil {
		return list, err
	}
	err = filepath.WalkDir(s.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && p == s.root {
				return fs.SkipAll
			}
			return err
		}
		rel, _ := filepath.Rel(s.root, p)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			list.Folders = append(list.Folders, rel)
			return nil
		}
		if !d.Type().IsRegular() || !strings.EqualFold(path.Ext(rel), ".sql") {
			return nil
		}
		q, err := s.read(rel, st)
		if err != nil {
			// One unreadable file does not hide the others.
			return nil
		}
		list.Queries = append(list.Queries, q)
		return nil
	})
	return list, err
}

// Get reads the saved query in rel.
func (s *SavedQueries) Get(rel string) (SavedQuery, error) {
	rel, err := s.cleanPath(rel)
	if err != nil {
		return SavedQuery{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.loadState()
	if err != nil {
		return SavedQuery{}, err
	}
	return s.read(rel, st)
}

func (s *SavedQueries) read(rel string, st savedState) (SavedQuery, error) {
	p := filepath.Join(s.root, filepath.FromSlash(rel))
	info, err := os.Stat(p)
	if err != nil {
		return SavedQuery{}, err
	}
	if info.Size() > MaxSavedFile {
		return SavedQuery{}, ErrSavedLarge
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return SavedQuery{}, err
	}
	q := ParseSaved(string(b))
	q.Path = rel
	q.Folder = folderOf(rel)
	if q.Name == "" {
		q.Name = strings.TrimSuffix(path.Base(rel), path.Ext(rel))
	}
	q.Changed = info.ModTime().UTC()
	q.Favorite = slices.Contains(st.Favorites, rel)
	if r, ok := st.Runs[rel]; ok {
		q.LastRun = &r
	}
	return q, nil
}

func folderOf(rel string) string {
	if d := path.Dir(rel); d != "." {
		return d
	}
	return ""
}

var headerLine = regexp.MustCompile(`(?i)^--\s*(name|connection|description|tags|param):[ \t]?(.*)$`)

// For reports whether q is listed on the connection named: the one its
// file names, or for a file that names none, the one it last ran on here.
// A query tied to neither is listed on every connection.
func (q SavedQuery) For(connection string) bool {
	c := q.Owner()
	return c == "" || connection == "" || strings.EqualFold(c, connection)
}

// Owner is the connection q is listed on; empty for every connection.
// A run records the connection as shown, "shop-prod · rida@db": the name
// is before the dot.
func (q SavedQuery) Owner() string {
	if q.Connection == "" && q.LastRun != nil {
		name, _, _ := strings.Cut(q.LastRun.Connection, " · ")
		return strings.TrimSpace(name)
	}
	return q.Connection
}

// ParseSaved reads a .sql file: its header lines, then the SQL.
func ParseSaved(text string) SavedQuery {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	q := SavedQuery{Tags: []string{}, Params: []SavedParam{}}
	lines := strings.SplitAfter(text, "\n")
	i := 0
	for ; i < len(lines); i++ {
		m := headerLine.FindStringSubmatch(strings.TrimRight(lines[i], "\n"))
		if m == nil {
			break
		}
		v := strings.TrimSpace(m[2])
		switch strings.ToLower(m[1]) {
		case "name":
			q.Name = v
		case "connection":
			q.Connection = v
		case "description":
			q.Description = strings.TrimSpace(q.Description + " " + v)
		case "tags":
			for _, t := range strings.Split(v, ",") {
				if t = strings.TrimSpace(t); t != "" && !slices.Contains(q.Tags, t) {
					q.Tags = append(q.Tags, t)
				}
			}
		case "param":
			if p, ok := parseParam(v); ok {
				q.Params = append(q.Params, p)
			}
		}
	}
	// One blank line parts the header from the SQL.
	if i > 0 && i < len(lines) && strings.TrimSpace(lines[i]) == "" {
		i++
	}
	q.SQL = strings.TrimRight(strings.Join(lines[i:], ""), "\n")
	return q
}

// parseParam reads "days int = 7" or "status = pending | payment_failed".
func parseParam(v string) (SavedParam, bool) {
	decl, value, hasValue := strings.Cut(v, "=")
	fields := strings.Fields(decl)
	if len(fields) == 0 {
		return SavedParam{}, false
	}
	p := SavedParam{Name: strings.TrimPrefix(fields[0], ":"), Type: strings.Join(fields[1:], " "), Choices: []string{}}
	if hasValue {
		parts := strings.Split(value, "|")
		for i := range parts {
			parts[i] = strings.TrimSpace(parts[i])
		}
		p.Default = parts[0]
		if len(parts) > 1 {
			p.Choices = parts
		}
	}
	return p, p.Name != ""
}

// FormatSaved writes q as a .sql file, header first.
func FormatSaved(q SavedQuery) string {
	var b strings.Builder
	line := func(k, v string) {
		if v = strings.TrimSpace(strings.ReplaceAll(v, "\n", " ")); v != "" {
			fmt.Fprintf(&b, "-- %s: %s\n", k, v)
		}
	}
	line("name", q.Name)
	line("connection", q.Connection)
	line("description", q.Description)
	line("tags", strings.Join(q.Tags, ", "))
	for _, p := range q.Params {
		decl := strings.TrimSpace(p.Name + " " + p.Type)
		switch {
		case len(p.Choices) > 1:
			decl += " = " + strings.Join(p.Choices, " | ")
		case p.Default != "":
			decl += " = " + p.Default
		}
		line("param", decl)
	}
	b.WriteString("\n")
	b.WriteString(strings.TrimRight(q.SQL, "\n"))
	b.WriteString("\n")
	return b.String()
}

// cleanFolder checks a folder named by the user: relative, inside root, and
// no part hidden.
func cleanFolder(folder string) (string, error) {
	folder = strings.TrimSpace(filepath.ToSlash(folder))
	if strings.HasPrefix(folder, "/") || filepath.IsAbs(folder) {
		return "", ErrSavedFolder
	}
	folder = strings.TrimRight(folder, "/")
	if folder == "" {
		return "", nil
	}
	if !filepath.IsLocal(filepath.FromSlash(folder)) {
		return "", ErrSavedFolder
	}
	for _, part := range strings.Split(folder, "/") {
		if part == "" || strings.HasPrefix(part, ".") {
			return "", ErrSavedFolder
		}
	}
	return path.Clean(folder), nil
}

// cleanPath checks the path of an existing saved query.
func (s *SavedQueries) cleanPath(rel string) (string, error) {
	folder, err := cleanFolder(folderOf(rel))
	if err != nil {
		return "", err
	}
	base := path.Base(rel)
	if rel == "" || strings.HasPrefix(base, ".") || !strings.EqualFold(path.Ext(base), ".sql") {
		return "", ErrSavedPath
	}
	return path.Join(folder, base), nil
}

var slugChars = regexp.MustCompile(`[^a-z0-9]+`)

// fileName is a file name for a query called name: "unpaid-orders-older-than-n-days.sql".
func fileName(name string) string {
	slug := strings.Trim(slugChars.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if len(slug) > 60 {
		slug = strings.TrimRight(slug[:60], "-")
	}
	if slug == "" {
		slug = "query"
	}
	return slug + ".sql"
}

// freePath is folder/base, or folder/base-2 and on if that is taken.
func (s *SavedQueries) freePath(folder, base string) string {
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for n := 1; ; n++ {
		name := base
		if n > 1 {
			name = stem + "-" + strconv.Itoa(n) + ext
		}
		rel := path.Join(folder, name)
		if _, err := os.Lstat(filepath.Join(s.root, filepath.FromSlash(rel))); errors.Is(err, fs.ErrNotExist) {
			return rel
		}
	}
}

// Save writes q. With oldPath empty it is a new file in q.Folder, named
// after q.Name; otherwise it replaces oldPath, moving it when q.Folder
// differs. The saved query is returned as read back.
func (s *SavedQueries) Save(q SavedQuery, oldPath string) (SavedQuery, error) {
	q.Name = strings.TrimSpace(q.Name)
	if q.Name == "" {
		return SavedQuery{}, ErrSavedName
	}
	folder, err := cleanFolder(q.Folder)
	if err != nil {
		return SavedQuery{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.loadState()
	if err != nil {
		return SavedQuery{}, err
	}
	var rel string
	if oldPath == "" {
		rel = s.freePath(folder, fileName(q.Name))
	} else {
		if oldPath, err = s.cleanPath(oldPath); err != nil {
			return SavedQuery{}, err
		}
		if _, err := os.Stat(filepath.Join(s.root, filepath.FromSlash(oldPath))); err != nil {
			return SavedQuery{}, ErrSavedPath
		}
		rel = oldPath
		if folderOf(oldPath) != folder {
			rel = s.freePath(folder, path.Base(oldPath))
		}
	}
	if err := s.write(rel, FormatSaved(q)); err != nil {
		return SavedQuery{}, err
	}
	if oldPath != "" && rel != oldPath {
		if err := os.Remove(filepath.Join(s.root, filepath.FromSlash(oldPath))); err != nil {
			return SavedQuery{}, err
		}
		st.rename(oldPath, rel)
		if err := s.saveState(st); err != nil {
			return SavedQuery{}, err
		}
	}
	return s.read(rel, st)
}

// write puts text in rel, through a temporary file so a crash leaves the old
// file or the new one.
func (s *SavedQueries) write(rel, text string) error {
	p := filepath.Join(s.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".rida-*.sql")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(text); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}

// Import adds a .sql file's text as a saved query in folder. Without a
// "-- name:" line it is named after fileName.
func (s *SavedQueries) Import(fileName, text, folder, connection string) (SavedQuery, error) {
	if len(text) > MaxSavedFile {
		return SavedQuery{}, ErrSavedLarge
	}
	q := ParseSaved(text)
	if q.Name == "" {
		base := path.Base(filepath.ToSlash(fileName))
		q.Name = strings.TrimSpace(strings.TrimSuffix(base, path.Ext(base)))
	}
	q.Folder = folder
	if q.Connection == "" {
		q.Connection = connection
	}
	return s.Save(q, "")
}

// RenameConnection ties the queries for the connection from to to
// instead, in their files and in the runs kept here, and says how many
// files changed.
func (s *SavedQueries) RenameConnection(from, to string) (int, error) {
	if from == "" || to == "" || from == to {
		return 0, nil
	}
	list, err := s.List()
	if err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, q := range list.Queries {
		if !strings.EqualFold(q.Connection, from) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.root, filepath.FromSlash(q.Path)))
		if err != nil {
			return n, err
		}
		p := ParseSaved(string(b))
		p.Connection = to
		if err := s.write(q.Path, FormatSaved(p)); err != nil {
			return n, err
		}
		n++
	}
	st, err := s.loadState()
	if err != nil {
		return n, err
	}
	changed := false
	for k, r := range st.Runs {
		if strings.EqualFold(r.Connection, from) {
			r.Connection = to
			st.Runs[k] = r
			changed = true
		}
	}
	if changed {
		return n, s.saveState(st)
	}
	return n, nil
}

// Delete removes a saved query's file and what is kept about it here.
func (s *SavedQueries) Delete(rel string) error {
	rel, err := s.cleanPath(rel)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(filepath.Join(s.root, filepath.FromSlash(rel))); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ErrSavedPath
		}
		return err
	}
	st, err := s.loadState()
	if err != nil {
		return err
	}
	st.rename(rel, "")
	return s.saveState(st)
}

// NewFolder makes a folder for saved queries.
func (s *SavedQueries) NewFolder(folder string) (string, error) {
	folder, err := cleanFolder(folder)
	if err != nil {
		return "", err
	}
	if folder == "" {
		return "", ErrSavedFolder
	}
	return folder, os.MkdirAll(filepath.Join(s.root, filepath.FromSlash(folder)), 0o755)
}

// SetFavorite marks or unmarks a saved query as a favorite.
func (s *SavedQueries) SetFavorite(rel string, on bool) error {
	rel, err := s.cleanPath(rel)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.loadState()
	if err != nil {
		return err
	}
	st.Favorites = slices.DeleteFunc(st.Favorites, func(f string) bool { return f == rel })
	if on {
		st.Favorites = append(st.Favorites, rel)
	}
	return s.saveState(st)
}

// RecordRun notes how a saved query last ran.
func (s *SavedQueries) RecordRun(rel string, r SavedRun) error {
	rel, err := s.cleanPath(rel)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.loadState()
	if err != nil {
		return err
	}
	st.Runs[rel] = r
	return s.saveState(st)
}

// rename moves what is kept about from to to; an empty to forgets it.
func (st *savedState) rename(from, to string) {
	for i, f := range st.Favorites {
		if f == from {
			st.Favorites[i] = to
		}
	}
	st.Favorites = slices.DeleteFunc(st.Favorites, func(f string) bool { return f == "" })
	if r, ok := st.Runs[from]; ok {
		delete(st.Runs, from)
		if to != "" {
			st.Runs[to] = r
		}
	}
}

func (s *SavedQueries) loadState() (savedState, error) {
	st := savedState{Runs: map[string]SavedRun{}}
	b, err := os.ReadFile(s.state)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		// A damaged file loses favorites and last runs, not the queries.
		return savedState{Runs: map[string]SavedRun{}}, nil
	}
	if st.Runs == nil {
		st.Runs = map[string]SavedRun{}
	}
	return st, nil
}

func (s *SavedQueries) saveState(st savedState) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.state), 0o700); err != nil {
		return err
	}
	tmp := s.state + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.state)
}
