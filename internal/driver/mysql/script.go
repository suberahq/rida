package mysql

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
	"unicode"
)

// script reads a file of statements as MySQL's own client does: a
// statement ends at the delimiter outside quotes and comments, DELIMITER
// lines change the delimiter, and plain comments are dropped while
// /*!…*/ comments, which the server runs, are kept.
type script struct {
	r     *bufio.Reader
	delim string
	// comment, when set, is given each -- comment line's text.
	comment func(string)
	// read counts the bytes read.
	read int64
}

func newScript(r io.Reader) *script {
	return &script{r: bufio.NewReaderSize(r, 1<<16), delim: ";"}
}

// errScriptOpen is a script that ends inside a quote or a comment.
var errScriptOpen = errors.New("the script ends inside a quoted value or a comment: it was cut short")

// next returns the next statement, without its delimiter; io.EOF after
// the last.
func (s *script) next() (string, error) {
	var buf bytes.Buffer
	const (
		normal = iota
		single
		double
		backtick
		block
	)
	state := normal
	lineStart := true
	keep := false // the block comment being read is kept
	for {
		b, err := s.r.ReadByte()
		if err == io.EOF {
			if state != normal {
				return "", errScriptOpen
			}
			if st := strings.TrimSpace(buf.String()); st != "" && !onlyComments(st) {
				return st, nil
			}
			return "", io.EOF
		}
		if err != nil {
			return "", err
		}
		s.read++
		switch state {
		case single, double, backtick:
			buf.WriteByte(b)
			quote := map[int]byte{single: '\'', double: '"', backtick: '`'}[state]
			if b == '\\' && state != backtick {
				if n, err := s.r.ReadByte(); err == nil {
					s.read++
					buf.WriteByte(n)
				}
				continue
			}
			if b == quote {
				state = normal
			}
			continue
		case block:
			if keep {
				buf.WriteByte(b)
			}
			if b == '*' {
				if p, _ := s.r.Peek(1); len(p) == 1 && p[0] == '/' {
					_, _ = s.r.ReadByte()
					s.read++
					if keep {
						buf.WriteByte('/')
					} else {
						buf.WriteByte(' ')
					}
					state = normal
				}
			}
			continue
		}

		// Normal text.
		if lineStart && (b == ' ' || b == '\t' || b == '\r') {
			buf.WriteByte(b)
			continue
		}
		if lineStart && (b == 'D' || b == 'd') && strings.TrimSpace(buf.String()) == "" {
			if p, _ := s.r.Peek(9); len(p) == 9 && strings.EqualFold("D"+string(p), "DELIMITER ") {
				line, _ := s.r.ReadString('\n')
				s.read += int64(len(line))
				if d := strings.TrimSpace(line[9:]); d != "" {
					s.delim = d
				}
				buf.Reset()
				lineStart = true
				continue
			}
		}
		lineStart = b == '\n'
		switch b {
		case '\'':
			state = single
		case '"':
			state = double
		case '`':
			state = backtick
		case '#':
			s.skipLine(false)
			buf.WriteByte('\n')
			lineStart = true
			continue
		case '-':
			if p, _ := s.r.Peek(2); len(p) >= 1 && p[0] == '-' && (len(p) == 1 || p[1] == ' ' || p[1] == '\t' || p[1] == '\n' || p[1] == '\r') {
				_, _ = s.r.ReadByte()
				s.read++
				s.skipLine(true)
				buf.WriteByte('\n')
				lineStart = true
				continue
			}
		case '/':
			if p, _ := s.r.Peek(2); len(p) >= 1 && p[0] == '*' {
				keep = len(p) == 2 && (p[1] == '!' || p[1] == '+')
				_, _ = s.r.ReadByte()
				s.read++
				if keep {
					buf.WriteString("/*")
				}
				state = block
				continue
			}
		}
		buf.WriteByte(b)
		if state == normal && bytes.HasSuffix(buf.Bytes(), []byte(s.delim)) {
			st := strings.TrimSpace(string(buf.Bytes()[:buf.Len()-len(s.delim)]))
			buf.Reset()
			lineStart = false
			if st != "" && !onlyComments(st) {
				return st, nil
			}
		}
	}
}

// skipLine reads to the end of the line, giving a -- comment's text.
func (s *script) skipLine(dashes bool) {
	line, _ := s.r.ReadString('\n')
	s.read += int64(len(line))
	if dashes && s.comment != nil {
		s.comment(strings.TrimSpace(line))
	}
}

// onlyComments is a statement with nothing left but space.
func onlyComments(st string) bool {
	return strings.IndexFunc(st, func(r rune) bool { return !unicode.IsSpace(r) }) < 0
}
