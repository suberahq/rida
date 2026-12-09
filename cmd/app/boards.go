package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

// BoardService keeps boards: saved queries shown together as tiles, kept
// as plain YAML files. Tiles run read-only.
type BoardService struct {
	boards  *store.Boards
	saved   *store.SavedQueries
	mgr     *core.Manager
	history *historyRecorder
}

// tileRows bounds the rows a tile reads: enough for a year by day.
const tileRows = 500

// tileTimeout bounds how long a tile's query runs.
const tileTimeout = 30 * time.Second

// BoardList is every board and the folder they are in.
type BoardList struct {
	Dir    string            `json:"dir"`
	Boards []store.BoardInfo `json:"boards"`
}

// boards is the folder of boards of the session's connection.
func (s *BoardService) boardsFor(sessionID string) *store.Boards {
	return s.boards.For(connectionName(s.history, sessionID))
}

// List returns the boards of the session's connection, by name.
func (s *BoardService) List(sessionID string) (BoardList, error) {
	b := s.boardsFor(sessionID)
	list, err := b.List()
	return BoardList{Dir: b.Shown(), Boards: list}, err
}

// boardOwner is the connection a board from before each connection had
// its own folder is for: the one it names, or the one all its tiles'
// queries were for; empty when it could be any.
func boardOwner(b store.BoardInfo, owner map[string]string) string {
	if b.Connection != "" || b.Error != "" {
		return b.Connection
	}
	c := ""
	for _, q := range b.Queries {
		switch o := owner[q]; {
		case o == "":
		case c == "":
			c = o
		case !strings.EqualFold(c, o):
			return ""
		}
	}
	return c
}

// Get reads a board of the session's connection.
func (s *BoardService) Get(sessionID, path string) (store.Board, error) {
	return s.boardsFor(sessionID).Load(path)
}

// Save writes a board in the folder of the session's connection, as a new
// file when its Path is empty.
func (s *BoardService) Save(board store.Board, sessionID string) (store.Board, error) {
	return s.boardsFor(sessionID).Save(board)
}

// Delete removes a board's file. Its saved queries stay.
func (s *BoardService) Delete(sessionID, path string) error {
	return s.boardsFor(sessionID).Delete(path)
}

// TileParam is a parameter a tile's saved query takes.
type TileParam struct {
	store.SavedParam
	// Query is the saved query that declares it.
	Query string `json:"query"`
}

// TileResult is a tile's saved query and the rows it read.
type TileResult struct {
	Query string `json:"query"`
	// Name is the saved query's name.
	Name      string          `json:"name"`
	Params    []TileParam     `json:"params"`
	Columns   []driver.Column `json:"columns"`
	Rows      [][]*string     `json:"rows"`
	Truncated bool            `json:"truncated"`
	Ms        float64         `json:"ms"`
	// Error says why the tile has no rows; Busy that another query was
	// running on the connection, so it can be tried again.
	Error string `json:"error"`
	Busy  bool   `json:"busy"`
	// Missing says the saved query's file is gone.
	Missing bool `json:"missing"`
}

// Params lists the parameters of the saved queries on a board, each name
// once, as the first query that takes it describes it.
func (s *BoardService) Params(sessionID string, paths []string) []TileParam {
	out := []TileParam{}
	seen := map[string]bool{}
	for _, path := range paths {
		q, err := queryFor(s.saved, s.history, sessionID, path)
		if err != nil {
			continue
		}
		for _, p := range withParams(q) {
			if !seen[p.Name] {
				seen[p.Name] = true
				out = append(out, TileParam{SavedParam: p, Query: path})
			}
		}
	}
	return out
}

// RunTile runs a tile's saved query in a read-only transaction, its
// parameters filled from values by name, or else from their defaults.
// Runs started by the user, not by a timer, are kept in history.
func (s *BoardService) RunTile(ctx context.Context, sessionID, query string, values map[string]string, byTimer bool) TileResult {
	q, err := queryFor(s.saved, s.history, sessionID, query)
	if err != nil {
		return TileResult{Query: query, Missing: errors.Is(err, fs.ErrNotExist), Error: tileError(query, err)}
	}
	out := TileResult{Query: query, Name: q.Name, Params: []TileParam{}, Rows: [][]*string{}, Columns: []driver.Column{}}
	bound := map[string]*string{}
	types := map[string]string{}
	for _, p := range withParams(q) {
		out.Params = append(out.Params, TileParam{SavedParam: p, Query: query})
		v, ok := values[p.Name]
		if !ok {
			v, ok = paramDefault(p)
		}
		if !ok {
			out.Error = fmt.Sprintf("Choose a value for :%s above.", p.Name)
			return out
		}
		bound[p.Name] = &v
		types[p.Name] = p.Type
	}
	started := time.Now()
	cols, rows, truncated, err := s.mgr.QueryReadOnlyParams(ctx, sessionID, q.SQL, bound, types, tileRows, tileTimeout)
	out.Ms = float64(time.Since(started).Microseconds()) / 1000
	if errors.Is(err, core.ErrBusy) {
		out.Busy, out.Error = true, "Waiting for the query running on this connection."
		return out
	}
	if !byTimer {
		s.history.recordRun(sessionID, "Board", q.SQL, started, int64(len(rows)), err)
	}
	if err != nil {
		out.Error = err.Error()
		return out
	}
	out.Columns, out.Rows, out.Truncated = cols, rows, truncated
	if out.Rows == nil {
		out.Rows = [][]*string{}
	}
	return out
}

// paramDefault is the value a saved query's parameter takes when the board
// gives none.
func paramDefault(p store.SavedParam) (string, bool) {
	if p.Default != "" {
		return p.Default, true
	}
	if len(p.Choices) > 0 {
		return p.Choices[0], true
	}
	return "", false
}

func tileError(query string, err error) string {
	if errors.Is(err, fs.ErrNotExist) {
		return query + " is not in the saved queries any more."
	}
	return err.Error()
}
