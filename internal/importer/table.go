package importer

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Options say which part of a file is the data.
type Options struct {
	// Sheet is the index of the sheet to read.
	Sheet int `json:"sheet"`
	// HeaderRow is the sheet row holding the column names, counting from 1;
	// 0 detects it, and -1 means the file has none.
	HeaderRow int `json:"headerRow"`
	// Range limits the cells read, as "A3:E2421"; empty reads the whole
	// sheet.
	Range string `json:"range"`
	// SkipHidden leaves out hidden rows and columns of a workbook.
	SkipHidden bool `json:"skipHidden"`
}

// Table is the data part of a sheet: names for its columns, and its rows.
type Table struct {
	// HeaderRow is the sheet row the names came from, or 0 for none.
	HeaderRow int
	// Detected says what was found when HeaderRow was detected, in words.
	Detected string
	// Range is the cells read, as "A3:E2421".
	Range   string
	Headers []string
	// Cols are the sheet column index of each column.
	Cols []int
	Rows [][]Cell
	// Lines are the sheet row number of each row, counting from 1.
	Lines []int
}

type cellRange struct{ c0, r0, c1, r1 int } // 0-based, inclusive

var rangeRE = regexp.MustCompile(`^([A-Za-z]{1,3})([0-9]+)?(?::([A-Za-z]{1,3})([0-9]+)?)?$`)

func parseRange(s string) (cellRange, error) {
	m := rangeRE.FindStringSubmatch(strings.ReplaceAll(strings.TrimSpace(s), "$", ""))
	if m == nil {
		return cellRange{}, fmt.Errorf("%q is not a cell range such as A3:E2421", s)
	}
	col := func(letters string) int {
		n, _, _ := parseRef(strings.ToUpper(letters))
		return n
	}
	row := func(digits string, otherwise int) int {
		if digits == "" {
			return otherwise
		}
		n, _ := strconv.Atoi(digits)
		return n - 1
	}
	r := cellRange{c0: col(m[1]), r0: row(m[2], 0), c1: col(m[1]), r1: MaxRows}
	if m[3] != "" {
		r.c1, r.r1 = col(m[3]), row(m[4], MaxRows)
	}
	if r.c1 < r.c0 || r.r1 < r.r0 || r.r0 < 0 {
		return cellRange{}, fmt.Errorf("%q is not a cell range such as A3:E2421", s)
	}
	return r, nil
}

// Table finds the data in a sheet of the file.
func (f *File) Table(o Options) (*Table, error) {
	if o.Sheet < 0 || o.Sheet >= len(f.Sheets) {
		return nil, errors.New("no such sheet")
	}
	sh := f.Sheets[o.Sheet]
	rg := cellRange{0, 0, max(sh.Width()-1, 0), len(sh.Rows) - 1}
	if o.Range != "" {
		r, err := parseRange(o.Range)
		if err != nil {
			return nil, err
		}
		rg.c0, rg.r0 = r.c0, r.r0
		rg.c1, rg.r1 = min(r.c1, rg.c1), min(r.r1, rg.r1)
	}
	hidden := func(m map[int]bool, i int) bool { return o.SkipHidden && m[i] }
	var cols []int
	for c := rg.c0; c <= rg.c1; c++ {
		if !hidden(sh.HiddenCols, c) {
			cols = append(cols, c)
		}
	}
	cell := func(r, c int) Cell {
		if r < len(sh.Rows) && c < len(sh.Rows[r]) {
			return sh.Rows[r][c]
		}
		return Cell{}
	}
	t := &Table{}
	header := o.HeaderRow - 1 // index into rows; -1 none
	switch {
	case o.HeaderRow == 0:
		header, t.Detected = detectHeader(sh, rg, cols, hidden)
	case o.HeaderRow < 0:
		header = -1
	case header < rg.r0 || header > rg.r1:
		return nil, fmt.Errorf("row %d is outside the cells read", o.HeaderRow)
	}
	first := rg.r0
	if header >= 0 {
		first = header + 1
		t.HeaderRow = header + 1
	}
	// Columns empty in the header and in every row are left out at the end.
	last := -1
	for r := max(header, rg.r0); r <= rg.r1 && r < len(sh.Rows); r++ {
		if hidden(sh.HiddenRows, r) {
			continue
		}
		for j, c := range cols {
			if strings.TrimSpace(cell(r, c).Text) != "" {
				last = max(last, j)
			}
		}
	}
	cols = cols[:last+1]
	t.Cols = cols
	seen := map[string]int{}
	for _, c := range cols {
		name := ""
		if header >= 0 {
			name = strings.TrimSpace(cell(header, c).Text)
		}
		if name == "" {
			name = "Column " + ColumnName(c)
		}
		// Two columns with one name get told apart.
		if n := seen[name]; n > 0 {
			seen[name]++
			name = fmt.Sprintf("%s (%d)", name, n+1)
		} else {
			seen[name] = 1
		}
		t.Headers = append(t.Headers, name)
	}
	for r := first; r <= rg.r1 && r < len(sh.Rows); r++ {
		if hidden(sh.HiddenRows, r) {
			continue
		}
		row := make([]Cell, len(cols))
		empty := true
		for j, c := range cols {
			row[j] = cell(r, c)
			empty = empty && strings.TrimSpace(row[j].Text) == ""
		}
		if empty {
			continue
		}
		t.Rows = append(t.Rows, row)
		t.Lines = append(t.Lines, r+1)
	}
	if len(cols) > 0 {
		end := rg.r0 + 1
		if n := len(t.Lines); n > 0 {
			end = t.Lines[n-1]
		}
		start := rg.r0 + 1
		if header >= 0 {
			start = header + 1
		}
		t.Range = fmt.Sprintf("%s%d:%s%d", ColumnName(cols[0]), start, ColumnName(cols[len(cols)-1]), end)
	}
	return t, nil
}

// detectHeader finds the column names: the first row filled across most
// columns with distinct words rather than numbers or dates. Title lines and
// blank lines above it are skipped. It says what it found.
func detectHeader(sh *Sheet, rg cellRange, cols []int, hidden func(map[int]bool, int) bool) (int, string) {
	filled := func(r int) (n int, texts []string) {
		if r >= len(sh.Rows) {
			return 0, nil
		}
		for _, c := range cols {
			if c < len(sh.Rows[r]) {
				if v := strings.TrimSpace(sh.Rows[r][c].Text); v != "" {
					n++
					texts = append(texts, v)
				}
			}
		}
		return n, texts
	}
	// How wide the data is: the most filled cells in a row near the top.
	width := 0
	var rows []int
	for r := rg.r0; r <= rg.r1 && r < len(sh.Rows) && len(rows) < 30; r++ {
		if !hidden(sh.HiddenRows, r) {
			rows = append(rows, r)
			n, _ := filled(r)
			width = max(width, n)
		}
	}
	if width == 0 {
		return -1, ""
	}
	need := max(1, (width*6+9)/10)
	for _, r := range rows {
		n, texts := filled(r)
		if n < need {
			continue
		}
		distinct := map[string]bool{}
		names := true
		for _, v := range texts {
			if looksLikeValue(v) || distinct[v] {
				names = false
				break
			}
			distinct[v] = true
		}
		if !names {
			// The first full row holds data: the file has no header.
			return -1, "The first row holds data rather than names, so the columns are named by letter."
		}
		return r, describeSkipped(rows, r, filled)
	}
	return -1, ""
}

// describeSkipped says why the rows above the header were left out.
func describeSkipped(rows []int, header int, filled func(int) (int, []string)) string {
	var what []string
	for _, r := range rows {
		if r >= header {
			break
		}
		if n, _ := filled(r); n == 0 {
			what = append(what, "a blank line")
		} else {
			what = append(what, "a title")
		}
	}
	switch {
	case len(what) == 0:
		return ""
	case len(what) == 1:
		return fmt.Sprintf("Row %d looks like %s, so Rida starts at row %d.", rows[0]+1, what[0], header+1)
	case len(what) == 2:
		return fmt.Sprintf("Rows %d and %d look like %s and %s, so Rida starts at row %d.", rows[0]+1, rows[1]+1, what[0], what[1], header+1)
	default:
		return fmt.Sprintf("The first %d rows look like titles and notes, so Rida starts at row %d.", len(what), header+1)
	}
}

var valueRE = regexp.MustCompile(`^[-+]?[\d.,\s'%$€£]+$|^\d{1,4}[./-]\d{1,2}[./-]\d{1,4}`)

// looksLikeValue is whether a cell reads as a number or a date rather than
// a column's name.
func looksLikeValue(s string) bool {
	return valueRE.MatchString(s) || s == "true" || s == "false"
}
