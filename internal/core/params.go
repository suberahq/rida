package core

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/suberahq/rida/internal/driver"
)

// A parameter in SQL is :name, a colon and an identifier, outside strings,
// quoted identifiers, comments and dollar-quoted bodies. "::" is a cast,
// ":=" an assignment and a[lo:hi] a slice, so none of them starts one.

// paramSpan is one :name in SQL, at sql[start:end].
type paramSpan struct {
	name       string
	start, end int
}

// scanParams finds the :name parameters in sql, in order.
func scanParams(sql string) []paramSpan {
	var out []paramSpan
	n := len(sql)
	for i := 0; i < n; {
		c := sql[i]
		switch {
		case c == '-' && i+1 < n && sql[i+1] == '-':
			for i < n && sql[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < n && sql[i+1] == '*':
			// Block comments nest in PostgreSQL.
			depth := 0
			for i < n {
				if sql[i] == '/' && i+1 < n && sql[i+1] == '*' {
					depth++
					i += 2
				} else if sql[i] == '*' && i+1 < n && sql[i+1] == '/' {
					depth--
					i += 2
					if depth == 0 {
						break
					}
				} else {
					i++
				}
			}
		case c == '\'':
			// E'…' strings take backslash escapes.
			escapes := i > 0 && (sql[i-1] == 'E' || sql[i-1] == 'e') && (i < 2 || !isIdentByte(sql[i-2]))
			i++
			for i < n {
				if escapes && sql[i] == '\\' {
					i += 2
					continue
				}
				if sql[i] == '\'' {
					if i+1 < n && sql[i+1] == '\'' {
						i += 2
						continue
					}
					break
				}
				i++
			}
			i++
		case c == '"':
			i++
			for i < n && sql[i] != '"' {
				i++
			}
			i++
		case c == '$' && (i == 0 || !isIdentByte(sql[i-1])):
			tag, ok := dollarTag(sql[i:])
			if !ok {
				i++
				continue
			}
			end := strings.Index(sql[i+len(tag):], tag)
			if end < 0 {
				return out
			}
			i += 2*len(tag) + end
		case c == ':':
			if i+1 < n && (sql[i+1] == ':' || sql[i+1] == '=') {
				i += 2
				continue
			}
			j := i + 1
			// After a name, "]" or ")" it is an array slice, as in a[lo:hi].
			slice := i > 0 && (isIdentByte(sql[i-1]) || sql[i-1] == ']' || sql[i-1] == ')')
			if j < n && isIdentStart(sql[j]) && !slice {
				for j < n && isIdentByte(sql[j]) {
					j++
				}
				out = append(out, paramSpan{name: sql[i+1 : j], start: i, end: j})
			}
			i = j
		default:
			i++
		}
	}
	return out
}

// dollarTag reads the $tag$ that opens a dollar-quoted string at the start
// of s, if there is one.
func dollarTag(s string) (string, bool) {
	for j := 1; j < len(s); j++ {
		if s[j] == '$' {
			return s[:j+1], true
		}
		if !(isIdentStart(s[j]) || (j > 1 && s[j] >= '0' && s[j] <= '9')) {
			return "", false
		}
	}
	return "", false
}

func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}

func isIdentByte(c byte) bool { return isIdentStart(c) || (c >= '0' && c <= '9') || c == '$' }

// Params lists the :name parameters in sql, each once, in the order they
// first appear.
func Params(sql string) []string {
	seen := map[string]bool{}
	var names []string
	for _, p := range scanParams(sql) {
		if !seen[p.name] {
			seen[p.name] = true
			names = append(names, p.name)
		}
	}
	return names
}

// typeName is what a parameter's declared type may look like: a name of
// words, an optional precision and array brackets ("int", "numeric(12,2)",
// "timestamp with time zone", "text[]"), and nothing that ends the cast.
var typeName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_ .]*(\(\s*\d+\s*(,\s*\d+\s*)?\))?(\[\])*$`)

// ValidType reports whether typ may be used as a parameter's type.
func ValidType(typ string) bool { return typ == "" || typeName.MatchString(typ) }

// BindParams replaces each :name in sql with the dialect's placeholder,
// read as types[name] when that is set, and returns the values in
// placeholder order: values[name], or nil for NULL. The same name is one
// placeholder however often it appears.
func BindParams(sql string, values map[string]*string, types map[string]string, d driver.Dialect) (string, []any, error) {
	spans := scanParams(sql)
	if len(spans) == 0 {
		return sql, nil, nil
	}
	index := map[string]int{}
	var args []any
	var b strings.Builder
	last := 0
	for _, p := range spans {
		n, ok := index[p.name]
		if !ok {
			v, has := values[p.name]
			if !has {
				return "", nil, fmt.Errorf("no value for :%s", p.name)
			}
			typ := strings.TrimSpace(types[p.name])
			if !ValidType(typ) {
				return "", nil, fmt.Errorf(":%s has a type Rida cannot use: %q", p.name, typ)
			}
			if v == nil {
				args = append(args, nil)
			} else {
				args = append(args, *v)
			}
			n = len(args)
			index[p.name] = n
		}
		b.WriteString(sql[last:p.start])
		ph := d.Placeholder(n)
		if typ := strings.TrimSpace(types[p.name]); typ != "" {
			ph = d.Cast(ph, typ)
		}
		b.WriteString(ph)
		last = p.end
	}
	b.WriteString(sql[last:])
	return b.String(), args, nil
}
