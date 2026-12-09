package main

import (
	"context"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/suberahq/rida/internal/driver"
)

// Correction is a misspelt column or table in a statement that failed,
// with the name it most likely meant, found in the schema. No model is
// asked.
type Correction struct {
	// Wrong is the name as written, Right the one in the schema, and Kind
	// column or table.
	Wrong string `json:"wrong"`
	Right string `json:"right"`
	Kind  string `json:"kind"`
	// Table is the table that has the column, for a column.
	Table string `json:"table"`
	// SQL is the statement with the name corrected.
	SQL string `json:"sql"`
}

var (
	undefinedColumn = regexp.MustCompile(`column "?(?:[\w$]+\.)?"?([\w$]+)"? does not exist`)
	undefinedTable  = regexp.MustCompile(`relation "?(?:[\w$]+\.)?([\w$]+)"? does not exist`)
)

// DidYouMean finds what a statement that failed on an unknown column or
// table most likely meant: the closest name in the schema, among the
// columns of the tables it names, or the tables. It returns nil when no
// name is close enough.
func (s *QueryService) DidYouMean(ctx context.Context, sessionID, sql, message, code string) (*Correction, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var wrong, kind string
	switch {
	case code == "42703":
		if m := undefinedColumn.FindStringSubmatch(message); m != nil {
			wrong, kind = m[1], "column"
		}
	case code == "42P01":
		if m := undefinedTable.FindStringSubmatch(message); m != nil {
			wrong, kind = m[1], "table"
		}
	}
	if wrong == "" {
		return nil, nil
	}
	objs, err := s.mgr.Objects(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	var names []string
	owner := map[string]string{}
	words := sqlWords(sql)
	for _, o := range objs {
		if o.Kind != driver.KindTable && o.Kind != driver.KindView {
			continue
		}
		if kind == "table" {
			names = append(names, o.Name)
			continue
		}
		if !words[strings.ToLower(o.Name)] {
			continue
		}
		cols, err := s.mgr.Columns(ctx, sessionID, o)
		if err != nil {
			continue
		}
		for _, c := range cols {
			if _, seen := owner[c.Name]; !seen {
				names = append(names, c.Name)
			}
			owner[c.Name] = o.Name
		}
	}
	right, ok := closest(wrong, names)
	if !ok {
		return nil, nil
	}
	return &Correction{Wrong: wrong, Right: right, Kind: kind, Table: owner[right], SQL: replaceName(sql, wrong, right)}, nil
}

// sqlWords is the lower-cased words of sql, to see which tables it names.
func sqlWords(sql string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(sql), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '$'
	}) {
		out[w] = true
	}
	return out
}

// closest is the name nearest to wrong, if it is near enough and no other
// is as near.
func closest(wrong string, names []string) (string, bool) {
	w := strings.ToLower(wrong)
	best, bestD, tie := "", 1<<30, false
	for _, n := range names {
		d := editDistance(w, strings.ToLower(n))
		switch {
		case d < bestD:
			best, bestD, tie = n, d, false
		case d == bestD && !strings.EqualFold(n, best):
			tie = true
		}
	}
	limit := max(1, len([]rune(wrong))/3)
	if best == "" || bestD == 0 || bestD > limit || tie {
		return "", false
	}
	return best, true
}

// editDistance counts the edits that turn a into b, a swap of two
// neighbouring letters counting as one.
func editDistance(a, b string) int {
	x, y := []rune(a), []rune(b)
	d := make([][]int, len(x)+1)
	for i := range d {
		d[i] = make([]int, len(y)+1)
		d[i][0] = i
	}
	for j := range d[0] {
		d[0][j] = j
	}
	for i := 1; i <= len(x); i++ {
		for j := 1; j <= len(y); j++ {
			cost := 1
			if x[i-1] == y[j-1] {
				cost = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && x[i-1] == y[j-2] && x[i-2] == y[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(x)][len(y)]
}

// replaceName replaces wrong with right where it stands as a name in sql,
// outside quoted strings and comments.
func replaceName(sql, wrong, right string) string {
	var b strings.Builder
	isName := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '$' }
	rs := []rune(sql)
	for i := 0; i < len(rs); {
		r := rs[i]
		switch {
		case r == '\'':
			// A string ends at a quote that is not doubled.
			j := i + 1
			for j < len(rs) {
				if rs[j] == '\'' {
					if j+1 < len(rs) && rs[j+1] == '\'' {
						j += 2
						continue
					}
					break
				}
				j++
			}
			j = min(j+1, len(rs))
			b.WriteString(string(rs[i:j]))
			i = j
		case r == '-' && i+1 < len(rs) && rs[i+1] == '-':
			j := i
			for j < len(rs) && rs[j] != '\n' {
				j++
			}
			b.WriteString(string(rs[i:j]))
			i = j
		case r == '"':
			j := i + 1
			for j < len(rs) && rs[j] != '"' {
				j++
			}
			word := string(rs[i+1 : min(j, len(rs))])
			if word == wrong {
				b.WriteString(`"` + right + `"`)
			} else {
				b.WriteString(string(rs[i:min(j+1, len(rs))]))
			}
			i = min(j+1, len(rs))
		case isName(r):
			j := i
			for j < len(rs) && isName(rs[j]) {
				j++
			}
			word := string(rs[i:j])
			if strings.EqualFold(word, wrong) {
				b.WriteString(right)
			} else {
				b.WriteString(word)
			}
			i = j
		default:
			b.WriteRune(r)
			i++
		}
	}
	return b.String()
}
