package main

import (
	"bufio"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
)

// Exported is a result written to a file.
type Exported struct {
	// Path is where, with the home folder as ~.
	Path string `json:"path"`
	Rows int64  `json:"rows"`
}

// exportBatch is how many rows are read from the spool at a time.
const exportBatch = 5000

// ExportResult saves a query's whole result to a file the user picks: CSV,
// or JSON for a .json name. name is the file's name without the extension,
// such as the table's. It returns "" for the path when the user cancels.
func (s *QueryService) ExportResult(queryID, name, format string) (Exported, error) {
	p, err := s.mgr.Progress(queryID)
	if err != nil {
		return Exported{}, err
	}
	if p.State == core.StateRunning {
		return Exported{}, errors.New("the query is still running")
	}
	if len(p.Columns) == 0 {
		return Exported{}, errors.New("the statement returned no rows to export")
	}
	ext := ".csv"
	if format == "json" {
		ext = ".json"
	}
	dir, _ := os.UserHomeDir()
	path, err := application.Get().Dialog.SaveFile().
		SetFilename(exportName(name, time.Now()) + ext).
		SetDirectory(filepath.Join(dir, "Downloads")).
		CanCreateDirectories(true).
		PromptForSingleSelection()
	if err != nil || path == "" {
		return Exported{}, err
	}
	n, err := writeResult(path, p.Columns, p.Rows, func(offset, limit int64) ([][]*string, error) {
		return s.mgr.Rows(queryID, offset, limit)
	})
	if err != nil {
		_ = os.Remove(path)
		return Exported{}, err
	}
	return Exported{Path: shownPath(path), Rows: n}, nil
}

var unsafeName = regexp.MustCompile(`[^\w.-]+`)

// exportName is a file name for a result: its name and the date.
func exportName(name string, at time.Time) string {
	name = strings.Trim(unsafeName.ReplaceAllString(strings.TrimSpace(name), "-"), "-.")
	if name == "" {
		name = "rida-result"
	}
	if len(name) > 60 {
		name = name[:60]
	}
	return name + "-" + at.Format("2006-01-02")
}

// writeResult writes rows to path, CSV or JSON by its extension, reading
// them from read a batch at a time. It returns how many it wrote.
func writeResult(path string, cols []driver.Column, total int64, read func(offset, limit int64) ([][]*string, error)) (int64, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	w := bufio.NewWriter(f)
	var n int64
	if strings.EqualFold(filepath.Ext(path), ".json") {
		n, err = resultJSON(w, cols, total, read)
	} else {
		n, err = resultCSV(w, cols, total, read)
	}
	err = errors.Join(err, w.Flush(), f.Close())
	if err != nil {
		return 0, fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	return n, nil
}

func eachBatch(total int64, read func(offset, limit int64) ([][]*string, error), each func([]*string) error) (int64, error) {
	var n int64
	for n < total {
		rows, err := read(n, min(exportBatch, total-n))
		if err != nil {
			return n, err
		}
		if len(rows) == 0 {
			break
		}
		for _, r := range rows {
			if err := each(r); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, nil
}

// resultCSV writes a header of column names, then the rows; NULL is an
// empty field.
func resultCSV(w io.Writer, cols []driver.Column, total int64, read func(offset, limit int64) ([][]*string, error)) (int64, error) {
	c := csv.NewWriter(w)
	head := make([]string, len(cols))
	for i, col := range cols {
		head[i] = col.Name
	}
	if err := c.Write(head); err != nil {
		return 0, err
	}
	rec := make([]string, len(cols))
	n, err := eachBatch(total, read, func(r []*string) error {
		for i := range rec {
			rec[i] = ""
			if i < len(r) && r[i] != nil {
				rec[i] = *r[i]
			}
		}
		return c.Write(rec)
	})
	c.Flush()
	return n, errors.Join(err, c.Error())
}

// resultJSON writes an array with an object per row. Numbers and booleans
// are JSON numbers and booleans; everything else is a string, and NULL is
// null. A column name that repeats gets a suffix, so no value is lost.
func resultJSON(w io.Writer, cols []driver.Column, total int64, read func(offset, limit int64) ([][]*string, error)) (int64, error) {
	keys := make([][]byte, len(cols))
	seen := map[string]int{}
	for i, col := range cols {
		k := col.Name
		if seen[k]++; seen[k] > 1 {
			k = fmt.Sprintf("%s_%d", k, seen[k])
		}
		keys[i], _ = json.Marshal(k)
	}
	if _, err := io.WriteString(w, "["); err != nil {
		return 0, err
	}
	var buf []byte
	first := true
	n, err := eachBatch(total, read, func(r []*string) error {
		buf = buf[:0]
		if !first {
			buf = append(buf, ',')
		}
		first = false
		buf = append(buf, "\n  {"...)
		for i, k := range keys {
			if i > 0 {
				buf = append(buf, ", "...)
			}
			buf = append(buf, k...)
			buf = append(buf, ": "...)
			var v *string
			if i < len(r) {
				v = r[i]
			}
			buf = appendJSONValue(buf, cols[i].Type, v)
		}
		buf = append(buf, '}')
		_, err := w.Write(buf)
		return err
	})
	if err != nil {
		return n, err
	}
	end := "]\n"
	if n > 0 {
		end = "\n]\n"
	}
	_, err = io.WriteString(w, end)
	return n, err
}

var jsonNumber = regexp.MustCompile(`^-?(0|[1-9]\d*)(\.\d+)?([eE][+-]?\d+)?$`)

func appendJSONValue(buf []byte, typ string, v *string) []byte {
	if v == nil {
		return append(buf, "null"...)
	}
	switch strings.ToLower(typ) {
	case "int2", "int4", "int8", "float4", "float8", "numeric", "oid":
		if jsonNumber.MatchString(*v) {
			return append(buf, *v...)
		}
	case "bool":
		if *v == "t" || *v == "true" {
			return append(buf, "true"...)
		}
		if *v == "f" || *v == "false" {
			return append(buf, "false"...)
		}
	case "json", "jsonb":
		if json.Valid([]byte(*v)) {
			return append(buf, *v...)
		}
	}
	b, _ := json.Marshal(*v)
	return append(buf, b...)
}
