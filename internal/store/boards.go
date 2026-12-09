package store

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"go.yaml.in/yaml/v4"
)

// Board is a dashboard: saved queries shown as tiles, kept as a plain YAML
// file so a folder of them works with git, like saved queries. Each
// connection has its own folder of boards, ~/rida/boards/shop-prod/, and
// its tiles name saved queries in that connection's folder:
//
//	name: Shop overview
//	connection: shop-prod
//	refresh: 5m
//	params:
//	  days: "30"
//	tiles:
//	  - query: paid-revenue.sql
//	    show: number
//	    prefix: €
//	  - query: unpaid-orders.sql
//	    show: number
//	    alert_above: 25
//	  - query: revenue-by-day.sql
//	    show: line
//	    size: large
type Board struct {
	// Path is the file name in the folder of boards: "shop-overview.yaml".
	Path string `json:"path" yaml:"-"`
	Name string `json:"name" yaml:"name"`
	// Connection is the connection the board is for, by name: the one
	// whose folder it is in.
	Connection string `json:"connection" yaml:"connection,omitempty"`
	// RefreshMinutes is how often the tiles run again while the board is
	// shown; 0 is never.
	RefreshMinutes int `json:"refreshMinutes" yaml:"-"`
	// Refresh is RefreshMinutes as written in the file: "5m", "1h".
	Refresh string `json:"-" yaml:"refresh,omitempty"`
	// Params are the values chosen for the tiles' parameters, by name:
	// parameters with the same name are filled once for every tile.
	Params map[string]string `json:"params" yaml:"params,omitempty"`
	Tiles  []BoardTile       `json:"tiles" yaml:"tiles"`
}

// BoardTile is one saved query on a board, and how its rows are shown.
type BoardTile struct {
	// Query is the saved query's path in the folder of saved queries.
	Query string `json:"query" yaml:"query"`
	// Title is shown above the tile; empty uses the saved query's name.
	Title string   `json:"title" yaml:"title,omitempty"`
	Show  TileShow `json:"show" yaml:"show,omitempty"`
	Size  TileSize `json:"size" yaml:"size,omitempty"`
	// Prefix and Suffix go around a number: "€", "%".
	Prefix string `json:"prefix" yaml:"prefix,omitempty"`
	Suffix string `json:"suffix" yaml:"suffix,omitempty"`
	// AlertAbove and AlertBelow mark a number tile when its value passes
	// them.
	AlertAbove *float64 `json:"alertAbove" yaml:"alert_above,omitempty"`
	AlertBelow *float64 `json:"alertBelow" yaml:"alert_below,omitempty"`
	// LowerIsBetter colors a number tile's fall as good news, as for a
	// refund rate.
	LowerIsBetter bool `json:"lowerIsBetter" yaml:"lower_is_better,omitempty"`
}

// TileShow is how a tile shows its rows.
type TileShow string

const (
	// ShowAuto picks from the shape of the rows.
	ShowAuto TileShow = ""
	// ShowNumber is the first value; a second column is the value before,
	// to compare with.
	ShowNumber TileShow = "number"
	// ShowLine is a line over the first column, with the second as values.
	ShowLine TileShow = "line"
	// ShowBars is a bar per row: the first column labels, the second values.
	ShowBars TileShow = "bars"
	// ShowList is a ranked list with a bar under each row.
	ShowList TileShow = "list"
	// ShowTable is the first rows as a table.
	ShowTable TileShow = "table"
)

// TileSize is how wide a tile is.
type TileSize string

const (
	SizeAuto   TileSize = ""
	SizeSmall  TileSize = "small"
	SizeMedium TileSize = "medium"
	SizeLarge  TileSize = "large"
)

var (
	// ErrBoardName is returned for a board without a name.
	ErrBoardName = errors.New("name the board")
	// ErrBoardPath is returned for a path that is not a board file.
	ErrBoardPath = errors.New("not a board file")
	// ErrBadBoard is returned for a board that cannot be read or saved.
	ErrBadBoard = errors.New("the board is not valid")
)

// MaxBoardFile bounds a board file read.
const MaxBoardFile = 256 << 10

// maxTiles bounds the tiles on a board.
const maxTiles = 60

// BoardInfo is a board in the folder, without its tiles.
type BoardInfo struct {
	Path       string `json:"path"`
	Name       string `json:"name"`
	Connection string `json:"connection"`
	// Queries are the saved queries its tiles show.
	Queries []string `json:"-"`
	// Error says why the file could not be read; such a board is listed so
	// it can be fixed.
	Error string `json:"error"`
}

// Boards is the folder of board files, a folder per connection. Its
// methods work in one connection's folder: the one For returns.
type Boards struct {
	root  string
	shown string
	// sub is the connection's folder under root, and conn its name.
	sub  string
	conn string
	mu   *sync.Mutex
}

// NewBoards keeps boards under root, shown to people as shown ("~/rida/boards").
func NewBoards(root, shown string) *Boards {
	return &Boards{root: root, shown: shown, mu: &sync.Mutex{}}
}

// For is the boards of the connection named, in its own folder. An empty
// name is the folder of boards tied to no connection.
func (b *Boards) For(connection string) *Boards {
	v := *b
	v.conn = strings.TrimSpace(connection)
	v.sub = ConnectionFolder(v.conn)
	return &v
}

func (b *Boards) dir() string { return filepath.Join(b.root, b.sub) }

// DefaultBoardsDir is ~/rida/boards, and how to show it.
func DefaultBoardsDir() (dir, shown string, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", err
	}
	return filepath.Join(home, "rida", "boards"), "~/rida/boards", nil
}

// Shown is how to show the folder.
func (b *Boards) Shown() string { return path.Join(b.shown, b.sub) }

// List reads every board's name, by name. A missing folder has none.
func (b *Boards) List() ([]BoardInfo, error) {
	entries, err := os.ReadDir(b.dir())
	if errors.Is(err, fs.ErrNotExist) {
		return []BoardInfo{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []BoardInfo{}
	for _, e := range entries {
		if e.IsDir() || !isBoardFile(e.Name()) {
			continue
		}
		info := BoardInfo{Path: e.Name(), Name: strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))}
		if board, err := b.Load(e.Name()); err != nil {
			info.Error = err.Error()
		} else {
			info.Name, info.Connection = board.Name, board.Connection
			for _, t := range board.Tiles {
				info.Queries = append(info.Queries, t.Query)
			}
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}

func isBoardFile(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	return !strings.HasPrefix(name, ".") && (ext == ".yaml" || ext == ".yml")
}

// cleanBoardPath checks rel is a board file directly in the folder.
func cleanBoardPath(rel string) (string, error) {
	if rel == "" || rel != filepath.Base(rel) || strings.ContainsAny(rel, `/\`) || !isBoardFile(rel) {
		return "", ErrBoardPath
	}
	return rel, nil
}

// Load reads the board in rel.
func (b *Boards) Load(rel string) (Board, error) {
	rel, err := cleanBoardPath(rel)
	if err != nil {
		return Board{}, err
	}
	f, err := os.Open(filepath.Join(b.dir(), rel))
	if err != nil {
		return Board{}, err
	}
	defer f.Close()
	text, err := io.ReadAll(io.LimitReader(f, MaxBoardFile+1))
	if err != nil {
		return Board{}, err
	}
	if len(text) > MaxBoardFile {
		return Board{}, fmt.Errorf("%s is larger than %d KB: %w", rel, MaxBoardFile>>10, ErrBadBoard)
	}
	board, err := ParseBoard(text)
	if err != nil {
		return Board{}, err
	}
	board.Path = rel
	return board, nil
}

// ParseBoard reads a board file's text.
func ParseBoard(text []byte) (Board, error) {
	var board Board
	if err := yaml.Unmarshal(text, &board); err != nil {
		return Board{}, fmt.Errorf("%w: %v", ErrBadBoard, firstLine(err.Error()))
	}
	minutes, err := parseRefresh(board.Refresh)
	if err != nil {
		return Board{}, err
	}
	board.RefreshMinutes = minutes
	if board.Params == nil {
		board.Params = map[string]string{}
	}
	if board.Tiles == nil {
		board.Tiles = []BoardTile{}
	}
	if err := board.Check(); err != nil {
		return Board{}, err
	}
	return board, nil
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	return s
}

// parseRefresh reads "5m", "1h" or "" (never) as minutes.
func parseRefresh(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "0" || s == "off" || s == "never" {
		return 0, nil
	}
	unit := 1
	switch {
	case strings.HasSuffix(s, "m"):
		s = strings.TrimSuffix(s, "m")
	case strings.HasSuffix(s, "h"):
		s, unit = strings.TrimSuffix(s, "h"), 60
	}
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 0 || n*unit > 24*60 {
		return 0, fmt.Errorf("refresh %q: give minutes or hours, as 5m or 1h: %w", s, ErrBadBoard)
	}
	return n * unit, nil
}

// formatRefresh writes minutes as parseRefresh reads them.
func formatRefresh(minutes int) string {
	switch {
	case minutes <= 0:
		return ""
	case minutes%60 == 0:
		return strconv.Itoa(minutes/60) + "h"
	default:
		return strconv.Itoa(minutes) + "m"
	}
}

// Check says what is wrong with the board, if anything.
func (board Board) Check() error {
	if strings.TrimSpace(board.Name) == "" {
		return ErrBoardName
	}
	if len(board.Tiles) > maxTiles {
		return fmt.Errorf("at most %d tiles: %w", maxTiles, ErrBadBoard)
	}
	if board.RefreshMinutes < 0 || board.RefreshMinutes > 24*60 {
		return fmt.Errorf("refresh: %w", ErrBadBoard)
	}
	for i, t := range board.Tiles {
		if strings.TrimSpace(t.Query) == "" || !strings.EqualFold(filepath.Ext(t.Query), ".sql") {
			return fmt.Errorf("tile %d: name a saved query's .sql file: %w", i+1, ErrBadBoard)
		}
		if !slices.Contains([]TileShow{ShowAuto, ShowNumber, ShowLine, ShowBars, ShowList, ShowTable}, t.Show) {
			return fmt.Errorf("tile %d: show %q: use number, line, bars, list or table: %w", i+1, t.Show, ErrBadBoard)
		}
		if !slices.Contains([]TileSize{SizeAuto, SizeSmall, SizeMedium, SizeLarge}, t.Size) {
			return fmt.Errorf("tile %d: size %q: use small, medium or large: %w", i+1, t.Size, ErrBadBoard)
		}
		if len(t.Title) > 200 || len(t.Prefix) > 8 || len(t.Suffix) > 8 {
			return fmt.Errorf("tile %d: title, prefix or suffix too long: %w", i+1, ErrBadBoard)
		}
	}
	return nil
}

// FormatBoard writes a board as its file's text.
func FormatBoard(board Board) ([]byte, error) {
	board.Refresh = formatRefresh(board.RefreshMinutes)
	if len(board.Params) == 0 {
		board.Params = nil
	}
	return yaml.Marshal(board)
}

// Save writes board. With an empty Path it is a new file named after
// board.Name. The board is returned as read back.
func (b *Boards) Save(board Board) (Board, error) {
	board.Name = strings.TrimSpace(board.Name)
	if board.Params == nil {
		board.Params = map[string]string{}
	}
	if board.Tiles == nil {
		board.Tiles = []BoardTile{}
	}
	if err := board.Check(); err != nil {
		return Board{}, err
	}
	if b.conn != "" {
		board.Connection = b.conn
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	rel := board.Path
	if rel == "" {
		rel = b.freeName(strings.TrimSuffix(fileName(board.Name), ".sql"))
	} else if _, err := cleanBoardPath(rel); err != nil {
		return Board{}, err
	}
	text, err := FormatBoard(board)
	if err != nil {
		return Board{}, err
	}
	if err := writeAtomic(filepath.Join(b.dir(), rel), text); err != nil {
		return Board{}, err
	}
	return b.Load(rel)
}

// freeName is stem.yaml, or stem-2.yaml and on if that is taken.
func (b *Boards) freeName(stem string) string {
	for n := 1; ; n++ {
		name := stem + ".yaml"
		if n > 1 {
			name = stem + "-" + strconv.Itoa(n) + ".yaml"
		}
		if _, err := os.Lstat(filepath.Join(b.dir(), name)); errors.Is(err, fs.ErrNotExist) {
			return name
		}
	}
}

// RenameQuery points every tile showing the saved query from at to
// instead, and says how many boards changed. A board that cannot be read
// is left as it is.
func (b *Boards) RenameQuery(from, to string) (int, error) {
	list, err := b.List()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, info := range list {
		if info.Error != "" {
			continue
		}
		board, err := b.Load(info.Path)
		if err != nil {
			continue
		}
		changed := false
		for i := range board.Tiles {
			if board.Tiles[i].Query == from {
				board.Tiles[i].Query = to
				changed = true
			}
		}
		if !changed {
			continue
		}
		if _, err := b.Save(board); err != nil {
			return n, fmt.Errorf("%s: %w", info.Path, err)
		}
		n++
	}
	return n, nil
}

// RenameConnection moves the boards of the connection from to the
// folder of to, naming it in each, and says how many moved.
func (b *Boards) RenameConnection(from, to string) (int, error) {
	if from == "" || to == "" || from == to {
		return 0, nil
	}
	return b.moveAll(b.For(from), b.For(to))
}

// moveAll moves the boards in src's folder to dst's, naming dst's
// connection in each, and says how many moved. A board that cannot be
// read moves as it is.
func (b *Boards) moveAll(src, dst *Boards) (int, error) {
	entries, err := os.ReadDir(src.dir())
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		if e.IsDir() || !isBoardFile(e.Name()) {
			continue
		}
		name := e.Name()
		if src.sub != dst.sub {
			name = dst.freeName(strings.TrimSuffix(name, filepath.Ext(name)))
		}
		if board, err := src.Load(e.Name()); err == nil {
			board.Path = name
			if _, err := dst.Save(board); err != nil {
				return n, err
			}
			if src.sub != dst.sub {
				if err := os.Remove(filepath.Join(src.dir(), e.Name())); err != nil {
					return n, err
				}
			}
		} else if src.sub != dst.sub {
			if err := os.MkdirAll(dst.dir(), 0o755); err != nil {
				return n, err
			}
			if err := os.Rename(filepath.Join(src.dir(), e.Name()), filepath.Join(dst.dir(), name)); err != nil {
				return n, err
			}
		}
		n++
	}
	if src.sub != dst.sub {
		_ = os.Remove(src.dir())
	}
	return n, nil
}

// Migrate moves boards kept before each connection had its own folder,
// directly in the folder of boards, into the folder of the connection
// each is for: the one it names, or else owner's answer. A board for none
// goes to the UnassignedFolder. It says how many moved.
func (b *Boards) Migrate(owner func(BoardInfo) string) (int, error) {
	top := *b
	top.sub = ""
	list, err := top.List()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, info := range list {
		c := info.Connection
		if c == "" && info.Error == "" && owner != nil {
			c = owner(info)
		}
		dst := b.For(c)
		b.mu.Lock()
		name := dst.freeName(strings.TrimSuffix(info.Path, filepath.Ext(info.Path)))
		err := os.MkdirAll(dst.dir(), 0o755)
		if err == nil {
			err = os.Rename(filepath.Join(b.root, info.Path), filepath.Join(dst.dir(), name))
		}
		b.mu.Unlock()
		if err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// Unassigned counts the boards tied to no connection.
func (b *Boards) Unassigned() int {
	list, err := b.For("").List()
	if err != nil {
		return 0
	}
	return len(list)
}

// Adopt moves every board tied to no connection into the folder of the
// connection named, and says how many moved.
func (b *Boards) Adopt(connection string) (int, error) {
	if strings.TrimSpace(connection) == "" {
		return 0, nil
	}
	return b.moveAll(b.For(""), b.For(connection))
}

// Delete removes the board in rel.
func (b *Boards) Delete(rel string) error {
	rel, err := cleanBoardPath(rel)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return os.Remove(filepath.Join(b.dir(), rel))
}

// writeAtomic puts text in p through a temporary file, so a crash leaves
// the old file or the new one.
func writeAtomic(p string, text []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".rida-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(text); err != nil {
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
