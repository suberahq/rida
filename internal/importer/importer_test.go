package importer

import (
	"archive/zip"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func texts(rows [][]Cell) string {
	var out []string
	for _, r := range rows {
		var cells []string
		for _, c := range r {
			cells = append(cells, c.Text)
		}
		out = append(out, strings.Join(cells, "|"))
	}
	return strings.Join(out, "\n")
}

func TestText(t *testing.T) {
	for _, tc := range []struct {
		name, in, delim, want, endings string
	}{
		{"comma", "a,b\n1,\"x, \"\"y\"\"\"\n", ",", "a|b\n1|x, \"y\"", "LF"},
		{"semicolon crlf", "a;b\r\n1,5;2\r\n", ";", "a|b\n1,5|2", "CRLF"},
		{"tabs from a spreadsheet", "Email\tName\na@x\tA\n", "\t", "Email|Name\na@x|A", "LF"},
		{"newline in quotes", "a,b\n\"one\ntwo\",3", ",", "a|b\none\ntwo|3", "LF"},
		{"old mac", "a,b\r1,2\r", ",", "a|b\n1|2", "CR"},
		{"blank line", "a,b\n\n1,2\n", ",", "a|b\n\n1|2", "LF"},
	} {
		f, err := FromText("x.csv", []byte(tc.in), TextOptions{})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := texts(f.Sheets[0].Rows); got != tc.want || f.Text.Delimiter != tc.delim || f.LineEndings != tc.endings {
			t.Errorf("%s: got %q (delimiter %q, %s), want %q (%q, %s)", tc.name, got, f.Text.Delimiter, f.LineEndings, tc.want, tc.delim, tc.endings)
		}
	}
	// Windows-1252, as an older Excel saves CSV: not valid UTF-8.
	f, err := FromText("x.csv", []byte("name\nJ\xfcri\n"), TextOptions{})
	if err != nil || f.Text.Encoding != "windows-1252" || f.Sheets[0].Rows[1][0].Text != "Jüri" {
		t.Errorf("windows-1252: %v %q %v", err, f.Text.Encoding, f.Sheets[0].Rows)
	}
	// UTF-16 with a byte order mark.
	f, err = FromText("x.csv", []byte("\xff\xfea\x00,\x00b\x00"), TextOptions{})
	if err != nil || f.Text.Encoding != "utf-16le" || texts(f.Sheets[0].Rows) != "a|b" {
		t.Errorf("utf-16: %v %q %q", err, f.Text.Encoding, texts(f.Sheets[0].Rows))
	}
}

func TestTable(t *testing.T) {
	in := "Customer list, exported 1 Dec 2026\n\nEmail,Full name,Signup date,Country,Lifetime value\n" +
		"t.lepp@example.com,T. Lepp,01.12.2026,EE,412.50\na.berg@example.com,A. Berg,01.12.2026,SE,88.00\n\n" +
		"j.ozols@example.com,J. Ozols,13.12.2026,LV,\"1,204.10\"\n"
	f, err := FromText("c.csv", []byte(in), TextOptions{})
	if err != nil {
		t.Fatal(err)
	}
	tb, err := f.Table(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if tb.HeaderRow != 3 || strings.Join(tb.Headers, ",") != "Email,Full name,Signup date,Country,Lifetime value" {
		t.Errorf("header %d %q", tb.HeaderRow, tb.Headers)
	}
	if tb.Detected != "Rows 1 and 2 look like a title and a blank line, so Rida starts at row 3." {
		t.Errorf("detected %q", tb.Detected)
	}
	if len(tb.Rows) != 3 || fmt.Sprint(tb.Lines) != "[4 5 7]" || tb.Range != "A3:E7" {
		t.Errorf("rows %d lines %v range %s", len(tb.Rows), tb.Lines, tb.Range)
	}
	// A range, and no header.
	tb, err = f.Table(Options{Range: "B4:C5", HeaderRow: -1})
	if err != nil || strings.Join(tb.Headers, ",") != "Column B,Column C" || texts(tb.Rows) != "T. Lepp|01.12.2026\nA. Berg|01.12.2026" {
		t.Errorf("range: %v %q %q", err, tb.Headers, texts(tb.Rows))
	}
	if _, err := f.Table(Options{Range: "E3:A1"}); err == nil {
		t.Error("a backwards range was accepted")
	}
	// Data from the first row: no header.
	f, _ = FromText("n.csv", []byte("1,2\n3,4\n"), TextOptions{})
	tb, _ = f.Table(Options{})
	if tb.HeaderRow != 0 || len(tb.Rows) != 2 || tb.Headers[0] != "Column A" {
		t.Errorf("no header: %d %d %q", tb.HeaderRow, len(tb.Rows), tb.Headers)
	}
	// Repeated names are told apart.
	f, _ = FromText("d.csv", []byte("a,a\n1,2\n"), TextOptions{})
	tb, _ = f.Table(Options{HeaderRow: 1})
	if strings.Join(tb.Headers, ",") != "a,a (2)" {
		t.Errorf("duplicate names: %q", tb.Headers)
	}
}

func TestValues(t *testing.T) {
	g := GuessValues([]string{"01.12.2026", "13.12.2026", "412.50", "1,204.10"})
	if g.Dates != "dmy" || !g.DatesSure || g.DateExample != "13.12.2026" || g.Decimal != "." {
		t.Errorf("guess %+v", g)
	}
	if g := GuessValues([]string{"12/25/2026", "1.204,10", "12,5"}); g.Dates != "mdy" || g.Decimal != "," {
		t.Errorf("guess %+v", g)
	}
	if g := GuessValues([]string{"01.02.2026"}); g.Dates != "dmy" || g.DatesSure {
		t.Errorf("ambiguous guess %+v", g)
	}
	dot := ValueOptions{Dates: "dmy", Decimal: "."}
	comma := ValueOptions{Dates: "mdy", Decimal: ","}
	for _, tc := range []struct {
		in   Cell
		kind Kind
		o    ValueOptions
		want string
		ok   bool
	}{
		{Cell{Text: "1,204.10"}, KindNumber, dot, "1204.10", true},
		{Cell{Text: "1.204,10"}, KindNumber, comma, "1204.10", true},
		{Cell{Text: "1 204,5"}, KindNumber, comma, "1204.5", true},
		{Cell{Text: "1204.1"}, KindNumber, comma, "1204.1", true}, // Exact below; text keeps the rule
		{Cell{Text: "1204.1", Exact: true}, KindNumber, comma, "1204.1", true},
		{Cell{Text: "abc"}, KindNumber, dot, "abc", true},
		{Cell{Text: "01.12.2026"}, KindDate, dot, "2026-12-01", true},
		{Cell{Text: "12/01/26 9:05"}, KindDate, comma, "2026-12-01 09:05:00", true},
		{Cell{Text: "2026-12-01T10:00:00Z"}, KindDate, dot, "2026-12-01T10:00:00Z", true},
		{Cell{Text: "31.31.2026"}, KindDate, dot, "31.31.2026", false},
		{Cell{Text: "01.12.2026"}, KindDate, ValueOptions{Dates: "text"}, "01.12.2026", true},
		{Cell{Text: " x "}, KindText, dot, " x ", true},
		{Cell{Text: ""}, KindText, dot, "", true},
	} {
		v, ok := Convert(tc.in, tc.kind, tc.o)
		got := "NULL"
		if v != nil {
			got = *v
		}
		if tc.in.Text == "1204.1" && !tc.in.Exact {
			tc.want = "12041" // a comma decimal mark makes the dot a thousands separator
		}
		if got != tc.want || ok != tc.ok {
			t.Errorf("Convert(%+v, %d, %+v) = %q %v, want %q %v", tc.in, tc.kind, tc.o, got, ok, tc.want, tc.ok)
		}
	}
	if v, _ := Convert(Cell{Text: " "}, KindText, ValueOptions{EmptyNull: true}); v != nil {
		t.Error("an empty cell was not NULL")
	}
	if v, _ := Convert(Cell{Text: ""}, KindNumber, ValueOptions{}); v != nil {
		t.Error("an empty number was not NULL")
	}
	for typ, want := range map[string]Kind{"int8": KindNumber, "numeric(12,2)": KindNumber, "timestamp with time zone": KindDate,
		"date": KindDate, "bool": KindBool, "text": KindText, "int4[]": KindText, "double precision": KindNumber, "interval": KindText, "float8": KindNumber} {
		if KindOf(typ) != want {
			t.Errorf("KindOf(%q) = %d", typ, KindOf(typ))
		}
	}
}

// writeXLSX builds a small workbook the way Excel lays one out.
func writeXLSX(t *testing.T, parts map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range parts {
		w, _ := zw.Create(name)
		w.Write([]byte(body))
	}
	zw.Close()
	p := filepath.Join(t.TempDir(), "book.xlsx")
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestXLSX(t *testing.T) {
	const ns = `xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"`
	p := writeXLSX(t, map[string]string{
		"xl/workbook.xml": `<workbook ` + ns + `><sheets>
			<sheet name="Customers" sheetId="1" r:id="rId1"/><sheet name="Secret" sheetId="2" state="hidden" r:id="rId2"/>
			<sheet name="Notes" sheetId="3" r:id="rId3"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
			<Relationship Id="rId1" Target="worksheets/sheet1.xml"/><Relationship Id="rId2" Target="worksheets/sheet2.xml"/>
			<Relationship Id="rId3" Target="/xl/worksheets/sheet3.xml"/></Relationships>`,
		"xl/sharedStrings.xml": `<sst ` + ns + `><si><t>Email</t></si><si><t>Signup</t></si><si><r><t>Lifetime </t></r><r><t>value</t></r></si>
			<si><t>t.lepp@example.com</t></si><si><t>01.12.2026</t></si></sst>`,
		"xl/styles.xml": `<styleSheet ` + ns + `><numFmts count="1"><numFmt numFmtId="164" formatCode="dd/mm/yyyy;@"/></numFmts>
			<cellXfs count="3"><xf numFmtId="0"/><xf numFmtId="164"/><xf numFmtId="4"/></cellXfs></styleSheet>`,
		"xl/worksheets/sheet1.xml": `<worksheet ` + ns + `><cols><col min="4" max="4" hidden="1"/></cols><sheetData>
			<row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="s"><v>1</v></c><c r="C1" t="s"><v>2</v></c><c r="D1" t="inlineStr"><is><t>Secret</t></is></c></row>
			<row r="2"><c r="A2" t="s"><v>3</v></c><c r="B2" s="1"><v>46357</v></c><c r="C2" s="2"><v>1204.1</v></c><c r="D2"><v>1</v></c></row>
			<row r="3" hidden="1"><c r="A3" t="inlineStr"><is><t>hidden@example.com</t></is></c></row>
			<row r="5"><c r="A5" t="str"><v>formula@example.com</v></c><c r="B5" t="s"><v>4</v></c><c r="C5" t="b"><v>1</v></c></row>
			</sheetData></worksheet>`,
		"xl/worksheets/sheet2.xml": `<worksheet ` + ns + `><sheetData/></worksheet>`,
		"xl/worksheets/sheet3.xml": `<worksheet ` + ns + `><sheetData><row r="1"><c t="inlineStr"><is><t>note</t></is></c></row></sheetData></worksheet>`,
	})
	f, err := Read(p, TextOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Sheets) != 2 || f.Sheets[0].Name != "Customers" || f.Sheets[1].Name != "Notes" || f.Format != FormatExcel {
		t.Fatalf("sheets %+v", f.Sheets)
	}
	tb, err := f.Table(Options{SkipHidden: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(tb.Headers, ",") != "Email,Signup,Lifetime value" || tb.HeaderRow != 1 {
		t.Errorf("headers %q, row %d", tb.Headers, tb.HeaderRow)
	}
	if got := texts(tb.Rows); got != "t.lepp@example.com|2026-12-01|1204.1\nformula@example.com|01.12.2026|true" {
		t.Errorf("rows %q", got)
	}
	if !tb.Rows[0][1].Exact || !tb.Rows[0][2].Exact || tb.Rows[1][1].Exact {
		t.Errorf("exact flags %+v", tb.Rows)
	}
	if fmt.Sprint(tb.Lines) != "[2 5]" {
		t.Errorf("lines %v", tb.Lines)
	}
	// Hidden rows and columns are kept when asked.
	tb, _ = f.Table(Options{})
	if len(tb.Headers) != 4 || len(tb.Rows) != 3 {
		t.Errorf("with hidden: %q %d", tb.Headers, len(tb.Rows))
	}
	if _, err := Read(filepath.Join(t.TempDir(), "x.xls"), TextOptions{}); err == nil {
		t.Error("a missing .xls read")
	}
	if !isDateFormat("dd/mm/yyyy;@") || isDateFormat(`#,##0.00 "kr"`) || !isDateFormat("[h]:mm") || isDateFormat("[Red]0.00") {
		t.Error("isDateFormat")
	}
	if excelDate(46357, false) != "2026-12-01" || excelDate(46357.5, false) != "2026-12-01 12:00:00" {
		t.Errorf("excelDate %s %s", excelDate(46357, false), excelDate(46357.5, false))
	}
	if ColumnName(0) != "A" || ColumnName(25) != "Z" || ColumnName(26) != "AA" {
		t.Error("ColumnName")
	}
}
