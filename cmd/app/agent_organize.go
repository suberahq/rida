package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/mcp"
	"github.com/suberahq/rida/internal/policy"
	"github.com/suberahq/rida/internal/store"
)

// EventSavedChanged tells the window that an agent saved a query or a
// board, so it lists them again. Its data is the connection's name.
const EventSavedChanged = "saved:changed"

// organizeTools let an agent keep queries and boards for the user: saved
// queries that only read, and boards of them. Nothing here touches the
// database; the user runs what is saved.
func organizeTools() []mcp.Tool {
	tile := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query": textArg("A saved query's path or name, from list_saved_queries or save_query"),
			"sql":   textArg("Instead of query: one statement that only reads, saved as a query named after title"),
			"title": textArg("Shown above the tile"),
			"show": map[string]any{"type": "string", "enum": []string{"number", "line", "bars", "list", "table"},
				"description": "number: the first value, a second column is the value before; line: first column across, second as values; bars and list: a label and a value per row; table: the rows. Leave out to choose from the rows."},
			"size":            map[string]any{"type": "string", "enum": []string{"small", "medium", "large"}},
			"prefix":          textArg("Before a number, such as €"),
			"suffix":          textArg("After a number, such as %"),
			"lower_is_better": map[string]any{"type": "boolean", "description": "For a number: a fall is good news, such as for failed payments"},
		},
	}
	tiles := map[string]any{"type": "array", "items": tile, "minItems": 1}
	read := &mcp.Annotations{ReadOnlyHint: true}
	return []mcp.Tool{
		{Name: "list_saved_queries", Title: "List saved queries",
			Description: "List a connection's saved queries, with each one's path, description and tags, and its boards.",
			InputSchema: obj(map[string]any{"connection": connArg}, "connection"), Annotations: read},
		{Name: "save_query", Title: "Save a query",
			Description: "Save one statement that only reads as a saved query on a connection, for the user to run from Rida. It is tagged with your agent's ID. :name in the SQL is a parameter the user fills in. It does not run the query.",
			InputSchema: obj(map[string]any{
				"connection":  connArg,
				"name":        textArg("What the query is called, such as Unpaid orders this week"),
				"sql":         textArg("One statement that only reads"),
				"description": textArg("What it answers, in a sentence"),
				"folder":      textArg("A folder to put it in, such as support; leave out for the top"),
			}, "connection", "name", "sql")},
		{Name: "create_board", Title: "Create a board",
			Description: "Create a board of saved queries on a connection, each shown as a number, chart, list or table. Give each tile a saved query, or SQL that only reads to save as one. The user opens it from Boards in Rida.",
			InputSchema: obj(map[string]any{
				"connection":      connArg,
				"name":            textArg("The board's name"),
				"tiles":           tiles,
				"refresh_minutes": map[string]any{"type": "integer", "minimum": 0, "maximum": 1440, "description": "How often the tiles run again while shown; 0 or left out is never"},
			}, "connection", "name", "tiles")},
		{Name: "add_to_board", Title: "Add tiles to a board",
			Description: "Add tiles to the end of a board, by its name or path from list_saved_queries. Tiles already on it stay as they are.",
			InputSchema: obj(map[string]any{"connection": connArg, "board": textArg("The board's name or path"), "tiles": tiles},
				"connection", "board", "tiles")},
	}
}

type tileArg struct {
	Query  string `json:"query"`
	SQL    string `json:"sql"`
	Title  string `json:"title"`
	Show   string `json:"show"`
	Size   string `json:"size"`
	Prefix string `json:"prefix"`
	Suffix string `json:"suffix"`
	Lower  bool   `json:"lower_is_better"`
}

type organizeArgs struct {
	Name           string    `json:"name"`
	SQL            string    `json:"sql"`
	Description    string    `json:"description"`
	Folder         string    `json:"folder"`
	Board          string    `json:"board"`
	Tiles          []tileArg `json:"tiles"`
	RefreshMinutes int       `json:"refresh_minutes"`
}

// organize runs one of organizeTools on the connection c.
func (t *agentTools) organize(a store.Agent, name string, c store.Connection, raw json.RawMessage) (string, error) {
	if t.svc.saved == nil || t.svc.boards == nil {
		return "", toolError("Rida cannot save queries or boards here.")
	}
	var in organizeArgs
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", toolError("The arguments are not what " + name + " takes: " + err.Error())
	}
	saved := t.svc.saved.For(c.Name)
	boards := t.svc.boards.For(c.Name)

	switch name {
	case "list_saved_queries":
		list, err := saved.List()
		if err != nil {
			return "", err
		}
		var b strings.Builder
		if len(list.Queries) == 0 {
			fmt.Fprintf(&b, "%s has no saved queries yet.\n", c.Name)
		}
		for _, q := range list.Queries {
			fmt.Fprintf(&b, "%s (%s)", q.Name, q.Path)
			if q.Description != "" {
				b.WriteString(": " + q.Description)
			}
			if len(q.Tags) > 0 {
				b.WriteString(" [" + strings.Join(q.Tags, ", ") + "]")
			}
			b.WriteString("\n")
		}
		bl, err := boards.List()
		if err == nil && len(bl) > 0 {
			b.WriteString("\nBoards:\n")
			for _, x := range bl {
				fmt.Fprintf(&b, "%s (%s)\n", x.Name, x.Path)
			}
		}
		return b.String(), nil

	case "save_query":
		q, err := t.saveQuery(a, c.Driver, saved, in.Name, in.SQL, in.Description, in.Folder)
		if err != nil {
			return "", err
		}
		t.changed(c)
		return fmt.Sprintf("Saved %q on %s as %s. The user finds it under Saved in Rida; put it on a board with query %q.", q.Name, c.Name, q.Path, q.Path), nil

	case "create_board", "add_to_board":
		if len(in.Tiles) == 0 {
			return "", toolError(name + ` needs at least one tile in "tiles"`)
		}
		var board store.Board
		if name == "create_board" {
			if strings.TrimSpace(in.Name) == "" {
				return "", toolError("Name the board.")
			}
			if list, err := boards.List(); err == nil {
				for _, x := range list {
					if strings.EqualFold(x.Name, strings.TrimSpace(in.Name)) {
						return "", toolError(fmt.Sprintf("%s already has a board called %q; choose another name, or add_to_board.", c.Name, x.Name))
					}
				}
			}
			if in.RefreshMinutes < 0 || in.RefreshMinutes > 1440 {
				return "", toolError("refresh_minutes is from 0 to 1440.")
			}
			board = store.Board{Name: in.Name, RefreshMinutes: in.RefreshMinutes}
		} else {
			b, err := t.findBoard(boards, in.Board)
			if err != nil {
				return "", err
			}
			board = b
		}
		list, err := saved.List()
		if err != nil {
			return "", err
		}
		// Check every tile before saving any SQL, so a bad tile leaves
		// nothing behind.
		names := map[string]bool{}
		for i, ta := range in.Tiles {
			if err := checkTile(c.Driver, list, ta, names); err != nil {
				return "", toolError(fmt.Sprintf("Tile %d: %s Nothing was saved.", i+1, err.Error()))
			}
		}
		var added []string
		for i, ta := range in.Tiles {
			tile, err := t.tile(a, c.Driver, saved, &list, ta)
			if err != nil {
				return "", toolError(fmt.Sprintf("Tile %d: %s Nothing was saved.", i+1, err.Error()))
			}
			board.Tiles = append(board.Tiles, tile)
			added = append(added, tile.Query)
		}
		if err := board.Check(); err != nil {
			return "", toolError(err.Error())
		}
		out, err := boards.Save(board)
		if err != nil {
			return "", err
		}
		t.changed(c)
		verb := "Created"
		if name == "add_to_board" {
			verb = "Added to"
		}
		return fmt.Sprintf("%s the board %q on %s (%s), with %d tile(s): %s. The user opens it from Boards in Rida.",
			verb, out.Name, c.Name, out.Path, len(in.Tiles), strings.Join(added, ", ")), nil
	}
	return "", toolError("Rida has no tool called " + name + ".")
}

// saveQuery saves sql, which must only read, as a new saved query tagged
// with the agent's ID. A name already taken is refused, so the user's
// queries are never replaced.
func (t *agentTools) saveQuery(a store.Agent, drv string, saved *store.SavedQueries, name, sql, description, folder string) (store.SavedQuery, error) {
	name, sql = strings.TrimSpace(name), strings.TrimSpace(sql)
	if name == "" {
		return store.SavedQuery{}, toolError("Name the query.")
	}
	list, err := saved.List()
	if err != nil {
		return store.SavedQuery{}, err
	}
	if err := checkQuery(drv, list, name, sql); err != nil {
		return store.SavedQuery{}, err
	}
	q := store.SavedQuery{Name: name, SQL: sql, Description: strings.TrimSpace(description), Folder: strings.Trim(strings.TrimSpace(folder), "/"),
		Tags: []string{a.ID}}
	q, err = saved.Save(q, "")
	if err != nil {
		return store.SavedQuery{}, toolError(err.Error())
	}
	t.svc.log.Info("agent saved a query", "agent", a.ID, "path", q.Path)
	return q, nil
}

// checkQuery says what keeps sql, for the engine drv, from being saved as
// name: a statement that does not only read, or a name already taken.
func checkQuery(drv string, list store.SavedList, name, sql string) error {
	if sql == "" {
		return toolError("Give the query's SQL.")
	}
	stmts := core.ClassifyFor(drv, sql)
	if len(stmts) != 1 {
		return toolError("Save one statement at a time.")
	}
	if stmts[0].Kind != policy.KindRead {
		return toolError("Saved queries from agents only read; propose a change with propose_write instead.")
	}
	for _, q := range list.Queries {
		if strings.EqualFold(q.Name, name) {
			return toolError(fmt.Sprintf("A saved query called %q exists (%s); use it, or choose another name.", q.Name, q.Path))
		}
	}
	return nil
}

// checkTile says what is wrong with a tile before anything is saved.
// names collects the titles of tiles that save SQL, which must differ.
func checkTile(drv string, list store.SavedList, ta tileArg, names map[string]bool) error {
	query, sql, title := strings.TrimSpace(ta.Query), strings.TrimSpace(ta.SQL), strings.TrimSpace(ta.Title)
	switch {
	case query != "" && sql != "":
		return toolError("Give query or sql, not both.")
	case query != "":
		if _, ok := findQuery(list, query); !ok {
			return toolError(fmt.Sprintf("There is no saved query %q; list_saved_queries lists them.", query))
		}
	case sql != "":
		if title == "" {
			return toolError("A tile with sql needs a title, to name the saved query.")
		}
		if names[strings.ToLower(title)] {
			return toolError(fmt.Sprintf("Two tiles would save a query called %q.", title))
		}
		names[strings.ToLower(title)] = true
		return checkQuery(drv, list, title, sql)
	default:
		return toolError("Give the tile a saved query, or sql.")
	}
	return nil
}

// findQuery is the saved query at path want, or named want.
func findQuery(list store.SavedList, want string) (store.SavedQuery, bool) {
	for _, q := range list.Queries {
		if q.Path == want || strings.EqualFold(q.Name, want) || strings.EqualFold(strings.TrimSuffix(q.Path, ".sql"), want) {
			return q, true
		}
	}
	return store.SavedQuery{}, false
}

// tile is a tile argument as a board tile, saving its SQL first when it
// gives SQL rather than a saved query.
func (t *agentTools) tile(a store.Agent, drv string, saved *store.SavedQueries, list *store.SavedList, ta tileArg) (store.BoardTile, error) {
	tile := store.BoardTile{Title: strings.TrimSpace(ta.Title), Show: store.TileShow(ta.Show), Size: store.TileSize(ta.Size), Prefix: ta.Prefix, Suffix: ta.Suffix, LowerIsBetter: ta.Lower}
	switch {
	case strings.TrimSpace(ta.Query) != "" && strings.TrimSpace(ta.SQL) != "":
		return tile, toolError("Give query or sql, not both.")
	case strings.TrimSpace(ta.Query) != "":
		want := strings.TrimSpace(ta.Query)
		if q, ok := findQuery(*list, want); ok {
			tile.Query = q.Path
			return tile, nil
		}
		return tile, toolError(fmt.Sprintf("There is no saved query %q; list_saved_queries lists them.", want))
	case strings.TrimSpace(ta.SQL) != "":
		if tile.Title == "" {
			return tile, toolError("A tile with sql needs a title, to name the saved query.")
		}
		q, err := t.saveQuery(a, drv, saved, tile.Title, ta.SQL, "", "")
		if err != nil {
			return tile, err
		}
		list.Queries = append(list.Queries, q)
		tile.Query = q.Path
		return tile, nil
	}
	return tile, toolError("Give the tile a saved query, or sql.")
}

// findBoard is the board named or at path want.
func (t *agentTools) findBoard(boards *store.Boards, want string) (store.Board, error) {
	want = strings.TrimSpace(want)
	list, err := boards.List()
	if err != nil {
		return store.Board{}, err
	}
	for _, x := range list {
		if x.Path == want || strings.EqualFold(x.Name, want) || x.Path == want+".yaml" {
			return boards.Load(x.Path)
		}
	}
	return store.Board{}, toolError(fmt.Sprintf("There is no board %q; list_saved_queries lists the boards.", want))
}

// changed tells the window to list c's saved queries and boards again.
func (t *agentTools) changed(c store.Connection) {
	if t.svc.emit != nil {
		t.svc.emit(EventSavedChanged, c.Name)
	}
}

// isOrganizeTool reports whether name is one of organizeTools.
func isOrganizeTool(name string) bool {
	return slices.ContainsFunc(organizeTools(), func(m mcp.Tool) bool { return m.Name == name })
}
