package policy

import (
	"regexp"
	"strings"
)

// Weaviate reads with GraphQL, which has no mutations there, and writes
// with its REST API. Rida takes both: a GraphQL document, or REST lines
// such as PATCH /v1/objects/Article/<id> {"properties": {…}}, each a
// method and a path, then a JSON body that may run over the lines after
// it, until the next method.

// GraphQL is the language of an engine that reads with GraphQL and
// writes with REST lines: Weaviate.
const GraphQL = "GraphQL"

// RESTStart matches the first line of a REST statement.
var RESTStart = regexp.MustCompile(`^(GET|HEAD|POST|PUT|PATCH|DELETE)\s+/`)

// SplitREST splits text into statements: REST statements, each from its
// method line, and a GraphQL document before the first. Comment lines
// starting with # or // between statements are dropped.
func SplitREST(text string) []string {
	var out []string
	var cur []string
	flush := func() {
		s := strings.TrimSpace(strings.Join(cur, "\n"))
		if s != "" {
			out = append(out, s)
		}
		cur = nil
	}
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if RESTStart.MatchString(t) {
			flush()
		}
		if len(cur) == 0 && (strings.HasPrefix(t, "//") || (strings.HasPrefix(t, "#") && len(out) > 0)) {
			continue
		}
		cur = append(cur, line)
	}
	flush()
	return out
}

func classifyGraphQL(text string) []Statement {
	var out []Statement
	for _, part := range SplitREST(text) {
		if RESTStart.MatchString(part) {
			out = append(out, restStatement(part))
		} else {
			out = append(out, Classify(part)...)
		}
	}
	return out
}

// restStatement reads what a REST statement does from its method and
// path.
func restStatement(text string) Statement {
	line, body, _ := strings.Cut(text, "\n")
	f := strings.Fields(line)
	method := f[0]
	path := f[1]
	if len(f) > 2 {
		body = strings.Join(f[2:], " ") + "\n" + body
	}
	path, _, _ = strings.Cut(path, "?")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	resource := ""
	if len(parts) > 1 {
		resource = parts[1]
	}
	s := Statement{Text: text, clean: line, Words: method + " /" + strings.Join(parts[:min(len(parts), 2)], "/"), Kind: KindCall}
	write := func(verb string) {
		// A statement names the objects it changes, or a batch delete its
		// match.
		s.Kind, s.Verb, s.Where = KindWrite, verb, true
	}
	switch {
	case method == "GET" || method == "HEAD":
		s.Kind = KindRead
	case resource == "graphql" && method == "POST":
		// GraphQL in Weaviate only reads.
		s.Kind = KindRead
	case resource == "objects" && len(parts) == 3 && parts[2] == "validate":
		s.Kind = KindRead
	case resource == "objects" && len(parts) > 4 && parts[4] == "references":
		write("UPDATE")
	case resource == "objects":
		switch method {
		case "POST":
			write("INSERT")
		case "PUT", "PATCH":
			write("UPDATE")
		case "DELETE":
			write("DELETE")
		}
	case resource == "batch" && len(parts) > 2 && parts[2] == "objects":
		if method == "DELETE" {
			write("DELETE")
			s.Where = strings.Contains(body, `"where"`)
		} else {
			write("INSERT")
		}
	case resource == "batch" && len(parts) > 2 && parts[2] == "references":
		write("UPDATE")
	case resource == "schema" || resource == "aliases" || resource == "authz" || resource == "users":
		s.Kind = KindSchema
	case resource == "backups" || resource == "cluster" || resource == "replication" || resource == "nodes" || resource == "tasks":
		s.Kind = KindMaintenance
	}
	return s
}
