package mongo

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// statement is one shell statement: db.coll.method(args).chain(args)…, or
// db.method(args) when coll is empty.
type statement struct {
	coll   string
	method string
	args   []any
	chain  []call
}

type call struct {
	name string
	args []any
}

// placeholder is $n in a statement: the n-th bound value.
type placeholder int

// parseError says where a statement stopped making sense.
type parseError struct {
	pos int
	msg string
}

func (e *parseError) Error() string { return e.msg }

// parser reads the part of mongosh's JavaScript that queries are written
// in: object and array literals, strings, numbers, regexes and the BSON
// helpers (ObjectId, ISODate, NumberDecimal…), in calls chained on db.
type parser struct {
	s   string
	pos int
}

func parse(text string) (statement, error) {
	p := &parser{s: text}
	st, err := p.statement()
	if err != nil {
		return st, err
	}
	p.space()
	if p.peek() == ';' {
		p.pos++
		p.space()
	}
	if p.pos < len(p.s) {
		return st, p.fail("Rida runs one statement at a time; this one goes on after it ends")
	}
	return st, nil
}

func (p *parser) fail(format string, a ...any) error {
	return &parseError{pos: p.pos, msg: fmt.Sprintf(format, a...)}
}

// space skips spaces and comments.
func (p *parser) space() {
	for p.pos < len(p.s) {
		switch {
		case unicode.IsSpace(rune(p.s[p.pos])):
			p.pos++
		case strings.HasPrefix(p.s[p.pos:], "//"):
			for p.pos < len(p.s) && p.s[p.pos] != '\n' {
				p.pos++
			}
		case strings.HasPrefix(p.s[p.pos:], "/*"):
			end := strings.Index(p.s[p.pos+2:], "*/")
			if end < 0 {
				p.pos = len(p.s)
			} else {
				p.pos += end + 4
			}
		default:
			return
		}
	}
}

func (p *parser) peek() byte {
	if p.pos < len(p.s) {
		return p.s[p.pos]
	}
	return 0
}

func (p *parser) expect(ch byte) error {
	p.space()
	if p.peek() != ch {
		if p.pos >= len(p.s) {
			return p.fail("the statement ends where %q was expected", ch)
		}
		return p.fail("expected %q at %q", ch, p.near())
	}
	p.pos++
	return nil
}

// near is the text at the parser, for messages.
func (p *parser) near() string {
	s := p.s[p.pos:]
	if len(s) > 20 {
		s = s[:20] + "…"
	}
	return s
}

func isNameStart(ch byte) bool {
	return ch == '_' || ch == '$' || ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z'
}

func isName(ch byte) bool { return isNameStart(ch) || ch >= '0' && ch <= '9' }

func (p *parser) name() string {
	p.space()
	start := p.pos
	if !isNameStart(p.peek()) {
		return ""
	}
	for p.pos < len(p.s) && isName(p.s[p.pos]) {
		p.pos++
	}
	return p.s[start:p.pos]
}

func (p *parser) statement() (statement, error) {
	var st statement
	if p.name() != "db" {
		return st, p.fail("MongoDB statements start with db, as in db.orders.find({status: \"paid\"})")
	}
	// db.coll, db["coll"], db.getCollection("coll"), or db.method(…).
	p.space()
	switch p.peek() {
	case '[':
		p.pos++
		v, err := p.value()
		if err != nil {
			return st, err
		}
		s, ok := v.(string)
		if !ok {
			return st, p.fail("db[…] takes a collection's name")
		}
		st.coll = s
		if err := p.expect(']'); err != nil {
			return st, err
		}
	case '.':
		p.pos++
		n := p.name()
		if n == "" {
			return st, p.fail("expected a collection or a method after db.")
		}
		p.space()
		if p.peek() == '(' {
			args, err := p.args()
			if err != nil {
				return st, err
			}
			if n == "getCollection" {
				s, ok := first(args).(string)
				if !ok {
					return st, p.fail("getCollection takes a collection's name")
				}
				st.coll = s
			} else {
				st.method, st.args = n, args
			}
		} else {
			st.coll = n
		}
	default:
		return st, p.fail("expected . after db")
	}
	for {
		p.space()
		if p.peek() != '.' {
			break
		}
		p.pos++
		n := p.name()
		if n == "" {
			return st, p.fail("expected a method after .")
		}
		p.space()
		if st.method == "" && p.peek() != '(' {
			// db.coll.sub: a collection with a dot in its name.
			st.coll += "." + n
			continue
		}
		args, err := p.args()
		if err != nil {
			return st, err
		}
		if st.method == "" {
			st.method, st.args = n, args
		} else {
			st.chain = append(st.chain, call{name: n, args: args})
		}
	}
	if st.method == "" {
		return st, p.fail("call a method on %s, such as db.%s.find()", st.coll, st.coll)
	}
	return st, nil
}

func first(args []any) any {
	if len(args) == 0 {
		return nil
	}
	return args[0]
}

// args reads (a, b, …).
func (p *parser) args() ([]any, error) {
	if err := p.expect('('); err != nil {
		return nil, err
	}
	var out []any
	for {
		p.space()
		if p.peek() == ')' {
			p.pos++
			return out, nil
		}
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
		p.space()
		switch p.peek() {
		case ',':
			p.pos++
		case ')':
		default:
			return nil, p.fail("expected , or ) at %q", p.near())
		}
	}
}

// value reads one value as BSON: bson.D for an object, bson.A for an array.
func (p *parser) value() (any, error) {
	p.space()
	switch ch := p.peek(); {
	case ch == 0:
		return nil, p.fail("the statement ends where a value was expected")
	case ch == '{':
		return p.object()
	case ch == '[':
		p.pos++
		arr := bson.A{}
		for {
			p.space()
			if p.peek() == ']' {
				p.pos++
				return arr, nil
			}
			v, err := p.value()
			if err != nil {
				return nil, err
			}
			arr = append(arr, v)
			p.space()
			switch p.peek() {
			case ',':
				p.pos++
			case ']':
			default:
				return nil, p.fail("expected , or ] at %q", p.near())
			}
		}
	case ch == '"' || ch == '\'' || ch == '`':
		return p.str()
	case ch == '/':
		return p.regex()
	case ch == '-' || ch == '+' || ch == '.' || ch >= '0' && ch <= '9':
		return p.number()
	case ch == '$' && p.pos+1 < len(p.s) && p.s[p.pos+1] >= '0' && p.s[p.pos+1] <= '9':
		p.pos++
		start := p.pos
		for p.pos < len(p.s) && p.s[p.pos] >= '0' && p.s[p.pos] <= '9' {
			p.pos++
		}
		n, _ := strconv.Atoi(p.s[start:p.pos])
		return placeholder(n), nil
	case isNameStart(ch):
		return p.word()
	}
	return nil, p.fail("cannot read a value at %q", p.near())
}

func (p *parser) object() (bson.D, error) {
	p.pos++ // {
	doc := bson.D{}
	for {
		p.space()
		if p.peek() == '}' {
			p.pos++
			return doc, nil
		}
		var key string
		switch ch := p.peek(); {
		case ch == '"' || ch == '\'':
			s, err := p.str()
			if err != nil {
				return nil, err
			}
			key = s
		case isNameStart(ch):
			key = p.name()
		case ch >= '0' && ch <= '9':
			start := p.pos
			for p.pos < len(p.s) && p.s[p.pos] >= '0' && p.s[p.pos] <= '9' {
				p.pos++
			}
			key = p.s[start:p.pos]
		default:
			return nil, p.fail("expected a field name at %q", p.near())
		}
		if err := p.expect(':'); err != nil {
			return nil, err
		}
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		doc = append(doc, bson.E{Key: key, Value: v})
		p.space()
		switch p.peek() {
		case ',':
			p.pos++
		case '}':
		default:
			return nil, p.fail("expected , or } at %q", p.near())
		}
	}
}

func (p *parser) str() (string, error) {
	quote := p.s[p.pos]
	p.pos++
	var b strings.Builder
	for p.pos < len(p.s) {
		ch := p.s[p.pos]
		switch {
		case ch == quote:
			p.pos++
			return b.String(), nil
		case ch == '\\' && p.pos+1 < len(p.s):
			p.pos++
			switch e := p.s[p.pos]; e {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case '0':
				b.WriteByte(0)
			case 'u':
				if p.pos+4 < len(p.s) {
					if r, err := strconv.ParseUint(p.s[p.pos+1:p.pos+5], 16, 32); err == nil {
						b.WriteRune(rune(r))
						p.pos += 4
						break
					}
				}
				b.WriteByte('u')
			default:
				b.WriteByte(e)
			}
			p.pos++
		case ch == '\n' && quote != '`':
			return "", p.fail("a string does not end on its line")
		default:
			b.WriteByte(ch)
			p.pos++
		}
	}
	return "", p.fail("a string does not end")
}

func (p *parser) regex() (bson.Regex, error) {
	p.pos++ // /
	var b strings.Builder
	class := false
	for p.pos < len(p.s) {
		ch := p.s[p.pos]
		switch {
		case ch == '\\' && p.pos+1 < len(p.s):
			b.WriteString(p.s[p.pos : p.pos+2])
			p.pos += 2
			continue
		case ch == '[':
			class = true
		case ch == ']':
			class = false
		case ch == '/' && !class:
			p.pos++
			start := p.pos
			for p.pos < len(p.s) && strings.IndexByte("imsxu", p.s[p.pos]) >= 0 {
				p.pos++
			}
			return bson.Regex{Pattern: b.String(), Options: p.s[start:p.pos]}, nil
		case ch == '\n':
			return bson.Regex{}, p.fail("a regular expression does not end on its line")
		}
		b.WriteByte(ch)
		p.pos++
	}
	return bson.Regex{}, p.fail("a regular expression does not end")
}

func (p *parser) number() (any, error) {
	start := p.pos
	if p.peek() == '-' || p.peek() == '+' {
		p.pos++
	}
	for p.pos < len(p.s) && (p.s[p.pos] >= '0' && p.s[p.pos] <= '9' || strings.IndexByte(".eE", p.s[p.pos]) >= 0 ||
		(p.s[p.pos] == '-' || p.s[p.pos] == '+') && (p.s[p.pos-1] == 'e' || p.s[p.pos-1] == 'E')) {
		p.pos++
	}
	text := strings.TrimPrefix(p.s[start:p.pos], "+")
	if i, err := strconv.ParseInt(text, 10, 64); err == nil {
		if i >= math.MinInt32 && i <= math.MaxInt32 {
			return int32(i), nil
		}
		return i, nil
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return nil, p.fail("%q is not a number", text)
	}
	return f, nil
}

// word reads true, false, null and the BSON helpers.
func (p *parser) word() (any, error) {
	start := p.pos
	w := p.name()
	switch w {
	case "true":
		return true, nil
	case "false":
		return false, nil
	case "null", "undefined":
		return nil, nil
	case "Infinity":
		return math.Inf(1), nil
	case "NaN":
		return math.NaN(), nil
	case "MinKey":
		p.optionalCall()
		return bson.MinKey{}, nil
	case "MaxKey":
		p.optionalCall()
		return bson.MaxKey{}, nil
	case "new":
		return p.word()
	}
	p.space()
	if p.peek() != '(' {
		p.pos = start
		return nil, p.fail("cannot read %q: Rida reads literal values, not JavaScript variables", w)
	}
	args, err := p.args()
	if err != nil {
		return nil, err
	}
	arg := first(args)
	text, _ := arg.(string)
	if ph, ok := arg.(placeholder); ok {
		return typed{kind: w, ph: ph}, nil
	}
	switch w {
	case "ObjectId", "ObjectID":
		if arg == nil {
			return bson.NewObjectID(), nil
		}
		id, err := bson.ObjectIDFromHex(text)
		if err != nil {
			return nil, p.fail("ObjectId takes 24 hexadecimal digits, not %q", text)
		}
		return id, nil
	case "ISODate", "Date":
		if arg == nil {
			return bson.NewDateTimeFromTime(time.Now()), nil
		}
		if n, ok := toInt64(arg); ok {
			return bson.DateTime(n), nil
		}
		t, err := parseTime(text)
		if err != nil {
			return nil, p.fail("%s", err.Error())
		}
		return bson.NewDateTimeFromTime(t), nil
	case "NumberInt", "Int32":
		n, err := strconv.ParseInt(strings.TrimSpace(fmt.Sprint(arg)), 10, 32)
		if err != nil {
			return nil, p.fail("NumberInt takes a whole number, not %v", arg)
		}
		return int32(n), nil
	case "NumberLong", "Long":
		n, err := strconv.ParseInt(strings.TrimSpace(fmt.Sprint(arg)), 10, 64)
		if err != nil {
			return nil, p.fail("NumberLong takes a whole number, not %v", arg)
		}
		return n, nil
	case "NumberDecimal", "Decimal128":
		d, err := bson.ParseDecimal128(strings.TrimSpace(fmt.Sprint(arg)))
		if err != nil {
			return nil, p.fail("NumberDecimal takes a number, not %v", arg)
		}
		return d, nil
	case "Double":
		f, err := strconv.ParseFloat(strings.TrimSpace(fmt.Sprint(arg)), 64)
		if err != nil {
			return nil, p.fail("Double takes a number, not %v", arg)
		}
		return f, nil
	case "UUID":
		u, err := uuidValue(text)
		if err != nil {
			return nil, p.fail("%s", err.Error())
		}
		return u, nil
	case "RegExp":
		opts, _ := func() (string, bool) {
			if len(args) > 1 {
				s, ok := args[1].(string)
				return s, ok
			}
			return "", true
		}()
		return bson.Regex{Pattern: text, Options: opts}, nil
	case "BinData":
		if len(args) == 2 {
			sub, ok := toInt64(args[0])
			data, err := base64.StdEncoding.DecodeString(fmt.Sprint(args[1]))
			if !ok || sub < 0 || sub > 255 || err != nil {
				return nil, p.fail("BinData takes a subtype and base64 data")
			}
			return bson.Binary{Subtype: byte(sub), Data: data}, nil
		}
	case "Timestamp":
		if len(args) == 2 {
			t, _ := toInt64(args[0])
			i, _ := toInt64(args[1])
			return bson.Timestamp{T: uint32(t), I: uint32(i)}, nil
		}
	}
	return nil, p.fail("Rida does not know %s()", w)
}

func (p *parser) optionalCall() {
	save := p.pos
	p.space()
	if strings.HasPrefix(p.s[p.pos:], "()") {
		p.pos += 2
		return
	}
	p.pos = save
}

// uuidValue reads a UUID as BSON's binary subtype 4.
func uuidValue(s string) (bson.Binary, error) {
	b, err := hex.DecodeString(strings.ReplaceAll(strings.TrimSpace(s), "-", ""))
	if err != nil || len(b) != 16 {
		return bson.Binary{}, fmt.Errorf("a UUID is 32 hexadecimal digits, not %q", s)
	}
	return bson.Binary{Subtype: 4, Data: b}, nil
}

// typed is a helper given a placeholder, as ObjectId($1): the value is
// made when it is bound.
type typed struct {
	kind string
	ph   placeholder
}

func toInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int32:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		return int64(x), x == math.Trunc(x)
	}
	return 0, false
}

// timeLayouts are the ways a date may be written.
var timeLayouts = []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02"}

func parseTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, l := range timeLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, errors.New("not a date, such as 2026-12-08 or 2026-12-08T10:00:00Z: " + strconv.Quote(s))
}
