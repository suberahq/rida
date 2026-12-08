// Package importer reads rows from files for importing into a table: CSV
// and other delimited text, rows pasted from a spreadsheet, and Excel
// workbooks (.xlsx). It finds where the data starts, and turns numbers and
// dates written for people into the forms a database reads.
//
// Everything here works on the computer Rida runs on; nothing is sent
// anywhere.
package importer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Limits on what is read, so a huge file fails clearly rather than filling
// memory.
const (
	MaxFileBytes = 200 << 20
	MaxRows      = 1_000_000
	MaxColumns   = 1_000
)

// Format is the kind of file rows came from.
type Format string

const (
	FormatText  Format = "text" // CSV, TSV and other delimited text
	FormatExcel Format = "xlsx"
)

// Cell is one value as the file holds it.
type Cell struct {
	Text string
	// Exact is true when Text is already in the form a database reads:
	// a number or date an Excel cell stores as such, not as text.
	Exact bool
}

// Sheet is one table of cells: a worksheet, or the whole of a text file.
type Sheet struct {
	Name string
	// Rows are the sheet's rows from its first, so Rows[i] is row i+1. A
	// row may be shorter than others.
	Rows       [][]Cell
	HiddenRows map[int]bool // by index into Rows
	HiddenCols map[int]bool // by column index
}

// Width is the number of columns of the widest row.
func (s *Sheet) Width() int {
	w := 0
	for _, r := range s.Rows {
		w = max(w, len(r))
	}
	return w
}

// File is a file read for importing.
type File struct {
	Name   string
	Format Format
	Size   int64
	Sheets []*Sheet
	// Text is how a text file was read: detected unless given.
	Text TextOptions
	// LineEndings of a text file: "LF", "CRLF" or "CR".
	LineEndings string

	raw []byte
}

// ErrUnsupported is returned for a file of a kind Rida cannot read.
var ErrUnsupported = errors.New("Rida reads .csv, .tsv, .txt and .xlsx files")

// Read reads a file by path. Text options left empty are detected.
func Read(path string, opts TextOptions) (*File, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if st.Size() > MaxFileBytes {
		return nil, fmt.Errorf("the file is %d MB; Rida imports files up to %d MB", st.Size()>>20, MaxFileBytes>>20)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	name := filepath.Base(path)
	switch strings.ToLower(filepath.Ext(path)) {
	case ".xlsx", ".xlsm":
		sheets, err := readXLSX(data)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", name, err)
		}
		return &File{Name: name, Format: FormatExcel, Size: int64(len(data)), Sheets: sheets}, nil
	case ".csv", ".tsv", ".txt", ".tab", ".psv", "":
		return FromText(name, data, opts)
	case ".xls", ".ods", ".numbers":
		return nil, fmt.Errorf("%w. Save %s as .xlsx or .csv first", ErrUnsupported, name)
	default:
		return nil, ErrUnsupported
	}
}

// FromText reads delimited text: a file's bytes, or rows pasted from a
// spreadsheet (tab separated).
func FromText(name string, data []byte, opts TextOptions) (*File, error) {
	f := &File{Name: name, Format: FormatText, Size: int64(len(data)), raw: data}
	return f, f.Reread(opts)
}

// Reread reads a text file again with other options.
func (f *File) Reread(opts TextOptions) error {
	if f.Format != FormatText {
		return errors.New("only text files have text options")
	}
	text, enc, err := decode(f.raw, opts.Encoding)
	if err != nil {
		return err
	}
	opts.Encoding = enc
	text, f.LineEndings = normalizeLines(text)
	if opts.Delimiter == "" {
		opts.Delimiter = detectDelimiter(text)
	}
	if opts.Quote == "" {
		opts.Quote = `"`
	}
	rows, err := parseDelimited(text, opts.Delimiter, opts.Quote)
	if err != nil {
		return err
	}
	f.Text = opts
	name := strings.TrimSuffix(f.Name, filepath.Ext(f.Name))
	if name == "" {
		name = "Rows"
	}
	f.Sheets = []*Sheet{{Name: name, Rows: rows, HiddenRows: map[int]bool{}, HiddenCols: map[int]bool{}}}
	return nil
}
