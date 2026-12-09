package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/suberahq/rida/internal/ai"
	"github.com/suberahq/rida/internal/store"
)

// boardTool is propose_board: a board of what to keep an eye on, for the
// user to create with one click.
func boardTool() ai.Tool {
	str := func(d string) map[string]any { return map[string]any{"type": "string", "description": d} }
	return ai.Tool{
		Name: "propose_board",
		Description: "Lay out a board for the user to keep an eye on: tiles that each show a query's rows as a number, chart, list or table, run again while the board is open. " +
			"Each tile gives SQL that only reads, saved as a saved query when the user creates the board, or a saved query they have. Each SQL is planned by the database first. Nothing is saved until the user creates it.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":            str("A short name, as \"Shop health\""),
				"description":     str("What the board is for, in one sentence"),
				"refresh_minutes": map[string]any{"type": "integer", "minimum": 0, "maximum": 1440, "description": "How often the tiles run again while shown; 0 is never"},
				"folder":          str("A folder for the new saved queries; empty for one named after the board"),
				"tiles": map[string]any{
					"type":     "array",
					"minItems": 1,
					"maxItems": 12,
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"title":       str("Shown above the tile, and the new saved query's name"),
							"description": str("What it shows, in one sentence"),
							"sql":         str("One statement that only reads. For number: one row, its first column the value and an optional second the value before, to compare. For line: a time or label, then values. For bars and list: a label and a value per row."),
							"query":       str("Instead of sql: the path of a saved query the user has, from list_saved_queries"),
							"show": map[string]any{"type": "string", "enum": []string{"number", "line", "bars", "list", "table"},
								"description": "How the rows are shown"},
							"size":            map[string]any{"type": "string", "enum": []string{"small", "medium", "large"}},
							"prefix":          str("Before a number, as €"),
							"suffix":          str("After a number, as %"),
							"lower_is_better": map[string]any{"type": "boolean", "description": "For a number: a fall is good news, as for failed payments"},
						},
						"required": []string{"title"},
					},
				},
			},
			"required": []string{"name", "tiles"},
		},
	}
}

// proposeBoard checks a board the model laid out and shows it to the user
// to create.
func (s *AskService) proposeBoard(ctx context.Context, c *chat, call ai.ToolCall) ai.ToolResult {
	fail := func(msg string) ai.ToolResult { return ai.ToolResult{CallID: call.ID, Content: msg, IsError: true} }
	var in struct {
		Name           string `json:"name"`
		Description    string `json:"description"`
		RefreshMinutes int    `json:"refresh_minutes"`
		Folder         string `json:"folder"`
		Tiles          []struct {
			Title       string `json:"title"`
			Description string `json:"description"`
			SQL         string `json:"sql"`
			Query       string `json:"query"`
			Show        string `json:"show"`
			Size        string `json:"size"`
			Prefix      string `json:"prefix"`
			Suffix      string `json:"suffix"`
			Lower       bool   `json:"lower_is_better"`
		} `json:"tiles"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil || strings.TrimSpace(in.Name) == "" || len(in.Tiles) == 0 {
		return fail(`propose_board needs at least {"name": "...", "tiles": [{"title": "...", "sql": "..."}]}`)
	}
	if len(in.Tiles) > 12 {
		return fail("a board has at most 12 tiles")
	}
	if in.RefreshMinutes < 0 || in.RefreshMinutes > 1440 {
		return fail("refresh_minutes is from 0 to 1440")
	}
	d := &BoardDraft{Name: strings.TrimSpace(in.Name), RefreshMinutes: in.RefreshMinutes, Folder: strings.Trim(strings.TrimSpace(in.Folder), "/")}
	if d.Folder == "" {
		d.Folder = d.Name
	}
	var notes []string
	failed := 0
	for i, t := range in.Tiles {
		tile := BoardDraftTile{Title: strings.TrimSpace(t.Title), Description: strings.TrimSpace(t.Description),
			Show: store.TileShow(t.Show), Size: store.TileSize(t.Size), Prefix: t.Prefix, Suffix: t.Suffix, LowerIsBetter: t.Lower}
		sql, query := strings.TrimSpace(t.SQL), strings.TrimSpace(t.Query)
		switch {
		case tile.Title == "":
			return fail(fmt.Sprintf("tile %d needs a title", i+1))
		case (sql == "") == (query == ""):
			return fail(fmt.Sprintf("tile %d (%s) needs sql or query, not both", i+1, tile.Title))
		case query != "":
			if s.saved == nil {
				return fail("saved queries are not available")
			}
			q, err := queryFor(s.saved, s.history, c.state.SessionID, query)
			if err != nil {
				return fail(fmt.Sprintf("tile %d: there is no saved query %s; call list_saved_queries for the paths", i+1, query))
			}
			tile.Query, tile.SQL, tile.Checked = q.Path, q.SQL, true
		default:
			if err := readOnlyPolicy(sql); err != nil {
				return fail(fmt.Sprintf("tile %d (%s): a tile's SQL only reads: %v", i+1, tile.Title, err))
			}
			tile.SQL = sql
			if err := s.plan(ctx, c.state.SessionID, sql, withParams(store.SavedQuery{SQL: sql})); err != nil {
				tile.CheckDetail = err.Error()
				failed++
				notes = append(notes, fmt.Sprintf("Tile %d (%s) failed to plan: %v.", i+1, tile.Title, err))
			} else {
				tile.Checked = true
			}
		}
		d.Tiles = append(d.Tiles, tile)
	}
	if err := (store.Board{Name: d.Name, Tiles: boardTiles(d, true)}).Check(); err != nil {
		return fail(err.Error())
	}
	s.add(c, ChatItem{Kind: ItemBoard, Text: strings.TrimSpace(in.Description), Board: d, Checked: failed == 0})
	if failed > 0 {
		return ai.ToolResult{CallID: call.ID, Content: "Shown to the user, but it cannot be created until every tile plans: " + strings.Join(notes, " ") + " Fix them and propose the board again."}
	}
	return ai.ToolResult{CallID: call.ID, Content: "Shown to the user, who creates it with one click; nothing is saved yet. The database planned every tile without errors."}
}

// boardTiles are d's tiles as board tiles. With placeholders, a tile not
// saved yet points at a made-up path, for checking.
func boardTiles(d *BoardDraft, placeholders bool) []store.BoardTile {
	out := make([]store.BoardTile, 0, len(d.Tiles))
	for i, t := range d.Tiles {
		q := t.Query
		if q == "" && placeholders {
			q = fmt.Sprintf("tile-%d.sql", i+1)
		}
		out = append(out, store.BoardTile{Query: q, Title: t.Title, Show: t.Show, Size: t.Size, Prefix: t.Prefix, Suffix: t.Suffix, LowerIsBetter: t.LowerIsBetter})
	}
	return out
}

// CreateBoard saves the board the model laid out in a chat's item, and a
// saved query for each tile that gave SQL. A board created before is
// returned as it is.
func (s *AskService) CreateBoard(chatID string, item int) (store.Board, error) {
	s.mu.Lock()
	c, ok := s.chats[chatID]
	if !ok || item < 0 || item >= len(c.state.Items) || c.state.Items[item].Board == nil {
		s.mu.Unlock()
		return store.Board{}, errors.New("that board is gone")
	}
	d := *c.state.Items[item].Board
	d.Tiles = append([]BoardDraftTile(nil), d.Tiles...)
	s.mu.Unlock()
	if s.saved == nil || s.boards == nil {
		return store.Board{}, errors.New("boards are not available")
	}
	conn, _ := s.history.connection(c.state.SessionID)
	boards := s.boards.For(conn.Name)
	if d.Path != "" {
		return boards.Load(d.Path)
	}
	for _, t := range d.Tiles {
		if t.Query == "" && !t.Checked {
			return store.Board{}, fmt.Errorf("%s did not plan; ask Rida to fix it", t.Title)
		}
	}
	saved := s.saved.For(conn.Name)
	for i, t := range d.Tiles {
		if t.Query != "" {
			continue
		}
		q, err := saveQuery(saved, nil, store.SavedQuery{
			Name: t.Title, Description: t.Description, Folder: d.Folder, SQL: t.SQL, Connection: conn.Name, Tags: []string{"board"},
		}, "")
		if err != nil {
			return store.Board{}, fmt.Errorf("saving %s: %w", t.Title, err)
		}
		d.Tiles[i].Query = q.Path
		s.update(c, item, func(it *ChatItem) { it.Board.Tiles[i].Query = q.Path })
	}
	b, err := boards.Save(store.Board{Name: d.Name, Connection: conn.Name, RefreshMinutes: d.RefreshMinutes, Tiles: boardTiles(&d, false)})
	if err != nil {
		return b, err
	}
	s.update(c, item, func(it *ChatItem) { it.Board.Path = b.Path })
	s.keep(c)
	return b, nil
}
