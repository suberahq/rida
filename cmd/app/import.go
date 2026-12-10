package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/importer"
	"github.com/suberahq/rida/internal/store"
)

// ImportService reads a file chosen for importing, holds it while its
// rows are mapped to a table's columns, then checks and imports them. A
// file is read once, on this computer, and dropped when the import closes.
type ImportService struct {
	mgr     ImportManager
	history *historyRecorder

	mu    sync.Mutex
	open  map[string]*importState
	count int
}

// ImportManager is the part of core.Manager imports use.
type ImportManager interface {
	Columns(ctx context.Context, sessionID string, o driver.Object) ([]driver.TableColumn, error)
	CheckImport(ctx context.Context, sessionID string, o driver.Object, in driver.ImportRows) (driver.ImportCheck, error)
	ApplyImport(ctx context.Context, sessionID string, o driver.Object, in driver.ImportRows, oneTransaction bool) (driver.ImportResult, error)
}

type importState struct {
	file *importer.File
	// From the last import: the undo script, and the rows left out with why.
	table   string
	undo    []string
	headers []string
	skipped []importSkip
}

type importSkip struct {
	line   int
	cells  []string
	reason string
}

// ImportFile describes a file read for importing.
type ImportFile struct {
	ID     string        `json:"id"`
	Name   string        `json:"name"`
	Format string        `json:"format"`
	Size   int64         `json:"size"`
	Sheets []ImportSheet `json:"sheets"`
	// Text is how a text file was read, and LineEndings what its lines end
	// in; empty for a workbook.
	Text        importer.TextOptions `json:"text"`
	LineEndings string               `json:"lineEndings"`
}

// ImportSheet is a sheet of a workbook, or a text file's one table.
type ImportSheet struct {
	Name string `json:"name"`
	// Rows counts the sheet's non-empty rows.
	Rows   int  `json:"rows"`
	Hidden bool `json:"hidden"` // it has hidden rows or columns
}

// ErrProductionImport is returned when an import is asked for on a
// production connection.
var ErrProductionImport = errors.New("imports are not run on production from Rida yet")

func (s *ImportService) add(f *importer.File) *ImportFile {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		s.open = map[string]*importState{}
	}
	s.count++
	id := "import-" + strconv.Itoa(s.count)
	s.open[id] = &importState{file: f}
	return describeFile(id, f)
}

func describeFile(id string, f *importer.File) *ImportFile {
	out := &ImportFile{ID: id, Name: f.Name, Format: string(f.Format), Size: f.Size, Text: f.Text, LineEndings: f.LineEndings}
	for _, sh := range f.Sheets {
		n := 0
		for _, r := range sh.Rows {
			if slices.ContainsFunc(r, func(c importer.Cell) bool { return strings.TrimSpace(c.Text) != "" }) {
				n++
			}
		}
		out.Sheets = append(out.Sheets, ImportSheet{Name: sh.Name, Rows: n, Hidden: len(sh.HiddenRows)+len(sh.HiddenCols) > 0})
	}
	return out
}

func (s *ImportService) state(id string) (*importState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.open[id]
	if !ok {
		return nil, errors.New("the file is no longer open; choose it again")
	}
	return st, nil
}

// Choose asks for a file and reads it. It returns nil when the dialog was
// cancelled.
func (s *ImportService) Choose() (*ImportFile, error) {
	dir, _ := os.UserHomeDir()
	path, err := application.Get().Dialog.OpenFile().
		SetTitle("Choose a file to import").
		SetDirectory(dir).
		CanChooseFiles(true).
		AddFilter("Spreadsheets and text", "*.csv;*.tsv;*.txt;*.xlsx;*.xlsm").
		PromptForSingleSelection()
	if err != nil || path == "" {
		return nil, err
	}
	return s.Open(path)
}

// Open reads a file by path, as one dropped on the window.
func (s *ImportService) Open(path string) (*ImportFile, error) {
	f, err := importer.Read(path, importer.TextOptions{})
	if err != nil {
		return nil, err
	}
	return s.add(f), nil
}

// Paste reads rows pasted from a spreadsheet or typed as CSV.
func (s *ImportService) Paste(text string) (*ImportFile, error) {
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("nothing was pasted")
	}
	f, err := importer.FromText("Pasted rows", []byte(text), importer.TextOptions{})
	if err != nil {
		return nil, err
	}
	return s.add(f), nil
}

// Reread reads a text file again with other delimiter, quote or encoding.
func (s *ImportService) Reread(id string, opts importer.TextOptions) (*ImportFile, error) {
	st, err := s.state(id)
	if err != nil {
		return nil, err
	}
	if err := st.file.Reread(opts); err != nil {
		return nil, err
	}
	return describeFile(id, st.file), nil
}

// Close forgets a file and what its import left.
func (s *ImportService) Close(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.open, id)
}

// ImportPreview is a sheet as it is in the file, and where its data was
// found.
type ImportPreview struct {
	// HeaderRow is the row the column names are in, or 0 for none;
	// Detected says what was found when it was detected.
	HeaderRow int      `json:"headerRow"`
	Detected  string   `json:"detected"`
	Range     string   `json:"range"`
	Headers   []string `json:"headers"`
	DataRows  int      `json:"dataRows"`
	// Raw are the first rows of the sheet as they are, with sheet row
	// numbers, to choose the header from.
	Raw        []ImportRawRow `json:"raw"`
	RawColumns []string       `json:"rawColumns"`
	// SheetRows is the number of rows in the sheet.
	SheetRows int `json:"sheetRows"`
	// Samples are the first values of each column.
	Samples [][]string `json:"samples"`
	// Dates and Decimal are what the values suggest; DateExample is a date
	// that shows the order.
	Dates       string `json:"dates"`
	DatesSure   bool   `json:"datesSure"`
	DateExample string `json:"dateExample"`
	Decimal     string `json:"decimal"`
}

// ImportRawRow is one row of a sheet as it is.
type ImportRawRow struct {
	Line   int      `json:"line"`
	Cells  []string `json:"cells"`
	Hidden bool     `json:"hidden"`
}

const rawRows = 12

// Preview finds the data in a sheet of an open file.
func (s *ImportService) Preview(id string, o importer.Options) (*ImportPreview, error) {
	st, err := s.state(id)
	if err != nil {
		return nil, err
	}
	tb, err := st.file.Table(o)
	if err != nil {
		return nil, err
	}
	sh := st.file.Sheets[o.Sheet]
	p := &ImportPreview{HeaderRow: tb.HeaderRow, Detected: tb.Detected, Range: tb.Range, Headers: tb.Headers,
		DataRows: len(tb.Rows), SheetRows: len(sh.Rows), Samples: [][]string{}, Raw: []ImportRawRow{}, RawColumns: []string{}}
	// The rows shown start a little above the header, so titles above it
	// show too, and run into the data.
	first := 0
	if tb.HeaderRow > 3 {
		first = tb.HeaderRow - 3
	}
	for _, c := range tb.Cols {
		p.RawColumns = append(p.RawColumns, importer.ColumnName(c))
	}
	for r := first; r < len(sh.Rows) && len(p.Raw) < rawRows; r++ {
		row := ImportRawRow{Line: r + 1, Hidden: sh.HiddenRows[r], Cells: make([]string, len(tb.Cols))}
		for j, c := range tb.Cols {
			if c < len(sh.Rows[r]) {
				row.Cells[j] = sh.Rows[r][c].Text
			}
		}
		p.Raw = append(p.Raw, row)
	}
	var values []string
	for j := range tb.Headers {
		var col []string
		for i, r := range tb.Rows {
			if !r[j].Exact {
				values = append(values, r[j].Text)
			}
			if i < 3 {
				col = append(col, r[j].Text)
			}
		}
		p.Samples = append(p.Samples, col)
	}
	g := importer.GuessValues(values)
	p.Dates, p.DatesSure, p.DateExample, p.Decimal = g.Dates, g.DatesSure, g.DateExample, g.Decimal
	return p, nil
}

// ImportRequest is what to import: which part of the file, how to read
// its values, where each column goes, and what to do with rows already in
// the table.
type ImportRequest struct {
	Options importer.Options      `json:"options"`
	Values  importer.ValueOptions `json:"values"`
	// Mapping is, for each column of the file, the table column it goes
	// in, or "" to leave it out.
	Mapping        []string             `json:"mapping"`
	OnMatch        driver.ImportOnMatch `json:"onMatch"`
	OneTransaction bool                 `json:"oneTransaction"`
}

// built is a request's rows, ready for the driver.
type built struct {
	table     *importer.Table
	rows      driver.ImportRows
	fileCols  []int // the file column of each imported column
	dates     int   // values for date columns
	datesRead int   // of those, read as dates
}

func (s *ImportService) build(ctx context.Context, sessionID string, st *importState, o driver.Object, req ImportRequest) (*built, error) {
	tb, err := st.file.Table(req.Options)
	if err != nil {
		return nil, err
	}
	if len(req.Mapping) != len(tb.Headers) {
		return nil, errors.New("the columns changed; map them again")
	}
	cols, err := s.mgr.Columns(ctx, sessionID, o)
	if err != nil {
		return nil, err
	}
	types := map[string]string{}
	for _, c := range cols {
		types[c.Name] = c.Type
	}
	b := &built{table: tb, rows: driver.ImportRows{OnMatch: req.OnMatch}}
	var kinds []importer.Kind
	for j, target := range req.Mapping {
		if target == "" {
			continue
		}
		typ, ok := types[target]
		if !ok {
			return nil, fmt.Errorf("%s has no column %s", o.Name, target)
		}
		b.rows.Columns = append(b.rows.Columns, target)
		b.fileCols = append(b.fileCols, j)
		kinds = append(kinds, importer.KindOf(typ))
	}
	if len(b.rows.Columns) == 0 {
		return nil, errors.New("no column of the file is mapped to the table")
	}
	b.rows.Rows = make([][]*string, len(tb.Rows))
	for i, r := range tb.Rows {
		vals := make([]*string, len(b.fileCols))
		for k, j := range b.fileCols {
			v, ok := importer.Convert(r[j], kinds[k], req.Values)
			if kinds[k] == importer.KindDate && v != nil {
				b.dates++
				if ok {
					b.datesRead++
				}
			}
			vals[k] = v
		}
		b.rows.Rows[i] = vals
	}
	return b, nil
}

// ImportCheckView is what importing would do, for the map columns step.
type ImportCheckView struct {
	Rows     int      `json:"rows"`
	Columns  []string `json:"columns"`
	Unmapped []string `json:"unmapped"`
	// Counts of rows by what is wrong with them.
	TypeProblems     int `json:"typeProblems"`
	RequiredProblems int `json:"requiredProblems"`
	OtherProblems    int `json:"otherProblems"`
	ProblemRows      int `json:"problemRows"`
	// Problems are the first few, with the file's row numbers.
	Problems   []ImportProblem `json:"problems"`
	Missing    []string        `json:"missing"`
	Match      []string        `json:"match"`
	Duplicates int             `json:"duplicates"`
	Existing   int             `json:"existing"`
	WillAdd    int             `json:"willAdd"`
	WillUpdate int             `json:"willUpdate"`
	WillSkip   int             `json:"willSkip"`
	Triggers   []string        `json:"triggers"`
	Preview    [][]*string     `json:"preview"`
	Dates      int             `json:"dates"`
	DatesRead  int             `json:"datesRead"`
	// NoUndo says why the import cannot be undone, when it cannot.
	NoUndo string `json:"noUndo"`
}

// ImportProblem is a row that would not import.
type ImportProblem struct {
	Line    int    `json:"line"`
	Column  string `json:"column"`
	Message string `json:"message"`
}

const shownProblems = 200

// problemKind sorts a row problem: "type", "required" or "other".
func problemKind(msg string) string {
	switch {
	case strings.Contains(msg, " is not a valid "), strings.HasPrefix(msg, "Not a valid value for "), strings.HasPrefix(msg, "Out of range for "):
		return "type"
	case strings.HasSuffix(msg, " cannot be NULL."), strings.Contains(msg, " needs a value"):
		return "required"
	}
	return "other"
}

func (s *ImportService) view(b *built, ch driver.ImportCheck) *ImportCheckView {
	v := &ImportCheckView{Rows: len(b.rows.Rows), Columns: b.rows.Columns, Unmapped: []string{}, Problems: []ImportProblem{},
		Missing: ch.Missing, Match: ch.Match, Duplicates: len(ch.Duplicates), Existing: len(ch.Existing),
		Triggers: ch.Triggers, Preview: ch.Preview, Dates: b.dates, DatesRead: b.datesRead, NoUndo: ch.NoUndo}
	for j, h := range b.table.Headers {
		if !slices.Contains(b.fileCols, j) {
			v.Unmapped = append(v.Unmapped, h)
		}
	}
	seen := map[int]map[string]bool{}
	for _, p := range ch.Problems {
		if seen[p.Change] == nil {
			seen[p.Change] = map[string]bool{}
		}
		k := problemKind(p.Message)
		if !seen[p.Change][k] {
			seen[p.Change][k] = true
			switch k {
			case "type":
				v.TypeProblems++
			case "required":
				v.RequiredProblems++
			default:
				v.OtherProblems++
			}
		}
		if len(v.Problems) < shownProblems {
			v.Problems = append(v.Problems, ImportProblem{Line: b.table.Lines[p.Change], Column: p.Column, Message: p.Message})
		}
	}
	v.ProblemRows = len(seen)
	v.WillSkip = v.ProblemRows + v.Duplicates
	switch b.rows.OnMatch {
	case driver.ImportUpdate:
		v.WillUpdate = v.Existing
	default:
		v.WillSkip += v.Existing
	}
	v.WillAdd = max(v.Rows-v.WillSkip-v.WillUpdate, 0)
	if len(ch.Missing) > 0 {
		v.WillAdd, v.WillUpdate, v.WillSkip = 0, 0, v.Rows
	}
	return v
}

// Check says what importing would do, changing nothing.
func (s *ImportService) Check(ctx context.Context, sessionID, id string, o driver.Object, req ImportRequest) (*ImportCheckView, error) {
	st, err := s.state(id)
	if err != nil {
		return nil, err
	}
	b, err := s.build(ctx, sessionID, st, o, req)
	if err != nil {
		return nil, err
	}
	ch, err := s.mgr.CheckImport(ctx, sessionID, o, b.rows)
	if err != nil {
		return nil, err
	}
	return s.view(b, ch), nil
}

// ImportResultView is what an import did.
type ImportResultView struct {
	Committed bool    `json:"committed"`
	Error     string  `json:"error"`
	ElapsedMs float64 `json:"elapsedMs"`
	Added     int     `json:"added"`
	Updated   int     `json:"updated"`
	// Rows left out, by why.
	SkippedExisting  int `json:"skippedExisting"`
	SkippedDuplicate int `json:"skippedDuplicate"`
	Failed           int `json:"failed"`
	NotWritten       int `json:"notWritten"`
	// Skipped are the first rows left out, with the first file columns
	// imported and the reason.
	Skipped        []ImportSkipped `json:"skipped"`
	SkippedTotal   int             `json:"skippedTotal"`
	SkippedHeaders []string        `json:"skippedHeaders"`
	// UndoRows is how many rows the undo script restores; 0 when there is
	// none.
	UndoRows  int             `json:"undoRows"`
	Check     ImportCheckView `json:"check"`
	Range     string          `json:"range"`
	Statement string          `json:"statement"`
}

// ImportSkipped is a row left out of an import.
type ImportSkipped struct {
	Line   int      `json:"line"`
	Cells  []string `json:"cells"`
	Reason string   `json:"reason"`
}

// Run imports the rows. On a production connection, or one Rida does not
// know, it refuses.
func (s *ImportService) Run(ctx context.Context, sessionID, id string, o driver.Object, req ImportRequest) (*ImportResultView, error) {
	c, ok := s.history.connection(sessionID)
	if !ok || c.Environment == store.EnvProduction {
		return nil, ErrProductionImport
	}
	st, err := s.state(id)
	if err != nil {
		return nil, err
	}
	b, err := s.build(ctx, sessionID, st, o, req)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	res, err := s.mgr.ApplyImport(ctx, sessionID, o, b.rows, req.OneTransaction)
	out := &ImportResultView{ElapsedMs: float64(time.Since(started).Microseconds()) / 1000, Range: b.table.Range,
		Statement: res.Statement, Check: *s.view(b, res.Check), Skipped: []ImportSkipped{}}
	if err != nil && res.Statement == "" {
		// Refused before anything was written.
		return nil, err
	}
	out.Committed = err == nil || len(res.Added)+len(res.Updated) > 0
	if err != nil {
		out.Error = err.Error()
	}
	out.Added, out.Updated = len(res.Added), len(res.Updated)
	out.SkippedExisting = len(res.Check.Existing)
	if req.OnMatch == driver.ImportUpdate {
		out.SkippedExisting = 0
	}
	out.SkippedExisting += len(res.Conflicts)
	out.SkippedDuplicate = len(res.Check.Duplicates)
	out.Failed = out.Check.ProblemRows
	out.NotWritten = len(res.FailedRows)

	// Why each row was left out, in file order.
	reasons := map[int]string{}
	matchName := strings.Join(res.Check.Match, ", ")
	for _, p := range res.Check.Problems {
		if _, ok := reasons[p.Change]; !ok {
			reasons[p.Change] = p.Message
		}
	}
	for i, j := range res.Check.Duplicates {
		reasons[i] = fmt.Sprintf("Same %s as file row %d", matchName, b.table.Lines[j])
	}
	if req.OnMatch != driver.ImportUpdate {
		for i, key := range res.Check.Existing {
			reasons[i] = fmt.Sprintf("%s already in %s (%s)", capitalize(matchName), o.Name, key)
		}
	}
	for _, i := range res.Conflicts {
		reasons[i] = fmt.Sprintf("%s was added to %s by someone else during the import", capitalize(matchName), o.Name)
	}
	for _, i := range res.FailedRows {
		reasons[i] = "Not imported: " + err.Error()
	}
	shown := min(2, len(b.fileCols))
	for j := range shown {
		out.SkippedHeaders = append(out.SkippedHeaders, b.table.Headers[b.fileCols[j]])
	}
	var skipped []importSkip
	for i, r := range b.table.Rows {
		reason, ok := reasons[i]
		if !ok {
			continue
		}
		cells := make([]string, len(r))
		for j, c := range r {
			cells[j] = c.Text
		}
		skipped = append(skipped, importSkip{line: b.table.Lines[i], cells: cells, reason: reason})
		if len(out.Skipped) < shownProblems {
			first := make([]string, shown)
			for j := range shown {
				first[j] = r[b.fileCols[j]].Text
			}
			out.Skipped = append(out.Skipped, ImportSkipped{Line: b.table.Lines[i], Cells: first, Reason: reason})
		}
	}
	out.SkippedTotal = len(skipped)
	if len(res.Undo) > 0 {
		out.UndoRows = out.Added + out.Updated
	}
	s.mu.Lock()
	st.table, st.undo, st.headers, st.skipped = displayTable(o), res.Undo, b.table.Headers, skipped
	s.mu.Unlock()
	return out, nil
}

func displayTable(o driver.Object) string {
	if o.Schema == "" {
		return o.Name
	}
	return o.Schema + "." + o.Name
}

func capitalize(s string) string {
	if s == "" {
		return "The key"
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// SaveUndo asks where to save the last import's undo script and writes it.
// It returns the path, or "" when cancelled.
func (s *ImportService) SaveUndo(id string) (string, error) {
	st, err := s.state(id)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	table, undo := st.table, st.undo
	s.mu.Unlock()
	if len(undo) == 0 {
		return "", errors.New("this import has no undo script")
	}
	return saveText(time.Now().UTC().Format("20060102150405")+"_undo_import_"+fileSlug(table)+".sql", "SQL",
		undoText(table, undo, time.Now()))
}

// SaveSkipped asks where to save the rows the last import left out, as CSV
// with the file's columns and the reason, and writes them.
func (s *ImportService) SaveSkipped(id string) (string, error) {
	st, err := s.state(id)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	headers, skipped, name := st.headers, st.skipped, st.file.Name
	s.mu.Unlock()
	if len(skipped) == 0 {
		return "", errors.New("no rows were left out")
	}
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	w.Write(append(append([]string{"Row"}, headers...), "Reason"))
	for _, sk := range skipped {
		w.Write(append(append([]string{strconv.Itoa(sk.line)}, sk.cells...), sk.reason))
	}
	w.Flush()
	base := strings.TrimSuffix(name, ".xlsx")
	base = strings.TrimSuffix(strings.TrimSuffix(base, ".csv"), ".xlsm")
	return saveText(fileSlug(base)+"_skipped.csv", "CSV", buf.String())
}

func fileSlug(s string) string {
	slug := strings.Trim(unsafeFileChars.ReplaceAllString(strings.ToLower(s), "_"), "_")
	if slug == "" {
		return "import"
	}
	return slug
}
