package main

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/suberahq/rida/internal/driver"
)

// PreviewSelect is the statement browsing with sel runs, with its values
// written in as literals, for reading. What runs binds them.
func (s *QueryService) PreviewSelect(sessionID string, sel driver.Select) (string, error) {
	sql, args, err := s.mgr.SelectSQL(sessionID, sel)
	if err != nil {
		return "", err
	}
	return inlineArgs(sql, args), nil
}

// inlineArgs replaces $1, $2… in sql with the arguments as quoted literals,
// skipping quoted names and strings.
func inlineArgs(sql string, args []any) string {
	var b strings.Builder
	var quote byte
	for i := 0; i < len(sql); i++ {
		ch := sql[i]
		switch {
		case quote != 0:
			if ch == quote {
				quote = 0
			}
		case ch == '"' || ch == '\'':
			quote = ch
		case ch == '$':
			j := i + 1
			for j < len(sql) && sql[j] >= '0' && sql[j] <= '9' {
				j++
			}
			if n, err := strconv.Atoi(sql[i+1 : j]); err == nil && n >= 1 && n <= len(args) {
				b.WriteString("'" + strings.ReplaceAll(fmt.Sprint(args[n-1]), "'", "''") + "'")
				i = j - 1
				continue
			}
		}
		b.WriteByte(ch)
	}
	return b.String()
}
