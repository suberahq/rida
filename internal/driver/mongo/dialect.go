package mongo

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/suberahq/rida/internal/driver"
)

// dialect writes the statements Rida builds itself, in mongosh's form.
type dialect struct{}

// QuoteIdent writes a name as a string, as fields and collections are
// named in the shell.
func (dialect) QuoteIdent(name string) string { return quote(name) }

// Placeholder is $n, bound by the connection with its field's type.
func (dialect) Placeholder(n int) string { return "$" + strconv.Itoa(n) }

// Cast leaves the placeholder as it is: the field says the type.
func (dialect) Cast(placeholder, _ string) string { return placeholder }

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// SelectRows reads a collection's documents with find.
func (dialect) SelectRows(sel driver.Select) (string, []any, error) {
	if sel.Name == "" {
		return "", nil, fmt.Errorf("%w: no collection", driver.ErrBadFilter)
	}
	filter, args, err := filterDoc(sel.Filters)
	if err != nil {
		return "", nil, err
	}
	var b strings.Builder
	b.WriteString("db.getCollection(" + quote(sel.Name) + ").find(" + filter)
	if len(sel.Columns) > 0 {
		fields := make([]string, len(sel.Columns))
		for i, c := range sel.Columns {
			fields[i] = quote(c) + ": 1"
		}
		if !contains(sel.Columns, "_id") {
			fields = append(fields, `"_id": 0`)
		}
		b.WriteString(", {" + strings.Join(fields, ", ") + "}")
	}
	b.WriteString(")")
	var keys []string
	sorted := map[string]bool{}
	add := func(col string, desc bool) {
		if sorted[col] {
			return
		}
		sorted[col] = true
		dir := "1"
		if desc {
			dir = "-1"
		}
		keys = append(keys, quote(col)+": "+dir)
	}
	for _, k := range sel.Sort {
		if k.Column == "" {
			return "", nil, fmt.Errorf("%w: sort without a column", driver.ErrBadFilter)
		}
		add(k.Column, k.Desc)
	}
	for _, c := range sel.OrderBy {
		add(c, false)
	}
	if len(keys) > 0 {
		b.WriteString(".sort({" + strings.Join(keys, ", ") + "})")
	}
	if sel.Limit > 0 {
		b.WriteString(".limit(" + strconv.Itoa(sel.Limit) + ")")
	}
	return b.String(), args, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// operators are MongoDB's names for Rida's comparisons.
var operators = map[driver.FilterOp]string{
	driver.OpEq: "$eq", driver.OpNe: "$ne", driver.OpLt: "$lt", driver.OpLe: "$lte", driver.OpGt: "$gt", driver.OpGe: "$gte",
}

// filterDoc writes filters as a query document, with values as $n.
func filterDoc(filters []driver.Filter) (string, []any, error) {
	var args []any
	param := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	var groups [][]string
	for i, f := range filters {
		if f.Column == "" {
			return "", nil, fmt.Errorf("%w: no column", driver.ErrBadFilter)
		}
		field := quote(f.Column)
		var cond string
		switch f.Op {
		case driver.OpEq, driver.OpNe, driver.OpLt, driver.OpLe, driver.OpGt, driver.OpGe:
			cond = "{" + field + ": {" + operators[f.Op] + ": " + param(f.Value) + "}}"
		case driver.OpContains:
			cond = "{" + field + ": {$regex: " + param(regexp.QuoteMeta(f.Value)) + `, $options: "i"}}`
		case driver.OpIsNull:
			cond = "{" + field + ": null}"
		case driver.OpNotNull:
			cond = "{" + field + ": {$ne: null}}"
		case driver.OpInLast:
			t, err := since(f.Value, time.Now())
			if err != nil {
				return "", nil, err
			}
			cond = "{" + field + ": {$gt: " + param(t) + "}}"
		default:
			return "", nil, fmt.Errorf("%w: unknown operator %q", driver.ErrBadFilter, f.Op)
		}
		if i == 0 || f.Or {
			groups = append(groups, nil)
		}
		groups[len(groups)-1] = append(groups[len(groups)-1], cond)
	}
	and := func(g []string) string {
		if len(g) == 1 {
			return g[0]
		}
		return "{$and: [" + strings.Join(g, ", ") + "]}"
	}
	switch len(groups) {
	case 0:
		return "{}", nil, nil
	case 1:
		return and(groups[0]), args, nil
	}
	ors := make([]string, len(groups))
	for i, g := range groups {
		ors[i] = and(g)
	}
	return "{$or: [" + strings.Join(ors, ", ") + "]}", args, nil
}

// since is the time an interval such as "7 days" before now.
func since(s string, now time.Time) (time.Time, error) {
	f := strings.Fields(strings.ToLower(s))
	if len(f) != 2 {
		return time.Time{}, fmt.Errorf("%w: interval %q", driver.ErrBadFilter, s)
	}
	n, err := strconv.Atoi(f[0])
	if err != nil || n < 0 {
		return time.Time{}, fmt.Errorf("%w: interval %q", driver.ErrBadFilter, s)
	}
	switch strings.TrimSuffix(f[1], "s") {
	case "second":
		return now.Add(-time.Duration(n) * time.Second), nil
	case "minute":
		return now.Add(-time.Duration(n) * time.Minute), nil
	case "hour":
		return now.Add(-time.Duration(n) * time.Hour), nil
	case "day":
		return now.AddDate(0, 0, -n), nil
	case "week":
		return now.AddDate(0, 0, -7*n), nil
	case "month":
		return now.AddDate(0, -n, 0), nil
	case "year":
		return now.AddDate(-n, 0, 0), nil
	}
	return time.Time{}, fmt.Errorf("%w: interval unit %q", driver.ErrBadFilter, f[1])
}

// bind puts args in place of the statement's $n, each as the type its
// field holds in the collection.
func (c *mgConn) bind(ctx context.Context, st statement, args []any) (statement, error) {
	if !hasPlaceholders(st) {
		return st, nil
	}
	var types map[string]string
	if st.coll != "" {
		if s, err := c.sample(ctx, st.coll, false); err == nil {
			types = s.types
		}
	}
	b := binder{args: args, types: types}
	var err error
	for i, a := range st.args {
		if st.args[i], err = b.value(a, "", ""); err != nil {
			return st, err
		}
	}
	for i := range st.chain {
		for j, a := range st.chain[i].args {
			if st.chain[i].args[j], err = b.value(a, "", ""); err != nil {
				return st, err
			}
		}
	}
	return st, nil
}

func hasPlaceholders(st statement) bool {
	var walk func(v any) bool
	walk = func(v any) bool {
		switch x := v.(type) {
		case placeholder, typed:
			return true
		case bson.D:
			for _, e := range x {
				if walk(e.Value) {
					return true
				}
			}
		case bson.A:
			for _, e := range x {
				if walk(e) {
					return true
				}
			}
		}
		return false
	}
	for _, a := range st.args {
		if walk(a) {
			return true
		}
	}
	for _, ch := range st.chain {
		for _, a := range ch.args {
			if walk(a) {
				return true
			}
		}
	}
	return false
}

type binder struct {
	args  []any
	types map[string]string
}

// value binds the placeholders in v, under field and operator op.
func (b binder) value(v any, field, op string) (any, error) {
	switch x := v.(type) {
	case placeholder:
		a, err := b.arg(x)
		if err != nil {
			return nil, err
		}
		return convert(a, b.types[field], op)
	case typed:
		a, err := b.arg(x.ph)
		if err != nil {
			return nil, err
		}
		return convert(a, helperTypes[x.kind], "")
	case bson.D:
		out := make(bson.D, len(x))
		for i, e := range x {
			f, o := field, op
			if strings.HasPrefix(e.Key, "$") {
				o = e.Key
			} else {
				f, o = e.Key, ""
			}
			val, err := b.value(e.Value, f, o)
			if err != nil {
				return nil, err
			}
			out[i] = bson.E{Key: e.Key, Value: val}
		}
		return out, nil
	case bson.A:
		out := make(bson.A, len(x))
		for i, e := range x {
			val, err := b.value(e, field, op)
			if err != nil {
				return nil, err
			}
			out[i] = val
		}
		return out, nil
	}
	return v, nil
}

func (b binder) arg(p placeholder) (any, error) {
	if p < 1 || int(p) > len(b.args) {
		return nil, fmt.Errorf("$%d has no value bound to it", p)
	}
	return b.args[p-1], nil
}

// helperTypes are the types BSON helpers make, as ObjectId($1).
var helperTypes = map[string]string{
	"ObjectId": "objectId", "ObjectID": "objectId", "ISODate": "date", "Date": "date", "NumberInt": "int", "Int32": "int",
	"NumberLong": "long", "Long": "long", "NumberDecimal": "decimal", "Decimal128": "decimal", "Double": "double", "UUID": "uuid",
}

// convert turns a bound value, usually text, into the BSON value a field
// of type kind holds. Operators that take text or numbers of their own
// take them whatever the field holds.
func convert(v any, kind, op string) (any, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case time.Time:
		return bson.NewDateTimeFromTime(x), nil
	case *string:
		if x == nil {
			return nil, nil
		}
		v = *x
	}
	s, ok := v.(string)
	if !ok {
		return v, nil
	}
	switch op {
	case "$regex", "$options", "$search", "$type":
		return s, nil
	case "$exists":
		return strconv.ParseBool(strings.TrimSpace(s))
	case "$size", "$limit", "$skip":
		return strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	}
	t := strings.TrimSpace(s)
	switch kind {
	case "int", "long":
		if n, err := strconv.ParseInt(t, 10, 64); err == nil {
			if kind == "int" && n >= math.MinInt32 && n <= math.MaxInt32 {
				return int32(n), nil
			}
			return n, nil
		}
		if f, err := strconv.ParseFloat(t, 64); err == nil {
			return f, nil
		}
		return nil, fmt.Errorf("%q is not a number", s)
	case "double":
		f, err := strconv.ParseFloat(t, 64)
		if err != nil {
			return nil, fmt.Errorf("%q is not a number", s)
		}
		return f, nil
	case "decimal":
		d, err := bson.ParseDecimal128(t)
		if err != nil {
			return nil, fmt.Errorf("%q is not a number", s)
		}
		return d, nil
	case "bool":
		b, err := strconv.ParseBool(t)
		if err != nil {
			return nil, fmt.Errorf("%q is not true or false", s)
		}
		return b, nil
	case "date":
		tm, err := parseTime(t)
		if err != nil {
			return nil, err
		}
		return bson.NewDateTimeFromTime(tm), nil
	case "objectId":
		id, err := bson.ObjectIDFromHex(t)
		if err != nil {
			return nil, fmt.Errorf("%q is not an ObjectId: 24 hexadecimal digits", s)
		}
		return id, nil
	case "uuid":
		return uuidValue(t)
	}
	return s, nil
}
