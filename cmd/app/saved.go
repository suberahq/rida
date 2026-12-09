package main

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/store"
)

// SavedService keeps saved queries: .sql files in a folder that works with
// git, with favorites and last runs kept on this computer.
type SavedService struct {
	s      *store.SavedQueries
	boards *store.Boards
	// history knows each session's connection; nil lists every query.
	history *historyRecorder
}

// connectionName is the name of the session's saved connection; empty
// when it is not known, which lists everything.
func connectionName(history *historyRecorder, sessionID string) string {
	c, _ := history.connection(sessionID)
	return c.Name
}

// List returns the saved queries for the session's connection, and the
// folders: those holding one of its queries, and those holding no query at
// all. Each query's Params lists the :name parameters its SQL uses, in
// order, with what its file says of them.
func (s *SavedService) List(sessionID string) (store.SavedList, error) {
	list, err := s.s.List()
	list = forConnection(list, connectionName(s.history, sessionID))
	for i := range list.Queries {
		list.Queries[i].Params = withParams(list.Queries[i])
	}
	return list, err
}

// forConnection keeps the queries listed on connection, and the folders
// that hold one of them or hold none of any connection. A query written
// for one database fails on another, so it is not offered there.
func forConnection(list store.SavedList, connection string) store.SavedList {
	if connection == "" {
		return list
	}
	all := list.Queries
	list.Queries = slices.DeleteFunc(slices.Clone(all), func(q store.SavedQuery) bool { return !q.For(connection) })
	holds := func(qs []store.SavedQuery, folder string) bool {
		return slices.ContainsFunc(qs, func(q store.SavedQuery) bool {
			return q.Folder == folder || strings.HasPrefix(q.Folder, folder+"/")
		})
	}
	list.Folders = slices.DeleteFunc(slices.Clone(list.Folders), func(f string) bool {
		return holds(all, f) && !holds(list.Queries, f)
	})
	return list
}

// queryFor reads the saved query in p, as long as it is listed on the
// session's connection.
func queryFor(saved *store.SavedQueries, history *historyRecorder, sessionID, p string) (store.SavedQuery, error) {
	q, err := saved.Get(p)
	if err != nil {
		return q, err
	}
	if c, ok := history.connection(sessionID); ok && !q.For(c.Name) {
		return store.SavedQuery{}, fmt.Errorf("%s is saved for another connection", path.Base(p))
	}
	return q, nil
}

// withParams is the parameters q's SQL uses, described as q.Params does
// when it names them.
func withParams(q store.SavedQuery) []store.SavedParam {
	declared := map[string]store.SavedParam{}
	for _, p := range q.Params {
		declared[p.Name] = p
	}
	out := []store.SavedParam{}
	for _, name := range core.Params(q.SQL) {
		p, ok := declared[name]
		if !ok {
			p = store.SavedParam{Name: name}
		}
		if p.Choices == nil {
			p.Choices = []string{}
		}
		out = append(out, p)
	}
	return out
}

// Save writes q, as a new file when oldPath is empty. Parameters the SQL no
// longer uses are dropped. A query not yet tied to a connection is tied to
// the session's.
func (s *SavedService) Save(q store.SavedQuery, oldPath, sessionID string) (store.SavedQuery, error) {
	if q.Connection == "" {
		q.Connection = connectionName(s.history, sessionID)
	}
	return saveQuery(s.s, s.boards, q, oldPath)
}

// saveQuery writes q, as a new file when oldPath is empty, and points
// boards at its new path when it moves to another folder.
func saveQuery(saved *store.SavedQueries, boards *store.Boards, q store.SavedQuery, oldPath string) (store.SavedQuery, error) {
	for _, p := range q.Params {
		if !core.ValidType(p.Type) {
			return store.SavedQuery{}, fmt.Errorf(":%s has a type Rida cannot use: %q", p.Name, p.Type)
		}
	}
	q.Params = withParams(q)
	out, err := saved.Save(q, oldPath)
	if err != nil {
		return out, err
	}
	out.Params = withParams(out)
	if boards != nil && oldPath != "" && out.Path != oldPath {
		if _, err := boards.RenameQuery(oldPath, out.Path); err != nil {
			return out, fmt.Errorf("saved to %s, but a board still shows %s: %w", out.Path, oldPath, err)
		}
	}
	return out, nil
}

// Import adds a .sql file's text, read by the UI, as a saved query; tied
// to the session's connection unless the file names one.
func (s *SavedService) Import(fileName, text, folder, sessionID string) (store.SavedQuery, error) {
	q, err := s.s.Import(fileName, text, folder, connectionName(s.history, sessionID))
	q.Params = withParams(q)
	return q, err
}

// Delete removes a saved query's file.
func (s *SavedService) Delete(path string) error { return s.s.Delete(path) }

// NewFolder makes a folder and returns its cleaned name.
func (s *SavedService) NewFolder(folder string) (string, error) { return s.s.NewFolder(folder) }

// SetFavorite marks or unmarks a favorite.
func (s *SavedService) SetFavorite(path string, on bool) error { return s.s.SetFavorite(path, on) }

// RecordRun notes how a saved query just ran, on the connection named.
func (s *SavedService) RecordRun(path, state string, rows int64, elapsedMs float64, connection string) error {
	return s.s.RecordRun(path, store.SavedRun{
		At: time.Now().UTC(), State: state, Rows: rows, ElapsedMs: elapsedMs, Connection: connection,
	})
}
