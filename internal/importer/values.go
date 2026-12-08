package importer

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// ValueOptions say how to read values written for people.
type ValueOptions struct {
	// Dates is the order of day, month and year in dates such as
	// 01.12.2026: "dmy", "mdy" or "ymd"; "text" keeps them as written.
	// Empty detects it.
	Dates string `json:"dates"`
	// Decimal is the decimal mark of numbers such as 1,204.10: "." or ",".
	// Empty detects it.
	Decimal string `json:"decimal"`
	// EmptyNull stores empty cells as NULL rather than as empty text.
	EmptyNull bool `json:"emptyNull"`
}

// Kind is what a value is read as, from the type of the column it goes in.
type Kind int

const (
	KindText Kind = iota
	KindNumber
	KindDate // a date, maybe with a time
	KindBool
)

// KindOf classifies a database type name, in its short or long form.
func KindOf(typ string) Kind {
	t := strings.ToLower(typ)
	switch {
	case strings.HasSuffix(t, "[]"):
		return KindText
	case strings.HasPrefix(t, "timestamp"), t == "date", strings.HasPrefix(t, "datetime"):
		return KindDate
	case t == "bool" || t == "boolean":
		return KindBool
	case t == "int2", t == "int4", t == "int8", t == "integer", t == "int", t == "bigint", t == "smallint", strings.HasPrefix(t, "numeric"),
		strings.HasPrefix(t, "decimal"), t == "real", strings.HasPrefix(t, "float"), t == "double precision",
		t == "money", t == "serial", t == "bigserial":
		return KindNumber
	}
	return KindText
}

var dateRE = regexp.MustCompile(`^(\d{1,4})([./-])(\d{1,2})[./-](\d{1,4})(?:[ T,]+(\d{1,2}):(\d{2})(?::(\d{2})(\.\d+)?)?)?$`)

// Guess is what the values of a file suggest about how to read them.
type Guess struct {
	// Dates is the order found, "" when no date says.
	Dates string
	// DatesSure is false when every date could be read either way.
	DatesSure bool
	// DateExample is a date the order was seen in, such as "01.12.2026".
	DateExample string
	Decimal     string
}

// GuessValues looks at values for the date order and decimal mark they use.
func GuessValues(values []string) Guess {
	g := Guess{Decimal: "."}
	dmy, mdy := 0, 0
	sepDot := 0
	comma, dot := 0, 0
	for _, v := range values {
		v = strings.TrimSpace(v)
		if m := dateRE.FindStringSubmatch(v); m != nil {
			if len(m[1]) == 4 {
				continue // year first: no doubt
			}
			if g.DateExample == "" {
				g.DateExample = v
			}
			a, _ := strconv.Atoi(m[1])
			b, _ := strconv.Atoi(m[3])
			switch {
			case a > 12 && b <= 12:
				dmy++
				g.DateExample = v
			case b > 12 && a <= 12:
				mdy++
				g.DateExample = v
			}
			if m[2] == "." {
				sepDot++
			}
			continue
		}
		switch {
		case thousandsComma.MatchString(v), decimalDot.MatchString(v):
			dot++
		case thousandsDot.MatchString(v), decimalComma.MatchString(v):
			comma++
		}
	}
	switch {
	case dmy > 0 && mdy == 0:
		g.Dates, g.DatesSure = "dmy", true
	case mdy > 0 && dmy == 0:
		g.Dates, g.DatesSure = "mdy", true
	case g.DateExample != "":
		// Nothing tells: day first, as most of the world writes it.
		g.Dates = "dmy"
		if sepDot == 0 && dmy == 0 {
			g.Dates = "mdy"
		}
	}
	if comma > dot {
		g.Decimal = ","
	}
	return g
}

var (
	thousandsComma = regexp.MustCompile(`^[-+]?\d{1,3}(,\d{3})+(\.\d+)?$`)
	thousandsDot   = regexp.MustCompile(`^[-+]?\d{1,3}(\.\d{3})+(,\d+)?$`)
	decimalDot     = regexp.MustCompile(`^[-+]?\d+\.\d{1,2}$|^[-+]?\d+\.\d{4,}$`)
	decimalComma   = regexp.MustCompile(`^[-+]?\d+,\d{1,2}$|^[-+]?\d+,\d{4,}$`)
	numberish      = regexp.MustCompile(`^[-+]?[\d.,\s'\x{00a0}\x{202f}]+$`)
)

// Convert turns a cell into the text stored for a column of the given kind:
// numbers lose thousands separators and get a dot as decimal mark, dates
// become 2026-12-01. A value that cannot be read is kept as written, so the
// database says what is wrong with it. ok is false then, for dates.
func Convert(c Cell, kind Kind, o ValueOptions) (v *string, ok bool) {
	s := c.Text
	if strings.TrimSpace(s) == "" {
		if o.EmptyNull || kind != KindText {
			return nil, true
		}
		return &s, true
	}
	if c.Exact {
		return &s, true
	}
	switch kind {
	case KindNumber:
		s = strings.TrimSpace(s)
		if numberish.MatchString(s) {
			s = strings.NewReplacer(" ", "", "'", "", " ", "", " ", "").Replace(s)
			if o.Decimal == "," {
				s = strings.ReplaceAll(strings.ReplaceAll(s, ".", ""), ",", ".")
			} else {
				s = strings.ReplaceAll(s, ",", "")
			}
		}
		return &s, true
	case KindDate:
		s = strings.TrimSpace(s)
		if o.Dates == "text" {
			return &s, true
		}
		d, ok := readDate(s, o.Dates)
		if !ok {
			return &s, false
		}
		return &d, true
	}
	return &s, true
}

// readDate reads 01.12.2026 or 12/1/26 10:30 in the given order. Year first
// dates are read as year, month, day whatever the order.
func readDate(s, order string) (string, bool) {
	m := dateRE.FindStringSubmatch(s)
	if m == nil {
		// Already 2026-12-01T10:00:00Z, or words the database may read.
		return s, isoDate.MatchString(s)
	}
	p := [3]int{}
	for i, g := range []string{m[1], m[3], m[4]} {
		p[i], _ = strconv.Atoi(g)
	}
	var y, mo, d int
	switch {
	case len(m[1]) == 4:
		y, mo, d = p[0], p[1], p[2]
	case order == "mdy":
		mo, d, y = p[0], p[1], p[2]
	default:
		d, mo, y = p[0], p[1], p[2]
	}
	if len(m[4]) == 2 && len(m[1]) != 4 {
		if y < 70 {
			y += 2000
		} else {
			y += 1900
		}
	}
	if mo < 1 || mo > 12 || d < 1 || d > 31 || y < 1 {
		return s, false
	}
	out := fmt.Sprintf("%04d-%02d-%02d", y, mo, d)
	if m[5] != "" {
		sec := m[7]
		if sec == "" {
			sec = "00"
		}
		h, _ := strconv.Atoi(m[5])
		out += fmt.Sprintf(" %02d:%s:%s%s", h, m[6], sec, m[8])
	}
	return out, true
}

var isoDate = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}`)
