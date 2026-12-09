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
// Each connection has its own folder of saved queries, named after it:
// ~/rida/queries/shop-prod/. A query is listed only on the connection whose
// folder it is in; the connection line repeats the name for whoever reads
// the file. Whether it is a favorite and how it last ran are kept on this
// computer, not in the file.
type SavedQuery struct {
	// Path is the file, relative to the connection's folder of saved
	// queries, with "/" between parts: "support/unpaid-orders.sql".
	Path string `json:"path"`
	// Folder is the directory Path is in; empty at the top.
	Folder string `json:"folder"`
	Name   string `json:"name"`
	// Connection is the connection the query is for, by name: the one
	// whose folder it is in.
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

// SavedQueries keeps saved queries as files under root, a folder per
// connection, and favorites and last runs in a JSON file beside the app's
// other settings. Its methods work in one connection's folder: the one
// For returns.
type SavedQueries struct {
	root  string
	shown string
	state string
	// sub is the connection's folder under root, and conn its name.
	sub  string
	conn string
	mu   *sync.Mutex
}

// savedState is what is kept on this computer only, by query path under
// root: "shop-prod/support/unpaid-orders.sql".
type savedState struct {
	Favorites []string            `json:"favorites"`
	Runs      map[string]SavedRun `json:"runs"`
	// Layout is 2 once the queries are kept in a folder per connection.
	Layout int `json:"layout,omitempty"`
}

// NewSavedQueries keeps queries under root, shown to the user as shown, and
// their local state in stateDir.
func NewSavedQueries(root, shown, stateDir string) *SavedQueries {
	return &SavedQueries{root: root, shown: shown, state: filepath.Join(stateDir, "saved-queries.json"), mu: &sync.Mutex{}}
}

// For is the saved queries of the connection named, in its own folder. An
// empty name is the folder of queries tied to no connection.
func (s *SavedQueries) For(connection string) *SavedQueries {
	v := *s
	v.conn = strings.TrimSpace(connection)
	v.sub = ConnectionFolder(v.conn)
	return &v
}

// UnassignedFolder holds queries and boards tied to no connection, from
// before each connection had its own folder.
const UnassignedFolder = "_unassigned"

var unsafeName = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]+`)

// ConnectionFolder is the folder name for a connection's saved queries and
// boards: its name, without what a file system refuses.
func ConnectionFolder(name string) string {
	f := strings.Trim(unsafeName.ReplaceAllString(strings.TrimSpace(name), "-"), " .-")
	if f == "" || strings.EqualFold(f, UnassignedFolder) {
		return UnassignedFolder
	}
	return f
}

// Dir is how to show the connection's folder.
func (s *SavedQueries) Dir() string { return path.Join(s.shown, s.sub) }

// dir is the connection's folder.
func (s *SavedQueries) dir() string { return filepath.Join(s.root, s.sub) }

// file is rel's file in the connection's folder.
func (s *SavedQueries) file(rel string) string {
	return filepath.Join(s.dir(), filepath.FromSlash(rel))
}

// key is what rel is kept under in the local state.
func (s *SavedQueries) key(rel string) string { return path.Join(s.sub, rel) }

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
	list := SavedList{Dir: s.Dir(), Queries: []SavedQuery{}, Folders: []string{}}
	st, err := s.loadState()
	if err != nil {
		return list, err
	}
	err = filepath.WalkDir(s.dir(), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && p == s.dir() {
				return fs.SkipAll
			}
			return err
		}
		rel, _ := filepath.Rel(s.dir(), p)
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
	p := s.file(rel)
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
	q.Favorite = slices.Contains(st.Favorites, s.key(rel))
	if r, ok := st.Runs[s.key(rel)]; ok {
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

// Owner is the connection q was for before each connection had its own
// folder: the one its file names, or the one it last ran on here.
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
		if _, err := os.Lstat(s.file(rel)); errors.Is(err, fs.ErrNotExist) {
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
	if s.conn != "" {
		q.Connection = s.conn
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
		if _, err := os.Stat(s.file(oldPath)); err != nil {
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
		if err := os.Remove(s.file(oldPath)); err != nil {
			return SavedQuery{}, err
		}
		st.rename(s.key(oldPath), s.key(rel))
		if err := s.saveState(st); err != nil {
			return SavedQuery{}, err
		}
	}
	return s.read(rel, st)
}

// write puts text in rel, through a temporary file so a crash leaves the old
// file or the new one.
func (s *SavedQueries) write(rel, text string) error {
	p := s.file(rel)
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
func (s *SavedQueries) Import(fileName, text, folder string) (SavedQuery, error) {
	if len(text) > MaxSavedFile {
		return SavedQuery{}, ErrSavedLarge
	}
	q := ParseSaved(text)
	if q.Name == "" {
		base := path.Base(filepath.ToSlash(fileName))
		q.Name = strings.TrimSpace(strings.TrimSuffix(base, path.Ext(base)))
	}
	q.Folder = folder
	return s.Save(q, "")
}

// RenameConnection moves the folder of the connection from to the name
// to, naming it in each file, and moves what is kept here about them. It
// says how many files moved.
func (s *SavedQueries) RenameConnection(from, to string) (int, error) {
	if from == "" || to == "" || from == to {
		return 0, nil
	}
	n, err := s.renameFolder(s.For(from), s.For(to))
	if err != nil {
		return n, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.loadState()
	if err != nil {
		return n, err
	}
	for k, r := range st.Runs {
		if strings.EqualFold(r.Connection, from) || strings.HasPrefix(r.Connection, from+" · ") {
			r.Connection = to + r.Connection[len(from):]
			st.Runs[k] = r
		}
	}
	return n, s.saveState(st)
}

// renameFolder moves the queries in src's folder to dst's, naming dst's
// connection in each file, and says how many moved.
func (s *SavedQueries) renameFolder(src, dst *SavedQueries) (int, error) {
	list, err := src.List()
	if err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.loadState()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, q := range list.Queries {
		b, err := os.ReadFile(src.file(q.Path))
		if err != nil {
			return n, err
		}
		p := ParseSaved(string(b))
		p.Connection = dst.conn
		rel := q.Path
		if src.sub != dst.sub {
			rel = dst.freePath(q.Folder, path.Base(q.Path))
		}
		if err := dst.write(rel, FormatSaved(p)); err != nil {
			return n, err
		}
		if src.sub != dst.sub {
			if err := os.Remove(src.file(q.Path)); err != nil {
				return n, err
			}
			st.rename(src.key(q.Path), dst.key(rel))
		}
		n++
	}
	if src.sub != dst.sub {
		// Folders with no query go along, so empty ones are kept.
		for _, f := range list.Folders {
			_ = os.MkdirAll(dst.file(f), 0o755)
		}
		removeEmptyDirs(src.dir())
	}
	return n, s.saveState(st)
}

// removeEmptyDirs removes dir and the folders under it that hold no file.
func removeEmptyDirs(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			removeEmptyDirs(filepath.Join(dir, e.Name()))
		}
	}
	_ = os.Remove(dir)
}

// Delete removes a saved query's file and what is kept about it here.
func (s *SavedQueries) Delete(rel string) error {
	rel, err := s.cleanPath(rel)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(s.file(rel)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ErrSavedPath
		}
		return err
	}
	st, err := s.loadState()
	if err != nil {
		return err
	}
	st.rename(s.key(rel), "")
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
	return folder, os.MkdirAll(s.file(folder), 0o755)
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
	key := s.key(rel)
	st.Favorites = slices.DeleteFunc(st.Favorites, func(f string) bool { return f == key })
	if on {
		st.Favorites = append(st.Favorites, key)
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
	st.Runs[s.key(rel)] = r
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

// Migrate moves queries kept before each connection had its own folder
// into the folder of the connection each is for: the one its file names,
// or the one it last ran on here. A query for none goes to the
// UnassignedFolder. It runs once; later calls do nothing. It returns the
// connection each moved query was for, by its old path.
func (s *SavedQueries) Migrate() (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	owners := map[string]string{}
	st, err := s.loadState()
	if err != nil || st.Layout >= 2 {
		return owners, err
	}
	stage := filepath.Join(s.root, ".rida-moving")
	var files, folders []string
	err = filepath.WalkDir(s.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && p == s.root {
				return fs.SkipAll
			}
			return err
		}
		rel, _ := filepath.Rel(s.root, p)
		rel = filepath.ToSlash(rel)
		switch {
		case rel == ".":
		case strings.HasPrefix(d.Name(), "."):
			if d.IsDir() {
				return fs.SkipDir
			}
		case d.IsDir():
			folders = append(folders, rel)
		case d.Type().IsRegular() && strings.EqualFold(path.Ext(rel), ".sql"):
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		return owners, err
	}
	// First every file goes under a hidden folder, by connection, so no
	// file lands on one not moved yet; then each connection's folder
	// takes its place.
	for _, rel := range files {
		q := SavedQuery{}
		if b, err := os.ReadFile(filepath.Join(s.root, filepath.FromSlash(rel))); err == nil && len(b) <= MaxSavedFile {
			q = ParseSaved(string(b))
		}
		if r, ok := st.Runs[rel]; ok {
			q.LastRun = &r
		}
		owner := q.Owner()
		owners[rel] = owner
		sub := ConnectionFolder(owner)
		to := filepath.Join(stage, sub, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return owners, err
		}
		if err := os.Rename(filepath.Join(s.root, filepath.FromSlash(rel)), to); err != nil {
			return owners, err
		}
	}
	moved := map[string]string{}
	subs, err := os.ReadDir(stage)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return owners, err
	}
	for _, sub := range subs {
		v := *s
		v.sub = sub.Name()
		err := filepath.WalkDir(filepath.Join(stage, sub.Name()), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(filepath.Join(stage, sub.Name()), p)
			rel = filepath.ToSlash(rel)
			dst := v.freePath(folderOf(rel), path.Base(rel))
			if err := os.MkdirAll(filepath.Dir(v.file(dst)), 0o755); err != nil {
				return err
			}
			if err := os.Rename(p, v.file(dst)); err != nil {
				return err
			}
			moved[rel] = v.key(dst)
			return nil
		})
		if err != nil {
			return owners, err
		}
	}
	_ = os.RemoveAll(stage)
	// Folders the user made are kept where their queries went; those left
	// empty go.
	for i := len(folders) - 1; i >= 0; i-- {
		_ = os.Remove(filepath.Join(s.root, filepath.FromSlash(folders[i])))
	}
	next := savedState{Runs: map[string]SavedRun{}, Layout: 2}
	for _, f := range st.Favorites {
		if k, ok := moved[f]; ok {
			next.Favorites = append(next.Favorites, k)
		}
	}
	for k, r := range st.Runs {
		if to, ok := moved[k]; ok {
			next.Runs[to] = r
		}
	}
	return owners, s.saveState(next)
}

// Unassigned counts the queries tied to no connection.
func (s *SavedQueries) Unassigned() int {
	list, err := s.For("").List()
	if err != nil {
		return 0
	}
	return len(list.Queries)
}

// Adopt moves every query tied to no connection into the folder of the
// connection named, and says how many moved.
func (s *SavedQueries) Adopt(connection string) (int, error) {
	if strings.TrimSpace(connection) == "" {
		return 0, nil
	}
	return s.renameFolder(s.For(""), s.For(connection))
}

// MoveConnectionFolder moves the folder under root of the connection from
// to that of the connection to, merging into one already there without
// writing over a file: a taken name gets "-2" and on. Used for folders of
// plain files, such as migration files.
func MoveConnectionFolder(root, from, to string) error {
	src, dst := filepath.Join(root, ConnectionFolder(from)), filepath.Join(root, ConnectionFolder(to))
	if src == dst {
		return nil
	}
	if _, err := os.Stat(src); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if _, err := os.Stat(dst); errors.Is(err, fs.ErrNotExist) {
		return os.Rename(src, dst)
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		ext := filepath.Ext(e.Name())
		stem := strings.TrimSuffix(e.Name(), ext)
		to := filepath.Join(dst, e.Name())
		for n := 2; ; n++ {
			if _, err := os.Lstat(to); errors.Is(err, fs.ErrNotExist) {
				break
			}
			to = filepath.Join(dst, stem+"-"+strconv.Itoa(n)+ext)
		}
		if err := os.Rename(filepath.Join(src, e.Name()), to); err != nil {
			return err
		}
	}
	return os.Remove(src)
}

// DefaultMigrationsDir is ~/rida/migrations, which holds a folder of
// migration files per connection.
// DefaultUndoDir is ~/rida/undo, which holds a folder of undo scripts per
// connection, kept when its policy asks for them.
func DefaultUndoDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "rida", "undo"), nil
}

func DefaultMigrationsDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "rida", "migrations"), nil
}
