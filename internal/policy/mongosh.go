package policy

import (
	"regexp"
	"strings"
)

// MongoDB shell statements, as in mongosh: db.orders.find({…}). Rida's
// MongoDB driver runs one at a time; the policy reads what it does from
// its method.

var (
	shellStart   = regexp.MustCompile(`^db\s*(\.|\[)`)
	shellCommand = regexp.MustCompile(`runCommand\(\s*\{\s*["']?([A-Za-z_]+)`)
	shellOutput  = regexp.MustCompile(`\$(out|merge)\b`)
)

var shellKinds = map[string]Kind{
	"find": KindRead, "findOne": KindRead, "countDocuments": KindRead, "estimatedDocumentCount": KindRead,
	"count": KindRead, "distinct": KindRead, "getIndexes": KindRead, "explain": KindRead, "aggregate": KindRead,
	"getCollectionNames": KindRead, "getCollectionInfos": KindRead, "stats": KindRead, "getName": KindRead, "version": KindRead,
	"insertOne": KindWrite, "insertMany": KindWrite, "updateOne": KindWrite, "updateMany": KindWrite,
	"replaceOne": KindWrite, "deleteOne": KindWrite, "deleteMany": KindWrite, "findOneAndUpdate": KindWrite,
	"findOneAndReplace": KindWrite, "findOneAndDelete": KindWrite, "bulkWrite": KindWrite,
	"drop": KindSchema, "createIndex": KindSchema, "createIndexes": KindSchema, "dropIndex": KindSchema,
	"dropIndexes": KindSchema, "createCollection": KindSchema, "createView": KindSchema, "renameCollection": KindSchema,
	"dropDatabase": KindSchema,
}

// shellVerbs are the SQL verbs a shell write matches, for the policy's
// checks on writes.
var shellVerbs = map[string]string{
	"insertOne": "INSERT", "insertMany": "INSERT", "bulkWrite": "UPDATE",
	"updateOne": "UPDATE", "updateMany": "UPDATE", "replaceOne": "UPDATE", "findOneAndUpdate": "UPDATE", "findOneAndReplace": "UPDATE",
	"deleteOne": "DELETE", "deleteMany": "DELETE", "findOneAndDelete": "DELETE",
}

// readCommands are database commands that only read.
var readCommands = map[string]bool{
	"find": true, "aggregate": true, "count": true, "distinct": true, "listCollections": true, "listIndexes": true,
	"dbStats": true, "collStats": true, "buildInfo": true, "serverStatus": true, "ping": true, "hello": true,
	"isMaster": true, "connectionStatus": true, "hostInfo": true, "listDatabases": true, "explain": true,
	"currentOp": true, "getParameter": true, "dataSize": true,
}

// mongoShell reads a shell statement: what its method does, and for an
// update or delete of many documents whether it has a filter.
func mongoShell(text string) (Statement, bool) {
	body := skipShellComments(text)
	if !shellStart.MatchString(body) {
		return Statement{}, false
	}
	s := Statement{Text: strings.TrimSuffix(strings.TrimSpace(text), ";"), clean: body, Kind: KindCall}
	method, arg := shellMethod(body)
	s.Words = strings.ToUpper(method)
	if k, ok := shellKinds[method]; ok {
		s.Kind = k
	}
	switch {
	case method == "aggregate" && shellOutput.MatchString(body):
		s.Kind, s.Verb, s.Where = KindWrite, "INSERT", true
	case method == "runCommand":
		if m := shellCommand.FindStringSubmatch(body); m != nil && readCommands[m[1]] {
			s.Kind = KindRead
		}
	case s.Kind == KindWrite:
		s.Verb = shellVerbs[method]
		// One document at most, or a filter that is not empty.
		s.Where = strings.HasSuffix(method, "One") || strings.HasPrefix(method, "findOneAnd") || method == "bulkWrite" ||
			strings.Trim(arg, "{} \t\r\n") != ""
	}
	return s, true
}

// skipShellComments drops the spaces and // and /* */ comments a
// statement starts with.
func skipShellComments(s string) string {
	for {
		s = strings.TrimLeft(s, " \t\r\n\ufeff")
		switch {
		case strings.HasPrefix(s, "//"):
			_, s, _ = strings.Cut(s, "\n")
		case strings.HasPrefix(s, "/*"):
			_, s, _ = strings.Cut(s, "*/")
		default:
			return s
		}
	}
}

// shellMethod finds the statement's method, the first name called after
// db and its collection, and the text of its first argument.
func shellMethod(s string) (method, arg string) {
	i := strings.IndexAny(s, ".[")
	for i >= 0 && i < len(s) {
		switch s[i] {
		case '[':
			end := skipString(s, i+1)
			i = strings.IndexByte(s[end:], ']')
			if i < 0 {
				return "", ""
			}
			i += end + 1
		case '.':
			j := i + 1
			for j < len(s) && (s[j] == '_' || s[j] == '$' || s[j] >= 'a' && s[j] <= 'z' || s[j] >= 'A' && s[j] <= 'Z' || s[j] >= '0' && s[j] <= '9') {
				j++
			}
			name := s[i+1 : j]
			k := j
			for k < len(s) && (s[k] == ' ' || s[k] == '\t' || s[k] == '\n' || s[k] == '\r') {
				k++
			}
			if k < len(s) && s[k] == '(' {
				end := argEnd(s, k+1)
				if name != "getCollection" {
					return name, s[k+1 : end]
				}
				i = strings.IndexByte(s[end:], ')')
				if i < 0 {
					return "", ""
				}
				i += end + 1
				continue
			}
			i = k
		default:
			i++
		}
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
			i++
		}
		if i < len(s) && s[i] != '.' && s[i] != '[' {
			return "", ""
		}
	}
	return "", ""
}

// skipString returns the index after a quoted string starting at i, or i.
func skipString(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	if i >= len(s) || (s[i] != '"' && s[i] != '\'' && s[i] != '`') {
		return i
	}
	q := s[i]
	for j := i + 1; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case q:
			return j + 1
		}
	}
	return len(s)
}

// argEnd is the index of the , or ) that ends the argument starting at i.
func argEnd(s string, i int) int {
	depth := 0
	for i < len(s) {
		switch s[i] {
		case '"', '\'', '`':
			i = skipString(s, i)
			continue
		case '{', '[', '(':
			depth++
		case '}', ']':
			depth--
		case ')':
			if depth == 0 {
				return i
			}
			depth--
		case ',':
			if depth == 0 {
				return i
			}
		}
		i++
	}
	return len(s)
}
