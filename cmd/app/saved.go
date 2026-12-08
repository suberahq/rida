package main

import (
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
}

// List returns every saved query and folder. Each query's Params lists the
// :name parameters its SQL uses, in order, with what its file says of them.
func (s *SavedService) List() (store.SavedList, error) {
	list, err := s.s.List()
	for i := range list.Queries {
		list.Queries[i].Params = withParams(list.Queries[i])
	}
	return list, err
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
// longer uses are dropped.
func (s *SavedService) Save(q store.SavedQuery, oldPath string) (store.SavedQuery, error) {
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

// Import adds a .sql file's text, read by the UI, as a saved query.
func (s *SavedService) Import(fileName, text, folder string) (store.SavedQuery, error) {
	q, err := s.s.Import(fileName, text, folder)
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
