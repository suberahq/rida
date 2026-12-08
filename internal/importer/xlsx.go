package importer

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"strconv"
	"strings"
	"time"
)

// An .xlsx file is a zip of XML parts: the workbook lists the sheets,
// shared strings hold most text, styles say which numbers are dates, and
// each sheet holds its cells. Only cached values are read; formulas are not
// worked out again.

type xlsxWorkbook struct {
	Pr struct {
		Date1904 bool `xml:"date1904,attr"`
	} `xml:"workbookPr"`
	Sheets []struct {
		Name  string `xml:"name,attr"`
		State string `xml:"state,attr"`
		RID   string `xml:"http://schemas.openxmlformats.org/officeDocument/2006/relationships id,attr"`
	} `xml:"sheets>sheet"`
}

type xlsxRels struct {
	Rels []struct {
		ID     string `xml:"Id,attr"`
		Target string `xml:"Target,attr"`
	} `xml:"Relationship"`
}

type xlsxStyles struct {
	NumFmts []struct {
		ID   int    `xml:"numFmtId,attr"`
		Code string `xml:"formatCode,attr"`
	} `xml:"numFmts>numFmt"`
	Xfs []struct {
		NumFmtID int `xml:"numFmtId,attr"`
	} `xml:"cellXfs>xf"`
}

// richText is a shared or inline string: plain, or in runs.
type richText struct {
	T    string `xml:"t"`
	Runs []struct {
		T string `xml:"t"`
	} `xml:"r"`
}

func (r richText) String() string {
	if len(r.Runs) == 0 {
		return r.T
	}
	var b strings.Builder
	b.WriteString(r.T)
	for _, run := range r.Runs {
		b.WriteString(run.T)
	}
	return b.String()
}

func readXLSX(data []byte) ([]*Sheet, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, errors.New("not an Excel workbook (.xlsx)")
	}
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		files[strings.TrimPrefix(f.Name, "/")] = f
	}
	var wb xlsxWorkbook
	if err := readXML(files, "xl/workbook.xml", &wb); err != nil {
		return nil, err
	}
	var rels xlsxRels
	if err := readXML(files, "xl/_rels/workbook.xml.rels", &rels); err != nil {
		return nil, err
	}
	var shared []string
	if _, ok := files["xl/sharedStrings.xml"]; ok {
		if shared, err = readShared(files["xl/sharedStrings.xml"]); err != nil {
			return nil, err
		}
	}
	dates := map[int]bool{} // style index → shows a date
	if _, ok := files["xl/styles.xml"]; ok {
		var st xlsxStyles
		if err := readXML(files, "xl/styles.xml", &st); err != nil {
			return nil, err
		}
		custom := map[int]string{}
		for _, f := range st.NumFmts {
			custom[f.ID] = f.Code
		}
		for i, xf := range st.Xfs {
			if code, ok := custom[xf.NumFmtID]; ok {
				dates[i] = isDateFormat(code)
			} else {
				dates[i] = builtinDate(xf.NumFmtID)
			}
		}
	}
	target := map[string]string{}
	for _, r := range rels.Rels {
		t, abs := strings.CutPrefix(r.Target, "/")
		if !abs {
			t = path.Join("xl", t)
		}
		target[r.ID] = t
	}
	var sheets []*Sheet
	for _, s := range wb.Sheets {
		if s.State == "hidden" || s.State == "veryHidden" {
			continue
		}
		f, ok := files[target[s.RID]]
		if !ok {
			continue
		}
		sh, err := readSheet(f, shared, dates, wb.Pr.Date1904)
		if err != nil {
			return nil, fmt.Errorf("sheet %s: %w", s.Name, err)
		}
		sh.Name = s.Name
		sheets = append(sheets, sh)
	}
	if len(sheets) == 0 {
		return nil, errors.New("the workbook has no sheets to import")
	}
	return sheets, nil
}

func readXML(files map[string]*zip.File, name string, v any) error {
	f, ok := files[name]
	if !ok {
		return fmt.Errorf("not an Excel workbook: %s is missing", name)
	}
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	return xml.NewDecoder(io.LimitReader(rc, MaxFileBytes)).Decode(v)
}

func readShared(f *zip.File) ([]string, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	dec := xml.NewDecoder(io.LimitReader(rc, 4*MaxFileBytes))
	var out []string
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if se, ok := tok.(xml.StartElement); ok && se.Name.Local == "si" {
			var r richText
			if err := dec.DecodeElement(&r, &se); err != nil {
				return nil, err
			}
			out = append(out, r.String())
		}
	}
}

type xlsxCell struct {
	Ref    string   `xml:"r,attr"`
	Type   string   `xml:"t,attr"`
	Style  int      `xml:"s,attr"`
	Value  string   `xml:"v"`
	Inline richText `xml:"is"`
}

// readSheet reads a worksheet's cells as a stream, so a large sheet is not
// held as XML.
func readSheet(f *zip.File, shared []string, dates map[int]bool, date1904 bool) (*Sheet, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	sh := &Sheet{HiddenRows: map[int]bool{}, HiddenCols: map[int]bool{}}
	dec := xml.NewDecoder(io.LimitReader(rc, 4*MaxFileBytes))
	row := -1
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "col":
			lo, hi, hidden := 0, 0, false
			for _, a := range se.Attr {
				switch a.Name.Local {
				case "min":
					lo, _ = strconv.Atoi(a.Value)
				case "max":
					hi, _ = strconv.Atoi(a.Value)
				case "hidden":
					hidden = a.Value == "1" || a.Value == "true"
				}
			}
			for c := lo; hidden && c <= hi && c <= MaxColumns; c++ {
				sh.HiddenCols[c-1] = true
			}
		case "row":
			row++
			for _, a := range se.Attr {
				switch a.Name.Local {
				case "r":
					if n, err := strconv.Atoi(a.Value); err == nil && n-1 >= row {
						row = n - 1
					}
				case "hidden":
					if a.Value == "1" || a.Value == "true" {
						sh.HiddenRows[row] = true
					}
				}
			}
			if row >= MaxRows {
				return nil, fmt.Errorf("the sheet has more than %d rows", MaxRows)
			}
			for len(sh.Rows) <= row {
				sh.Rows = append(sh.Rows, nil)
			}
		case "c":
			var c xlsxCell
			if err := dec.DecodeElement(&c, &se); err != nil {
				return nil, err
			}
			if row < 0 {
				continue
			}
			col := len(sh.Rows[row])
			if c.Ref != "" {
				if n, _, ok := parseRef(c.Ref); ok {
					col = n
				}
			}
			if col >= MaxColumns {
				return nil, fmt.Errorf("a row has more than %d columns", MaxColumns)
			}
			cell := cellValue(c, shared, dates, date1904)
			for len(sh.Rows[row]) <= col {
				sh.Rows[row] = append(sh.Rows[row], Cell{})
			}
			sh.Rows[row][col] = cell
		}
	}
	return sh, nil
}

func cellValue(c xlsxCell, shared []string, dates map[int]bool, date1904 bool) Cell {
	switch c.Type {
	case "s":
		if i, err := strconv.Atoi(c.Value); err == nil && i >= 0 && i < len(shared) {
			return Cell{Text: shared[i]}
		}
		return Cell{}
	case "inlineStr":
		return Cell{Text: c.Inline.String()}
	case "str", "e":
		return Cell{Text: c.Value}
	case "b":
		return Cell{Text: map[bool]string{true: "true", false: "false"}[c.Value == "1"], Exact: true}
	}
	if c.Value == "" {
		return Cell{}
	}
	if dates[c.Style] {
		if v, err := strconv.ParseFloat(c.Value, 64); err == nil {
			return Cell{Text: excelDate(v, date1904), Exact: true}
		}
	}
	return Cell{Text: c.Value, Exact: true}
}

// excelDate turns a serial date into "2026-12-01", with the time when it
// has one.
func excelDate(v float64, date1904 bool) string {
	base := time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)
	if date1904 {
		base = time.Date(1904, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	days := math.Floor(v)
	secs := math.Round((v - days) * 86400)
	t := base.AddDate(0, 0, int(days)).Add(time.Duration(secs) * time.Second)
	if secs == 0 {
		return t.Format("2006-01-02")
	}
	if days == 0 && !date1904 {
		return t.Format("15:04:05")
	}
	return t.Format("2006-01-02 15:04:05")
}

// builtinDate is whether a built-in number format shows a date or time.
func builtinDate(id int) bool {
	return (id >= 14 && id <= 22) || (id >= 45 && id <= 47) || (id >= 27 && id <= 36) || (id >= 50 && id <= 58)
}

// isDateFormat is whether a custom number format shows a date or time: it
// has d, m, y, h or s outside quotes, brackets and escapes.
func isDateFormat(code string) bool {
	quoted, bracket := false, false
	for i := 0; i < len(code); i++ {
		ch := code[i]
		switch {
		case quoted:
			quoted = ch != '"'
		case bracket:
			bracket = ch != ']'
		case ch == '"':
			quoted = true
		case ch == '[':
			// [h] and [mm] are elapsed time; [Red] and [$-409] are not dates.
			if i+1 < len(code) && strings.ContainsRune("hms", rune(code[i+1]|0x20)) {
				return true
			}
			bracket = true
		case ch == '\\' || ch == '_' || ch == '*':
			i++
		case strings.ContainsRune("dmyhsDMYHS", rune(ch)):
			return true
		}
	}
	return false
}

// parseRef reads a cell reference such as "C12" as a column index and a
// row number.
func parseRef(ref string) (col, row int, ok bool) {
	i := 0
	for i < len(ref) && ref[i] >= 'A' && ref[i] <= 'Z' {
		col = col*26 + int(ref[i]-'A'+1)
		i++
	}
	if i == 0 || col > MaxColumns*10 {
		return 0, 0, false
	}
	if i < len(ref) {
		n, err := strconv.Atoi(ref[i:])
		if err != nil {
			return 0, 0, false
		}
		row = n
	}
	return col - 1, row, true
}

// ColumnName is a column's letters, as a sheet labels it: 0 is A, 26 is AA.
func ColumnName(col int) string {
	var b []byte
	for col++; col > 0; col = (col - 1) / 26 {
		b = append([]byte{byte('A' + (col-1)%26)}, b...)
	}
	return string(b)
}
