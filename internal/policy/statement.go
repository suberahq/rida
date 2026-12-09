package policy

import (
	"regexp"
	"slices"
	"strings"
)

// Kind is what a statement does, as far as a policy cares.
type Kind string

const (
	// KindRead only reads.
	KindRead Kind = "read"
	// KindWrite changes rows and reports how many: INSERT, UPDATE, DELETE,
	// MERGE, COPY into a table, TRUNCATE.
	KindWrite Kind = "write"
	// KindCall runs code that may change anything, without saying how many
	// rows: CALL, DO, EXECUTE, and statements Rida does not know.
	KindCall Kind = "call"
	// KindSchema changes the schema: CREATE, ALTER, DROP, COMMENT, GRANT,
	// REVOKE, REINDEX, SELECT INTO.
	KindSchema Kind = "schema"
	// KindMaintenance changes no rows or schema but takes locks or writes
	// statistics: VACUUM, ANALYZE, CLUSTER, REFRESH, LOCK.
	KindMaintenance Kind = "maintenance"
	// KindSession controls the session: BEGIN, COMMIT, SET, SAVEPOINT.
	KindSession Kind = "session"
)

// Statement is one statement of what was typed.
type Statement struct {
	// Text is the statement as written, without a trailing semicolon.
	Text string
	// Words are its first keywords, upper case: "DELETE FROM", "DROP TABLE".
	Words string
	Kind  Kind
	// Verb is the command that changes rows, for a write: "UPDATE".
	Verb string
	// Where is true when an UPDATE or DELETE has a WHERE clause.
	Where bool
	// Unlocks is true for a statement that would make a read-only session
	// writable: SET ... read_only off, BEGIN READ WRITE, RESET ALL.
	Unlocks bool
	// clean is Text with comments removed and quoted text blanked.
	clean string
}

// Changes says whether the statement may change anything in the database.
func (s Statement) Changes() bool {
	return s.Kind != KindRead && s.Kind != KindSession
}

var (
	keyword    = regexp.MustCompile(`^[A-Za-z_]+`)
	nameWord   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*`)
	whereWord  = regexp.MustCompile(`(?i)\bwhere\b`)
	modifyWord = regexp.MustCompile(`(?i)\b(insert|update|delete|merge)\b`)
	selectInto = regexp.MustCompile(`(?i)^select\b.*?\binto\b\s+(?:temp(?:orary)?\s+|unlogged\s+|table\s+)*[A-Za-z_"#\[]`)
	// txWords follow BEGIN when it begins a transaction rather than a
	// block of T-SQL.
	txWords = map[string]bool{"": true, "TRAN": true, "TRANSACTION": true, "WORK": true, "ISOLATION": true, "READ": true,
		"DEFERRABLE": true, "NOT": true, "DISTRIBUTED": true}
	analyzeOpt  = regexp.MustCompile(`(?i)^\(([^)]*)\)`)
	readOnlyOff = regexp.MustCompile(`(?i)^(set\s+(@@)?(session[\s.]+|local\s+|global[\s.]+)?(default_)?(transaction|tx)_read_only|set\s+session\s+characteristics|reset\s+(all|(default_)?transaction_read_only)\b|discard\s+all|(begin|start\s+transaction)\b.*\bread\s+write\b|set\s+((session|global)\s+)?transaction\b.*\bread\s+write\b)`)
	copyFrom    = regexp.MustCompile(`(?i)^copy\b.*\bfrom\b`)
)

var kinds = map[string]Kind{
	"select": KindRead, "with": KindRead, "values": KindRead, "table": KindRead, "show": KindRead,
	"fetch": KindRead, "declare": KindRead, "close": KindRead, "move": KindRead,
	"insert": KindWrite, "update": KindWrite, "delete": KindWrite, "merge": KindWrite,
	"truncate": KindWrite, "copy": KindWrite,
	"call": KindCall, "do": KindCall, "execute": KindCall,
	"create": KindSchema, "alter": KindSchema, "drop": KindSchema, "comment": KindSchema,
	"grant": KindSchema, "revoke": KindSchema, "reindex": KindSchema, "security": KindSchema,
	"import": KindSchema, "rename": KindSchema,
	// MySQL's own.
	"replace": KindWrite, "describe": KindRead, "desc": KindRead, "help": KindRead,
	"use": KindSession, "xa": KindSession,
	"optimize": KindMaintenance, "repair": KindMaintenance, "check": KindMaintenance,
	"checksum": KindMaintenance, "flush": KindMaintenance,
	// ClickHouse's own.
	"exists": KindRead, "attach": KindSchema, "detach": KindSchema, "exchange": KindSchema,
	"undrop": KindSchema, "system": KindMaintenance, "kill": KindMaintenance,
	"vacuum": KindMaintenance, "analyze": KindMaintenance, "analyse": KindMaintenance,
	"cluster": KindMaintenance, "refresh": KindMaintenance, "lock": KindMaintenance,
	"checkpoint": KindMaintenance, "load": KindMaintenance,
	// SQL Server's own.
	"exec": KindCall, "bulk": KindWrite, "writetext": KindWrite, "updatetext": KindWrite,
	"deny": KindSchema, "restore": KindSchema, "backup": KindMaintenance, "dbcc": KindMaintenance,
	"reconfigure": KindMaintenance, "save": KindSession, "print": KindRead, "waitfor": KindRead,
	"raiserror": KindSession, "throw": KindSession,
	"begin": KindSession, "start": KindSession, "commit": KindSession, "end": KindSession,
	"rollback": KindSession, "abort": KindSession, "savepoint": KindSession, "release": KindSession,
	"set": KindSession, "reset": KindSession, "discard": KindSession, "listen": KindSession,
	"unlisten": KindSession, "notify": KindSession, "prepare": KindSession, "deallocate": KindSession,
}

// Classify splits sql into its statements and says what each does. A
// GraphQL document is one statement: a query reads, and a mutation may
// change anything. So is a MongoDB shell statement, read by its method.
func Classify(sql string) []Statement {
	if s, ok := mongoShell(sql); ok {
		return []Statement{s}
	}
	if op, ok := graphQL(sql); ok {
		s := Statement{Text: strings.TrimSpace(sql), clean: sql, Words: strings.ToUpper(op), Kind: KindRead}
		if op == "mutation" {
			s.Kind = KindCall
		}
		return []Statement{s}
	}
	var out []Statement
	for _, p := range split(sql) {
		out = append(out, classify(p.text, p.clean))
	}
	return out
}

// graphQL reports whether text is a GraphQL document, and its first
// operation: query (as { … } is), mutation or subscription. No SQL
// statement starts with a brace or these words.
func graphQL(text string) (string, bool) {
	for {
		text = strings.TrimLeft(text, " \t\r\n,\ufeff")
		if !strings.HasPrefix(text, "#") {
			break
		}
		_, text, _ = strings.Cut(text, "\n")
	}
	if strings.HasPrefix(text, "{") {
		return "query", true
	}
	w := keyword.FindString(text)
	switch w {
	case "query", "mutation", "subscription":
		if rest := strings.TrimLeft(text[len(w):], " \t\r\n"); rest == "" || strings.ContainsAny(rest[:1], "{(") || keyword.MatchString(rest) && graphQLName(rest) {
			return w, true
		}
	}
	return "", false
}

// graphQLName reports whether an operation's name is followed by its
// variables or selection, as in query Recent { … }.
func graphQLName(rest string) bool {
	rest = strings.TrimLeft(rest[len(nameWord.FindString(rest)):], " \t\r\n")
	return rest != "" && strings.ContainsAny(rest[:1], "{(")
}

func classify(text, clean string) Statement {
	s := Statement{Text: text, clean: clean, Words: words(clean, 3)}
	body := strings.TrimLeft(clean, "( \t\r\n")
	first := strings.ToLower(keyword.FindString(body))
	// EXPLAIN plans without running, unless it analyzes.
	if first == "explain" {
		rest := strings.TrimSpace(body[len(first):])
		analyze := false
		if m := analyzeOpt.FindStringSubmatch(rest); m != nil {
			for _, o := range strings.Split(m[1], ",") {
				f := strings.Fields(strings.ToLower(o))
				if len(f) > 0 && (f[0] == "analyze" || f[0] == "analyse") && (len(f) == 1 || !slices.Contains([]string{"false", "off", "0"}, f[1])) {
					analyze = true
				}
			}
			rest = strings.TrimSpace(rest[len(m[0]):])
		}
		for {
			w := strings.ToLower(keyword.FindString(rest))
			if w != "analyze" && w != "analyse" && w != "verbose" {
				break
			}
			analyze = analyze || w != "verbose"
			rest = strings.TrimSpace(rest[len(w):])
		}
		if !analyze {
			s.Kind = KindRead
			return s
		}
		inner := classify(text, rest)
		inner.Text, inner.Words = text, s.Words
		return inner
	}
	k, ok := kinds[first]
	if !ok {
		k = KindCall
	}
	s.Kind = k
	switch first {
	case "with":
		// A data-modifying WITH writes.
		if m := modifyWord.FindAllString(body, -1); len(m) > 0 {
			s.Kind, s.Verb = KindWrite, strings.ToUpper(m[len(m)-1])
			s.Where = whereWord.MatchString(body)
		}
	case "select":
		if selectInto.MatchString(body) {
			s.Kind = KindSchema
		}
	case "copy":
		if !copyFrom.MatchString(body) {
			s.Kind = KindRead
		} else {
			s.Verb = "COPY"
		}
	case "insert", "update", "delete", "merge", "truncate", "replace":
		s.Verb = strings.ToUpper(first)
		s.Where = whereWord.MatchString(body)
	case "bulk", "writetext", "updatetext":
		s.Verb = strings.ToUpper(first)
	case "begin":
		// BEGIN TRY, or BEGIN … END around statements, is T-SQL that may
		// do anything, not a transaction.
		second := ""
		if f := strings.Fields(strings.ToUpper(s.Words)); len(f) > 1 {
			second = f[1]
		}
		if !txWords[second] || modifyWord.MatchString(body) {
			s.Kind = KindCall
		}
	}
	if s.Kind == KindSession && readOnlyOff.MatchString(body) {
		s.Unlocks = true
	}
	return s
}

// words are the first n keywords of a statement, upper case, separated
// by single spaces.
func words(clean string, n int) string {
	var ws []string
	rest := strings.TrimLeft(clean, "( \t\r\n")
	for len(ws) < n {
		w := keyword.FindString(rest)
		if w == "" {
			break
		}
		ws = append(ws, strings.ToUpper(w))
		rest = strings.TrimLeft(rest[len(w):], " \t\r\n")
	}
	return strings.Join(ws, " ")
}

// Matches says whether a statement starts with the words of a blocked
// entry, such as "DROP TABLE".
func (s Statement) Matches(entry string) bool {
	want := strings.Fields(strings.ToUpper(entry))
	if len(want) == 0 {
		return false
	}
	got := strings.Fields(words(s.clean, len(want)))
	return slices.Equal(got, want)
}

type part struct{ text, clean string }

// split cuts sql into statements at semicolons outside quotes, comments
// and dollar quotes. clean is each statement with comments removed and
// the inside of quoted text blanked, so keywords are only found in SQL.
func split(sql string) []part {
	var out []part
	var text, clean strings.Builder
	flush := func() {
		t, c := strings.TrimSpace(text.String()), strings.TrimSpace(clean.String())
		if c != "" {
			out = append(out, part{t, c})
		}
		text.Reset()
		clean.Reset()
	}
	for i := 0; i < len(sql); {
		ch := sql[i]
		switch {
		case ch == ';':
			flush()
			i++
			continue
		case ch == '-' && i+1 < len(sql) && sql[i+1] == '-':
			j := strings.IndexByte(sql[i:], '\n')
			if j < 0 {
				j = len(sql) - i
			}
			text.WriteString(sql[i : i+j])
			clean.WriteByte(' ')
			i += j
			continue
		case ch == '/' && i+1 < len(sql) && sql[i+1] == '*':
			depth, j := 1, i+2
			for j < len(sql) && depth > 0 {
				switch {
				case strings.HasPrefix(sql[j:], "/*"):
					depth++
					j += 2
				case strings.HasPrefix(sql[j:], "*/"):
					depth--
					j += 2
				default:
					j++
				}
			}
			text.WriteString(sql[i:j])
			clean.WriteByte(' ')
			i = j
			continue
		case ch == '\'' || ch == '"':
			escapes := ch == '\'' && i > 0 && (sql[i-1] == 'E' || sql[i-1] == 'e')
			j := i + 1
			for j < len(sql) {
				if escapes && sql[j] == '\\' {
					j += 2
					continue
				}
				if sql[j] == ch {
					if j+1 < len(sql) && sql[j+1] == ch {
						j += 2
						continue
					}
					break
				}
				j++
			}
			j = min(j+1, len(sql))
			text.WriteString(sql[i:j])
			if ch == '"' {
				// A quoted name is a name: keep it, as one word.
				clean.WriteString(`"` + strings.Repeat("x", max(j-i-2, 0)) + `"`)
			} else {
				clean.WriteString("''")
			}
			i = j
			continue
		case ch == '$':
			if tag := dollarTag(sql[i:]); tag != "" {
				end := strings.Index(sql[i+len(tag):], tag)
				j := len(sql)
				if end >= 0 {
					j = i + len(tag) + end + len(tag)
				}
				text.WriteString(sql[i:j])
				clean.WriteString("''")
				i = j
				continue
			}
		}
		text.WriteByte(ch)
		clean.WriteByte(ch)
		i++
	}
	flush()
	return out
}

var dollarRe = regexp.MustCompile(`^\$([A-Za-z_][A-Za-z_0-9]*)?\$`)

// dollarTag is the $tag$ that opens a dollar-quoted string at the start of
// s, or "".
func dollarTag(s string) string {
	return dollarRe.FindString(s)
}

// Target is the table a single-table write changes.
type Target struct {
	// Schema is empty when the statement does not name one.
	Schema string
	Name   string
	// Verb is INSERT, UPDATE or DELETE.
	Verb string
}

var (
	identPart  = `(?:"(?:[^"]|"")+"|[A-Za-z_][A-Za-z0-9_$]*)`
	targetRe   = regexp.MustCompile(`(?is)^(insert\s+into|update(?:\s+only)?|delete\s+from(?:\s+only)?)\s+(` + identPart + `)(?:\s*\.\s*(` + identPart + `))?`)
	returnWord = regexp.MustCompile(`(?i)\breturning\b`)
)

// Target is the table an INSERT, UPDATE or DELETE changes, when the
// statement is one Rida can read the changed rows of: it starts with the
// verb, not WITH, and has no RETURNING of its own.
func (s Statement) Target() (Target, bool) {
	if s.Kind != KindWrite || (s.Verb != "INSERT" && s.Verb != "UPDATE" && s.Verb != "DELETE") {
		return Target{}, false
	}
	if returnWord.MatchString(s.clean) {
		return Target{}, false
	}
	m := targetRe.FindStringSubmatch(skipComments(s.Text))
	if m == nil {
		return Target{}, false
	}
	t := Target{Verb: s.Verb, Name: unquote(m[2])}
	if m[3] != "" {
		t.Schema, t.Name = t.Name, unquote(m[3])
	}
	return t, true
}

// skipComments drops the whitespace and comments a statement starts with.
func skipComments(sql string) string {
	for {
		sql = strings.TrimLeft(sql, " \t\r\n")
		switch {
		case strings.HasPrefix(sql, "--"):
			i := strings.IndexByte(sql, '\n')
			if i < 0 {
				return ""
			}
			sql = sql[i+1:]
		case strings.HasPrefix(sql, "/*"):
			depth, j := 1, 2
			for j < len(sql) && depth > 0 {
				switch {
				case strings.HasPrefix(sql[j:], "/*"):
					depth, j = depth+1, j+2
				case strings.HasPrefix(sql[j:], "*/"):
					depth, j = depth-1, j+2
				default:
					j++
				}
			}
			sql = sql[j:]
		default:
			return sql
		}
	}
}

// unquote is a name as the catalog has it: quoted names as written,
// others folded to lower case.
func unquote(name string) string {
	if strings.HasPrefix(name, `"`) {
		return strings.ReplaceAll(name[1:len(name)-1], `""`, `"`)
	}
	return strings.ToLower(name)
}

// Returning is the statement with RETURNING * added, so it returns the
// rows it changed. A newline ends a trailing line comment first.
func (s Statement) Returning() string {
	return s.Text + "\nRETURNING *"
}
