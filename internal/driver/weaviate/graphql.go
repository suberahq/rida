package weaviate

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// token is a piece of a GraphQL document.
type token struct {
	kind     byte // 'n' name, 'p' punctuation, 's' string, 'v' $variable, 'o' other (numbers)
	text     string
	pos, end int
}

// lex cuts a GraphQL document into tokens, leaving out spaces, commas and
// comments.
func lex(s string) []token {
	var out []token
	for i := 0; i < len(s); {
		ch := s[i]
		switch {
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == ',':
			i++
		case ch == '#':
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case strings.HasPrefix(s[i:], `"""`):
			j := strings.Index(s[i+3:], `"""`)
			end := len(s)
			if j >= 0 {
				end = i + 3 + j + 3
			}
			out = append(out, token{'s', s[i:end], i, end})
			i = end
		case ch == '"':
			j := i + 1
			for j < len(s) && s[j] != '"' && s[j] != '\n' {
				if s[j] == '\\' {
					j++
				}
				j++
			}
			end := min(j+1, len(s))
			out = append(out, token{'s', s[i:end], i, end})
			i = end
		case ch == '_' || ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z':
			j := i + 1
			for j < len(s) && (s[j] == '_' || s[j] >= 'a' && s[j] <= 'z' || s[j] >= 'A' && s[j] <= 'Z' || s[j] >= '0' && s[j] <= '9') {
				j++
			}
			out = append(out, token{'n', s[i:j], i, j})
			i = j
		case ch == '$':
			j := i + 1
			for j < len(s) && (s[j] == '_' || s[j] >= 'a' && s[j] <= 'z' || s[j] >= 'A' && s[j] <= 'Z' || s[j] >= '0' && s[j] <= '9') {
				j++
			}
			out = append(out, token{'v', s[i:j], i, j})
			i = j
		case strings.HasPrefix(s[i:], "..."):
			out = append(out, token{'p', "...", i, i + 3})
			i += 3
		case strings.ContainsRune("{}()[]:=@!|&", rune(ch)):
			out = append(out, token{'p', string(ch), i, i + 1})
			i++
		default:
			j := i + 1
			for j < len(s) && (s[j] == '-' || s[j] == '+' || s[j] == '.' || s[j] >= '0' && s[j] <= '9' || s[j] == 'e' || s[j] == 'E') {
				j++
			}
			out = append(out, token{'o', s[i:j], i, j})
			i = j
		}
	}
	return out
}

// selection is the first collection a query reads: the operation (Get,
// Aggregate or Explore), the key its rows come under (an alias, or the
// collection's name), the collection, and the paths of the fields it
// selects, in order.
type selection struct {
	op, key, class string
	fields         []string
}

func firstSelection(doc string) selection {
	toks := lex(doc)
	i := 0
	// query Name($v: T) { … }
	for i < len(toks) && !(toks[i].kind == 'p' && toks[i].text == "{") {
		if toks[i].kind == 'p' && toks[i].text == "(" {
			i = skipGroup(toks, i)
			continue
		}
		i++
	}
	if i+2 >= len(toks) || toks[i+1].kind != 'n' {
		return selection{}
	}
	sel := selection{op: toks[i+1].text}
	i += 2
	if i < len(toks) && toks[i].text == "(" {
		// An operation with its own arguments, as Explore is: its rows
		// are right under it.
		if i = skipGroup(toks, i); i < len(toks) && toks[i].text == "{" {
			sel.fields, _ = fieldPaths(toks, i, "")
		}
		return sel
	}
	if i >= len(toks) || toks[i].text != "{" {
		return selection{}
	}
	i++
	if i >= len(toks) || toks[i].kind != 'n' {
		return selection{}
	}
	sel.key, sel.class = toks[i].text, toks[i].text
	i++
	if i+1 < len(toks) && toks[i].text == ":" && toks[i+1].kind == 'n' {
		sel.class = toks[i+1].text
		i += 2
	}
	if i < len(toks) && toks[i].text == "(" {
		i = skipGroup(toks, i)
	}
	if i < len(toks) && toks[i].text == "{" {
		sel.fields, _ = fieldPaths(toks, i, "")
	}
	return sel
}

// skipGroup returns the index after the bracket group that opens at i.
func skipGroup(toks []token, i int) int {
	open := toks[i].text
	close := map[string]string{"(": ")", "{": "}", "[": "]"}[open]
	depth := 0
	for ; i < len(toks); i++ {
		if toks[i].kind != 'p' {
			continue
		}
		switch toks[i].text {
		case open:
			depth++
		case close:
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return i
}

// fieldPaths lists the leaf paths of the selection set opening at i, and
// the index after it. A field whose set holds a fragment, as a reference
// does, is a leaf: its value is shown whole.
func fieldPaths(toks []token, i int, prefix string) ([]string, int) {
	var out []string
	i++ // {
	for i < len(toks) && toks[i].text != "}" {
		t := toks[i]
		if t.kind == 'p' && t.text == "..." {
			// A fragment at this level: skip it.
			i++
			for i < len(toks) && toks[i].text != "{" && toks[i].text != "}" {
				i++
			}
			if i < len(toks) && toks[i].text == "{" {
				i = skipGroup(toks, i)
			}
			continue
		}
		if t.kind != 'n' {
			i++
			continue
		}
		name := t.text
		i++
		if i+1 < len(toks) && toks[i].text == ":" && toks[i+1].kind == 'n' {
			// alias: field; the answer uses the alias.
			i += 2
		}
		if i < len(toks) && toks[i].text == "(" {
			i = skipGroup(toks, i)
		}
		if i < len(toks) && toks[i].text == "{" {
			end := skipGroup(toks, i)
			if hasFragment(toks[i+1 : end-1]) {
				out = append(out, prefix+name)
			} else {
				sub, _ := fieldPaths(toks, i, prefix+name+".")
				out = append(out, sub...)
			}
			i = end
			continue
		}
		out = append(out, prefix+name)
	}
	return out, i + 1
}

// hasFragment reports whether a selection set's own level spreads a
// fragment.
func hasFragment(toks []token) bool {
	for i := 0; i < len(toks); i++ {
		switch toks[i].text {
		case "{", "(":
			i = skipGroup(toks, i) - 1
		case "...":
			return true
		}
	}
	return false
}

// selectMarker stands in a query Rida writes for the columns it reads,
// which the connection writes out from the collection's properties:
// RIDA_SELECT(title _id), or RIDA_SELECT() for every column.
const selectMarker = "RIDA_SELECT"

// prepare writes out the column marker and binds args to the query's $n
// placeholders.
func (c *wvConn) prepare(ctx context.Context, doc string, args []any) (string, error) {
	sel := firstSelection(doc)
	var cl class
	if strings.Contains(doc, selectMarker) || strings.Contains(doc, "valueRida") {
		var err error
		if cl, err = c.class(ctx, sel.class); err != nil {
			return "", err
		}
	}
	if strings.Contains(doc, selectMarker) {
		// A search by meaning Rida wrote names the vector it compares.
		for _, near := range []string{"nearText: {", "nearObject: {"} {
			if !strings.Contains(doc, near) {
				continue
			}
			target, err := cl.nearTarget(near == "nearText: {")
			if err != nil {
				return "", err
			}
			if target != "" {
				doc = strings.Replace(doc, near, near+"targetVectors: ["+quote(target)+"], ", 1)
			}
		}
	}
	toks := lex(doc)
	var b strings.Builder
	last := 0
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		switch {
		case t.kind == 'n' && t.text == selectMarker && i+1 < len(toks) && toks[i+1].text == "(":
			end := skipGroup(toks, i+1)
			var cols []string
			for _, n := range toks[i+2 : end-1] {
				cols = append(cols, n.text)
			}
			fields, err := cl.selection(c, cols)
			if err != nil {
				return "", err
			}
			b.WriteString(doc[last:t.pos])
			b.WriteString(fields)
			last = toks[end-1].end
			i = end - 1
		case t.kind == 'v' && i >= 2 && toks[i-1].text == ":" && toks[i-2].kind == 'n':
			n, err := strconv.Atoi(t.text[1:])
			if err != nil {
				// A GraphQL variable, not Rida's.
				continue
			}
			if n < 1 || n > len(args) {
				return "", fmt.Errorf("%s has no value bound to it", t.text)
			}
			key := toks[i-2].text
			if key == "valueRida" {
				if key, err = c.valueKey(ctx, cl, pathBefore(toks, i-2)); err != nil {
					return "", err
				}
			}
			lit, err := literal(key, args[n-1])
			if err != nil {
				return "", err
			}
			b.WriteString(doc[last:toks[i-2].pos])
			b.WriteString(key + ": " + lit)
			last = t.end
		}
	}
	b.WriteString(doc[last:])
	return b.String(), nil
}

// pathBefore reads the path: ["a", "b"] nearest before index i.
func pathBefore(toks []token, i int) []string {
	for j := i - 1; j >= 2; j-- {
		if toks[j].kind == 'n' && toks[j].text == "path" && j+2 < len(toks) && toks[j+1].text == ":" && toks[j+2].text == "[" {
			var out []string
			for k := j + 3; k < len(toks) && toks[k].text != "]"; k++ {
				if toks[k].kind == 's' {
					var s string
					if json.Unmarshal([]byte(toks[k].text), &s) == nil {
						out = append(out, s)
					}
				}
			}
			return out
		}
	}
	return nil
}

// valueKey is the value key a filter on path needs, by its property's
// type.
func (c *wvConn) valueKey(ctx context.Context, cl class, path []string) (string, error) {
	if len(path) == 0 {
		return "", fmt.Errorf("a filter without a path")
	}
	name := path[len(path)-1]
	if len(path) >= 3 {
		// A property of a referenced collection: [ref, Collection, prop].
		other, err := c.class(ctx, path[len(path)-2])
		if err != nil {
			return "", err
		}
		cl = other
	}
	if name == "id" || name == "_id" {
		return "valueText", nil
	}
	p, ok := cl.prop(name)
	if !ok {
		return "", fmt.Errorf("%s has no property %s", cl.Name, name)
	}
	switch strings.TrimSuffix(p.DataType[0], "[]") {
	case "text", "string", "uuid":
		return "valueText", nil
	case "int":
		return "valueInt", nil
	case "number":
		return "valueNumber", nil
	case "boolean":
		return "valueBoolean", nil
	case "date":
		return "valueDate", nil
	}
	if p.isRef() {
		return "", fmt.Errorf("%s is a reference; filter on a property of the collection it points to", name)
	}
	return "", fmt.Errorf("Rida cannot filter on %s, which holds %s", name, p.DataType[0])
}

// dateLayouts are the ways a date may be written in a filter.
var dateLayouts = []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02"}

// literal writes a value as the GraphQL literal key takes.
func literal(key string, v any) (string, error) {
	if v == nil {
		return "null", nil
	}
	s := fmt.Sprint(v)
	switch key {
	case "valueInt":
		if _, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err != nil {
			return "", fmt.Errorf("%q is not a whole number", s)
		}
		return strings.TrimSpace(s), nil
	case "valueNumber":
		if _, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err != nil {
			return "", fmt.Errorf("%q is not a number", s)
		}
		return strings.TrimSpace(s), nil
	case "valueBoolean":
		b, err := strconv.ParseBool(strings.TrimSpace(s))
		if err != nil {
			return "", fmt.Errorf("%q is not true or false", s)
		}
		return strconv.FormatBool(b), nil
	case "valueDate":
		for _, l := range dateLayouts {
			if t, err := time.Parse(l, strings.TrimSpace(s)); err == nil {
				q, _ := json.Marshal(t.UTC().Format(time.RFC3339Nano))
				return string(q), nil
			}
		}
		return "", fmt.Errorf("%q is not a date, such as 2026-12-08 or 2026-12-08T10:00:00Z", s)
	}
	switch v.(type) {
	case int, int32, int64, float64, float32, bool:
		return s, nil
	}
	if key != "valueText" && key != "valueString" {
		// An argument such as limit: $1, given as text.
		if _, err := strconv.ParseFloat(s, 64); err == nil {
			return s, nil
		}
		if s == "true" || s == "false" {
			return s, nil
		}
	}
	q, _ := json.Marshal(s)
	return string(q), nil
}
