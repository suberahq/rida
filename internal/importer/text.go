package importer

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/unicode"
)

// TextOptions say how to read delimited text. Empty fields are detected.
type TextOptions struct {
	// Delimiter is one character: ",", ";", "\t" or "|", say.
	Delimiter string `json:"delimiter"`
	// Quote is the character around values holding delimiters: `"` or "'".
	Quote string `json:"quote"`
	// Encoding is "utf-8", "utf-16le", "utf-16be" or "windows-1252".
	Encoding string `json:"encoding"`
}

// Encodings are the encodings offered, by name.
var Encodings = []string{"utf-8", "utf-16le", "utf-16be", "windows-1252"}

// decode turns bytes into text, detecting the encoding from a byte order
// mark, or from whether the bytes are valid UTF-8, when enc is empty.
func decode(data []byte, enc string) (string, string, error) {
	if enc == "" {
		switch {
		case bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}):
			enc = "utf-8"
		case bytes.HasPrefix(data, []byte{0xFF, 0xFE}):
			enc = "utf-16le"
		case bytes.HasPrefix(data, []byte{0xFE, 0xFF}):
			enc = "utf-16be"
		case utf8.Valid(data):
			enc = "utf-8"
		default:
			enc = "windows-1252"
		}
	}
	var out []byte
	var err error
	switch enc {
	case "utf-8":
		out = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
		if !utf8.Valid(out) {
			return "", enc, errors.New("the file is not valid UTF-8; choose another encoding")
		}
	case "utf-16le":
		out, err = unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewDecoder().Bytes(data)
	case "utf-16be":
		out, err = unicode.UTF16(unicode.BigEndian, unicode.UseBOM).NewDecoder().Bytes(data)
	case "windows-1252":
		out, err = charmap.Windows1252.NewDecoder().Bytes(data)
	default:
		return "", enc, fmt.Errorf("unknown encoding %q", enc)
	}
	if err != nil {
		return "", enc, fmt.Errorf("reading as %s: %w", enc, err)
	}
	return string(out), enc, nil
}

// normalizeLines makes every line end in \n, and says what they ended in.
func normalizeLines(text string) (string, string) {
	crlf := strings.Count(text, "\r\n")
	lf := strings.Count(text, "\n") - crlf
	cr := strings.Count(text, "\r") - crlf
	switch {
	case crlf >= lf && crlf >= cr && crlf > 0:
		return strings.ReplaceAll(text, "\r\n", "\n"), "CRLF"
	case cr > lf:
		return strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n"), "CR"
	default:
		return text, "LF"
	}
}

// detectDelimiter picks the character that splits the first lines into the
// same number of fields most often, outside quotes.
func detectDelimiter(text string) string {
	lines := strings.SplitN(text, "\n", 21)
	if len(lines) > 20 {
		lines = lines[:20]
	}
	best, bestScore := ",", -1
	for _, d := range []string{"\t", ";", ",", "|"} {
		counts := map[int]int{}
		for _, l := range lines {
			if strings.TrimSpace(l) == "" {
				continue
			}
			n := countOutsideQuotes(l, d[0])
			if n > 0 {
				counts[n]++
			}
		}
		// The most lines agreeing on one count, more fields breaking ties.
		for n, lines := range counts {
			if score := lines*100 + n; score > bestScore {
				best, bestScore = d, score
			}
		}
	}
	return best
}

func countOutsideQuotes(line string, d byte) int {
	n, quoted := 0, false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '"':
			quoted = !quoted
		case d:
			if !quoted {
				n++
			}
		}
	}
	return n
}

// parseDelimited splits text into rows of fields. A quoted field may hold
// delimiters, newlines and doubled quotes; a stray quote inside an unquoted
// field is kept as it is.
func parseDelimited(text, delim, quote string) ([][]Cell, error) {
	if len([]rune(delim)) != 1 {
		return nil, errors.New("the delimiter must be one character")
	}
	if len([]rune(quote)) != 1 {
		return nil, errors.New("the quote must be one character")
	}
	d, q := []rune(delim)[0], []rune(quote)[0]
	var rows [][]Cell
	var row []Cell
	var field strings.Builder
	quoted, atStart := false, true
	end := func() {
		row = append(row, Cell{Text: field.String()})
		field.Reset()
		atStart = true
	}
	rs := []rune(text)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case quoted:
			if r == q {
				if i+1 < len(rs) && rs[i+1] == q {
					field.WriteRune(q)
					i++
				} else {
					quoted = false
				}
			} else {
				field.WriteRune(r)
			}
		case r == q && atStart:
			quoted, atStart = true, false
		case r == d:
			end()
		case r == '\n':
			end()
			rows = append(rows, row)
			row = nil
			if len(rows) > MaxRows {
				return nil, fmt.Errorf("the file has more than %d rows", MaxRows)
			}
		default:
			field.WriteRune(r)
			atStart = false
		}
	}
	if field.Len() > 0 || len(row) > 0 {
		end()
		rows = append(rows, row)
	}
	// A line with nothing on it is one empty cell; an empty row reads better.
	for i, r := range rows {
		if len(r) == 1 && r[0].Text == "" {
			rows[i] = nil
		}
		if len(r) > MaxColumns {
			return nil, fmt.Errorf("row %d has more than %d columns; is the delimiter right?", i+1, MaxColumns)
		}
	}
	return rows, nil
}
