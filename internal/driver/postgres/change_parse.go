package postgres

import (
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/suberahq/rida/internal/driver"
)

// cleanStatement removes comments, surrounding space and trailing
// semicolons. It returns driver.ErrManyStatements for more than one
// statement and driver.ErrNotSchemaChange for none.
func cleanStatement(sql string) (string, error) {
	var b strings.Builder
	ended := false
	for i := 0; i < len(sql); {
		ch := sql[i]
		switch {
		case ch == '-' && i+1 < len(sql) && sql[i+1] == '-':
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
			b.WriteByte(' ')
			continue
		case ch == '/' && i+1 < len(sql) && sql[i+1] == '*':
			depth := 0
			for i < len(sql) {
				if strings.HasPrefix(sql[i:], "/*") {
					depth++
					i += 2
				} else if strings.HasPrefix(sql[i:], "*/") {
					depth--
					i += 2
					if depth == 0 {
						break
					}
				} else {
					i++
				}
			}
			b.WriteByte(' ')
			continue
		case ch == ';':
			ended = true
			i++
			continue
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r':
			b.WriteByte(ch)
			i++
			continue
		}
		if ended {
			return "", driver.ErrManyStatements
		}
		switch {
		case ch == '\'' || ch == '"':
			j := i + 1
			for j < len(sql) {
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
			b.WriteString(sql[i:j])
			i = j
		case ch == '$':
			if tag := dollarTag.FindString(sql[i:]); tag != "" {
				end := strings.Index(sql[i+len(tag):], tag)
				j := len(sql)
				if end >= 0 {
					j = i + len(tag) + end + len(tag)
				}
				b.WriteString(sql[i:j])
				i = j
				continue
			}
			b.WriteByte(ch)
			i++
		default:
			b.WriteByte(ch)
			i++
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "", driver.ErrNotSchemaChange
	}
	return out, nil
}

var dollarTag = regexp.MustCompile(`^\$[A-Za-z_]*\$`)

// splitTop splits s at commas outside parentheses and quotes.
func splitTop(s string) []string {
	var out []string
	depth, start := 0, 0
	var quote byte
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case quote != 0:
			if ch == quote {
				quote = 0
			}
		case ch == '\'' || ch == '"':
			quote = ch
		case ch == '(':
			depth++
		case ch == ')':
			depth--
		case ch == ',' && depth == 0:
			out = append(out, strings.TrimSpace(s[start:i]))
			start = i + 1
		}
	}
	return append(out, strings.TrimSpace(s[start:]))
}

// closing is the index of the parenthesis closing the one before s[0],
// or -1.
func closing(s string) int {
	depth := 1
	var quote byte
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case quote != 0:
			if ch == quote {
				quote = 0
			}
		case ch == '\'' || ch == '"':
			quote = ch
		case ch == '(':
			depth++
		case ch == ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

const (
	identPat = `(?:"(?:[^"]|"")+"|[A-Za-z_][A-Za-z0-9_$]*)`
	qualPat  = identPat + `(?:\s*\.\s*` + identPat + `)?`
)

// unquote is an identifier as the catalog stores it: quoted ones as
// written, others in lower case.
func unquote(id string) string {
	id = strings.TrimSpace(id)
	if strings.HasPrefix(id, `"`) && strings.HasSuffix(id, `"`) && len(id) >= 2 {
		return strings.ReplaceAll(id[1:len(id)-1], `""`, `"`)
	}
	return strings.ToLower(id)
}

// splitQualified splits "schema.name" into its unquoted parts; schema is
// empty when not given.
func splitQualified(q string) (schema, name string) {
	parts := regexp.MustCompile(`^(` + identPat + `)(?:\s*\.\s*(` + identPat + `))?$`).FindStringSubmatch(strings.TrimSpace(q))
	if parts == nil {
		return "", unquote(q)
	}
	if parts[2] == "" {
		return "", unquote(parts[1])
	}
	return unquote(parts[1]), unquote(parts[2])
}

// --- Index statements

var (
	createIndexHead = regexp.MustCompile(`(?is)^CREATE\s+(UNIQUE\s+)?INDEX`)
	createIndexRe   = regexp.MustCompile(`(?is)^CREATE\s+(UNIQUE\s+)?INDEX(\s+CONCURRENTLY)?(\s+IF\s+NOT\s+EXISTS)?(?:\s+(` + identPat + `))??\s+ON\s+(ONLY\s+)?(` + qualPat + `)\s*(?:USING\s+(\w+)\s*)?\(`)
	dropIndexRe     = regexp.MustCompile(`(?is)^DROP\s+INDEX(\s+CONCURRENTLY)?(\s+IF\s+EXISTS)?\s+(` + qualPat + `)(\s+(?:CASCADE|RESTRICT))?$`)
	reindexRe       = regexp.MustCompile(`(?is)^REINDEX\s+(?:\([^)]*\)\s*)?(INDEX|TABLE)(\s+CONCURRENTLY)?\s+(` + qualPat + `)$`)
	indexColumnRe   = regexp.MustCompile(`(?is)^(` + identPat + `)(?:\s+(?:COLLATE\s+\S+|ASC|DESC|NULLS\s+(?:FIRST|LAST)|[A-Za-z_][\w.]*_ops))*$`)
)

// createIndex is a parsed CREATE INDEX.
type createIndex struct {
	unique, concurrently, ifNotExists, only bool
	// name is unquoted, empty when the statement names none.
	name string
	// table is as written; using is the method or "".
	table, using string
	// columns are the key items as written; rest is what follows them:
	// INCLUDE, WITH, TABLESPACE or WHERE.
	columns []string
	rest    string
	// concAt is where CONCURRENTLY goes, nameAt where a name goes.
	concAt, nameAt int
	text           string
}

func parseCreateIndex(s string) (createIndex, bool) {
	m := createIndexRe.FindStringSubmatchIndex(s)
	if m == nil {
		return createIndex{}, false
	}
	g := func(i int) string {
		if m[2*i] < 0 {
			return ""
		}
		return s[m[2*i]:m[2*i+1]]
	}
	end := closing(s[m[1]:])
	if end < 0 {
		return createIndex{}, false
	}
	ci := createIndex{
		unique: g(1) != "", concurrently: g(2) != "", ifNotExists: g(3) != "", only: g(5) != "",
		table: g(6), using: strings.ToLower(g(7)),
		columns: splitTop(s[m[1] : m[1]+end]),
		rest:    strings.TrimSpace(s[m[1]+end+1:]),
		concAt:  createIndexHead.FindStringIndex(s)[1],
		text:    s,
	}
	if g(4) != "" {
		ci.name = unquote(g(4))
	}
	ci.nameAt = ci.concAt
	for _, i := range []int{2, 3} {
		if m[2*i+1] > ci.nameAt {
			ci.nameAt = m[2*i+1]
		}
	}
	return ci, true
}

// plainColumns are the key's columns when each is a plain column, or nil
// when one is an expression.
func (ci createIndex) plainColumns() []string {
	var out []string
	for _, c := range ci.columns {
		m := indexColumnRe.FindStringSubmatch(c)
		if m == nil {
			return nil
		}
		out = append(out, unquote(m[1]))
	}
	return out
}

// statement writes the index back, with CONCURRENTLY and a name when
// asked for.
func (ci createIndex) statement(concurrently bool, name string) string {
	s := ci.text
	var b strings.Builder
	b.WriteString(s[:ci.concAt])
	if concurrently && !ci.concurrently {
		b.WriteString(" CONCURRENTLY")
	}
	if !concurrently && ci.concurrently {
		// The trial cannot build concurrently in its transaction.
		b.WriteString(regexp.MustCompile(`(?i)^\s+CONCURRENTLY`).ReplaceAllString(s[ci.concAt:ci.nameAt], ""))
	} else {
		b.WriteString(s[ci.concAt:ci.nameAt])
	}
	if ci.name == "" && name != "" {
		b.WriteString(" " + pgName(name))
	}
	b.WriteString(s[ci.nameAt:])
	return b.String()
}

// hypothetical is the index as hypopg takes it: unnamed, not concurrent.
func (ci createIndex) hypothetical() string {
	var b strings.Builder
	b.WriteString("CREATE INDEX ON ")
	b.WriteString(ci.table)
	if ci.using != "" {
		b.WriteString(" USING " + ci.using)
	}
	b.WriteString(" (" + strings.Join(ci.columns, ", ") + ")")
	if ci.rest != "" {
		b.WriteString(" " + ci.rest)
	}
	return b.String()
}

var nameUnsafe = regexp.MustCompile(`[^a-z0-9_]+`)

// indexName is the name PostgreSQL would choose: the table, its columns
// and _idx, at most 63 bytes.
func indexName(table string, cols []string) string {
	parts := []string{table}
	if len(cols) == 0 {
		parts = append(parts, "expr")
	}
	for _, c := range cols {
		parts = append(parts, strings.Trim(nameUnsafe.ReplaceAllString(strings.ToLower(c), "_"), "_"))
	}
	name := strings.Join(parts, "_")
	if len(name) > 59 {
		name = name[:59]
	}
	return name + "_idx"
}

// --- ALTER TABLE

var (
	alterTableRe = regexp.MustCompile(`(?is)^ALTER\s+TABLE\s+(IF\s+EXISTS\s+)?(ONLY\s+)?(` + qualPat + `)\s+(.+)$`)

	addConstraintRe = regexp.MustCompile(`(?is)^ADD\s+(?:CONSTRAINT\s+(` + identPat + `)\s+)?(PRIMARY\s+KEY|UNIQUE|FOREIGN\s+KEY|CHECK|EXCLUDE)\b(.*)$`)
	addColumnRe     = regexp.MustCompile(`(?is)^ADD\s+(?:COLUMN\s+)?(?:IF\s+NOT\s+EXISTS\s+)?(` + identPat + `)\s+(.+)$`)
	dropConstrRe    = regexp.MustCompile(`(?is)^DROP\s+CONSTRAINT\s+(?:IF\s+EXISTS\s+)?(` + identPat + `)(\s+(?:CASCADE|RESTRICT))?$`)
	dropColumnRe    = regexp.MustCompile(`(?is)^DROP\s+(?:COLUMN\s+)?(?:IF\s+EXISTS\s+)?(` + identPat + `)(\s+(?:CASCADE|RESTRICT))?$`)
	alterColumnRe   = regexp.MustCompile(`(?is)^ALTER\s+(?:COLUMN\s+)?(` + identPat + `)\s+(.+)$`)
	renameColumnRe  = regexp.MustCompile(`(?is)^RENAME\s+(?:COLUMN\s+)?(` + identPat + `)\s+TO\s+(` + identPat + `)$`)
	renameTableRe   = regexp.MustCompile(`(?is)^RENAME\s+TO\s+(` + identPat + `)$`)

	setTypeRe     = regexp.MustCompile(`(?is)^(?:SET\s+DATA\s+)?TYPE\s+(.+?)(?:\s+USING\s+.+)?$`)
	setNotNullRe  = regexp.MustCompile(`(?is)^SET\s+NOT\s+NULL$`)
	dropNotNullRe = regexp.MustCompile(`(?is)^DROP\s+NOT\s+NULL$`)
	setDefaultRe  = regexp.MustCompile(`(?is)^SET\s+DEFAULT\s+(.+)$`)
	dropDefaultRe = regexp.MustCompile(`(?is)^DROP\s+DEFAULT$`)

	notValidRe   = regexp.MustCompile(`(?is)\bNOT\s+VALID\s*$`)
	usingIndexRe = regexp.MustCompile(`(?is)\bUSING\s+INDEX\b`)
	// perRowDefault is a default computed for each row, which makes
	// ADD COLUMN rewrite the table.
	perRowDefault = regexp.MustCompile(`(?i)\b(random|gen_random_uuid|uuid_generate_v\w*|clock_timestamp|timeofday|nextval|txid_current|statement_timestamp)\s*\(|\b(small|big)?serial[248]?\b|\bGENERATED\s+ALWAYS\s+AS\s*\(|\bGENERATED\s+(ALWAYS|BY\s+DEFAULT)\s+AS\s+IDENTITY\b`)
	defaultRe     = regexp.MustCompile(`(?i)\bDEFAULT\b`)
	notNullRe     = regexp.MustCompile(`(?i)\bNOT\s+NULL\b`)
	inlineCheckRe = regexp.MustCompile(`(?i)\b(CHECK\s*\(|REFERENCES\b|UNIQUE\b|PRIMARY\s+KEY\b)`)
)

// --- Other statements

var (
	firstWordsRe  = regexp.MustCompile(`^\s*([A-Za-z]+)(?:\s+([A-Za-z]+))?(?:\s+([A-Za-z]+))?`)
	createTableRe = regexp.MustCompile(`(?is)^CREATE\s+(?:UNLOGGED\s+)?TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?(` + qualPat + `)`)
	dropTableRe   = regexp.MustCompile(`(?is)^DROP\s+TABLE\s+(?:IF\s+EXISTS\s+)?(` + qualPat + `)(\s+CASCADE)?$`)
	createViewRe  = regexp.MustCompile(`(?is)^CREATE\s+(?:(OR\s+REPLACE)\s+)?(?:TEMP(?:ORARY)?\s+)?(MATERIALIZED\s+)?VIEW\s+(?:IF\s+NOT\s+EXISTS\s+)?(` + qualPat + `)`)
)

// schemaVerbs are the first words of statements this review takes.
var schemaVerbs = map[string]bool{"create": true, "alter": true, "drop": true, "reindex": true, "comment": true, "grant": true, "revoke": true}

// name quotes an identifier only when it needs it.
func pgName(id string) string {
	if plain(id) {
		return id
	}
	return pgx.Identifier{id}.Sanitize()
}

// qname is schema.name, quoted only where needed.
func qname(schema, id string) string { return pgName(schema) + "." + pgName(id) }
