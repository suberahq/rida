package main

import "testing"

func TestInlineArgs(t *testing.T) {
	got := inlineArgs(`SELECT * FROM "a$1" WHERE "s" = $1 AND x = '$2' AND "t" > now() - $2::interval LIMIT 10`, []any{"it's", "7 days"})
	want := `SELECT * FROM "a$1" WHERE "s" = 'it''s' AND x = '$2' AND "t" > now() - '7 days'::interval LIMIT 10`
	if got != want {
		t.Errorf("inlineArgs =\n%s\nwant\n%s", got, want)
	}
}
