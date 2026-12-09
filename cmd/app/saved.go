package main

import (
	"errors"
	"fmt"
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

// queries is the folder of saved queries of the session's connection.
func queries(saved *store.SavedQueries, history *historyRecorder, sessionID string) *store.SavedQueries {
	return saved.For(connectionName(history, sessionID))
}

// List returns the saved queries and folders of the session's connection.
// Each query's Params lists the :name parameters its SQL uses, in order,
// with what its file says of them.
func (s *SavedService) List(sessionID string) (store.SavedList, error) {
	list, err := queries(s.s, s.history, sessionID).List()
	for i := range list.Queries {
		list.Queries[i].Params = withParams(list.Queries[i])
	}
	return list, err
}

// queryFor reads the saved query in p, in the folder of the session's
// connection.
func queryFor(saved *store.SavedQueries, history *historyRecorder, sessionID, p string) (store.SavedQuery, error) {
	return queries(saved, history, sessionID).Get(p)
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

// Save writes q in the folder of the session's connection, as a new file
// when oldPath is empty. Parameters the SQL no longer uses are dropped.
func (s *SavedService) Save(q store.SavedQuery, oldPath, sessionID string) (store.SavedQuery, error) {
	c := connectionName(s.history, sessionID)
	return saveQuery(s.s.For(c), boardsOf(s.boards, c), q, oldPath)
}

// boardsOf is the connection's folder of boards; nil without boards.
func boardsOf(boards *store.Boards, connection string) *store.Boards {
	if boards == nil {
		return nil
	}
	return boards.For(connection)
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

// Import adds a .sql file's text, read by the UI, as a saved query of the
// session's connection.
func (s *SavedService) Import(fileName, text, folder, sessionID string) (store.SavedQuery, error) {
	q, err := queries(s.s, s.history, sessionID).Import(fileName, text, folder)
	q.Params = withParams(q)
	return q, err
}

// Delete removes a saved query's file.
func (s *SavedService) Delete(sessionID, path string) error {
	return queries(s.s, s.history, sessionID).Delete(path)
}

// NewFolder makes a folder and returns its cleaned name.
func (s *SavedService) NewFolder(sessionID, folder string) (string, error) {
	return queries(s.s, s.history, sessionID).NewFolder(folder)
}

// SetFavorite marks or unmarks a favorite.
func (s *SavedService) SetFavorite(sessionID, path string, on bool) error {
	return queries(s.s, s.history, sessionID).SetFavorite(path, on)
}

// RecordRun notes how a saved query just ran, on the connection named.
func (s *SavedService) RecordRun(sessionID, path, state string, rows int64, elapsedMs float64, connection string) error {
	return queries(s.s, s.history, sessionID).RecordRun(path, store.SavedRun{
		At: time.Now().UTC(), State: state, Rows: rows, ElapsedMs: elapsedMs, Connection: connection,
	})
}

// Unassigned is what is tied to no connection: saved queries and boards
// from before each connection had its own folder.
type Unassigned struct {
	Queries int    `json:"queries"`
	Boards  int    `json:"boards"`
	Dir     string `json:"dir"`
}

// Unassigned counts the saved queries and boards tied to no connection.
func (s *SavedService) Unassigned() Unassigned {
	u := Unassigned{Queries: s.s.Unassigned(), Dir: s.s.For("").Dir()}
	if s.boards != nil {
		u.Boards = s.boards.Unassigned()
	}
	return u
}

// Adopt moves the saved queries and boards tied to no connection into the
// folders of the session's connection.
func (s *SavedService) Adopt(sessionID string) (Unassigned, error) {
	c := connectionName(s.history, sessionID)
	if c == "" {
		return Unassigned{}, errors.New("this connection is not saved, so nothing can be moved to it")
	}
	var u Unassigned
	var err error
	if u.Queries, err = s.s.Adopt(c); err != nil {
		return u, err
	}
	if s.boards != nil {
		u.Boards, err = s.boards.Adopt(c)
	}
	return u, err
}
