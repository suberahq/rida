package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

// masker replaces the values of masked columns before they go to a model.
// Fake values come from an HMAC with a key made at start, so the same
// value gets the same fake while Rida runs, and a fake cannot be turned
// back into the value by hashing guesses.
type masker struct{ key []byte }

func newMasker() *masker {
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	return &masker{key: k}
}

// maskRule is one masked column and how it is replaced.
type maskRule struct {
	column string // as written in settings: "col", "table.col", "schema.table.col"
	mode   store.MaskMode
}

func maskRules(s store.AISettings) []maskRule {
	rules := make([]maskRule, 0, len(s.Masked))
	for _, m := range s.Masked {
		rules = append(rules, maskRule{column: m, mode: s.MaskMode(m)})
	}
	return rules
}

// ruleFor is the rule for a result column, by its name: rules name a
// column with or without its table and schema.
func ruleFor(name string, rules []maskRule) (maskRule, bool) {
	for _, r := range rules {
		parts := strings.Split(r.column, ".")
		if strings.EqualFold(strings.TrimSpace(parts[len(parts)-1]), name) {
			return r, true
		}
	}
	return maskRule{}, false
}

var digitsOnly = regexp.MustCompile(`^[\d\s+().-]+$`)

// Mask is what a model sees of value, from a column of type typ.
func (m *masker) Mask(value, column, typ string, mode store.MaskMode) string {
	switch mode {
	case store.MaskStars:
		return "****"
	case store.MaskType:
		if typ == "" {
			typ = "value"
		}
		return "<" + typ + ">"
	}
	mac := hmac.New(sha256.New, m.key)
	mac.Write([]byte(strings.ToLower(column) + "\x00" + value))
	sum := mac.Sum(nil)
	h := hex.EncodeToString(sum)
	switch {
	case strings.Contains(value, "@"):
		return "user_" + h[:4] + "@masked.example"
	case digitsOnly.MatchString(value) && strings.ContainsAny(value, "0123456789"):
		// Digits for digits, so a phone or card number keeps its shape.
		var b strings.Builder
		i := 0
		for _, r := range value {
			if r >= '0' && r <= '9' {
				b.WriteByte('0' + sum[i%len(sum)]%10)
				i++
			} else {
				b.WriteRune(r)
			}
		}
		return b.String()
	default:
		col := column
		if i := strings.LastIndex(col, "."); i >= 0 {
			col = col[i+1:]
		}
		return col + "_" + h[:6]
	}
}

// MaskSuggestion is a column that looks like it holds personal or secret
// data.
type MaskSuggestion struct {
	// Column is "table.column".
	Column string `json:"column"`
	Reason string `json:"reason"`
}

var (
	sensitiveColumns = []struct {
		re     *regexp.Regexp
		reason string
	}{
		{regexp.MustCompile(`(^|_)(e_?mail)($|_)`), "an email address"},
		{regexp.MustCompile(`(^|_)(phone|mobile|msisdn|fax)($|_)`), "a phone number"},
		{regexp.MustCompile(`(^|_)(first|last|full|given|family|middle|sur)_?name$`), "a person's name"},
		{regexp.MustCompile(`(^|_)(address|street|addr|zip|zipcode|postcode|postal_code)($|_)`), "an address"},
		{regexp.MustCompile(`(^|_)(birth|birthday|dob|date_of_birth|birth_date)($|_)`), "a date of birth"},
		{regexp.MustCompile(`(^|_)(ssn|national_id|personal_code|isikukood|passport|tax_id|id_number)($|_)`), "a national ID"},
		{regexp.MustCompile(`(^|_)(iban|card|card_number|pan|cvv|cvc|card_last4|account_number)($|_)`), "payment details"},
		{regexp.MustCompile(`(^|_)(password|passwd|pwd|password_hash|secret|token|api_key|apikey|private_key)($|_)`), "a secret"},
		{regexp.MustCompile(`(^|_)(ip|ip_address|ip_addr|user_agent)($|_)`), "a network address"},
		{regexp.MustCompile(`(^|_)(salary|wage|income)($|_)`), "pay"},
	}
	// People tables, whose bare "name" column is a person's name.
	peopleTables = regexp.MustCompile(`(?i)(customer|user|person|people|employee|member|contact|account|patient|client|staff|student|author)s?$`)
)

// sensitive says why a column looks personal or secret, or "".
func sensitive(table, column string) string {
	c := strings.ToLower(column)
	for _, s := range sensitiveColumns {
		if s.re.MatchString(c) {
			return s.reason
		}
	}
	if c == "name" && peopleTables.MatchString(table) {
		return "a person's name"
	}
	return ""
}

// maxSuggestTables bounds how many tables a suggestion reads.
const maxSuggestTables = 300

// suggestMasks lists the session's columns that look personal or secret
// and are not masked yet.
func suggestMasks(ctx context.Context, objs []driver.Object, columns func(driver.Object) ([]driver.TableColumn, error), masked []string) []MaskSuggestion {
	out := []MaskSuggestion{}
	n := 0
	for _, o := range objs {
		if o.Kind != driver.KindTable {
			continue
		}
		if n++; n > maxSuggestTables || ctx.Err() != nil {
			break
		}
		cols, err := columns(o)
		if err != nil {
			continue
		}
		for _, c := range cols {
			reason := sensitive(o.Name, c.Name)
			if reason == "" {
				continue
			}
			name := o.Name + "." + c.Name
			if covered(name, masked) {
				continue
			}
			out = append(out, MaskSuggestion{Column: name, Reason: reason})
		}
	}
	return out
}

// covered says whether a mask in masked applies to table.column.
func covered(tableColumn string, masked []string) bool {
	table, col, _ := strings.Cut(tableColumn, ".")
	for _, m := range masked {
		parts := strings.Split(strings.ToLower(m), ".")
		switch len(parts) {
		case 1:
			if parts[0] == strings.ToLower(col) {
				return true
			}
		default:
			if parts[len(parts)-1] == strings.ToLower(col) && parts[len(parts)-2] == strings.ToLower(table) {
				return true
			}
		}
	}
	return false
}
