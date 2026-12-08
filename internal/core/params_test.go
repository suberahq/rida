package core

import (
	"reflect"
	"testing"
)

func TestParams(t *testing.T) {
	tests := []struct {
		sql  string
		want []string
	}{
		{"SELECT 1", nil},
		{"SELECT * FROM t WHERE a = :a AND b < :b_2 OR a = :a", []string{"a", "b_2"}},
		{"SELECT x::int, y := 1, ':skip', \":skip\" FROM t WHERE z = :z", []string{"z"}},
		{"SELECT 1 -- :no\n, 2 /* :no /* :nested */ :still */ + :yes", []string{"yes"}},
		{"SELECT $$ :no $$, $f$ :no $$ :no $f$, :yes", []string{"yes"}},
		{"SELECT E'it\\'s :no', 'it''s :no', :yes", []string{"yes"}},
		{"SELECT $1, a$b, :yes", []string{"yes"}},
		{"SELECT :", nil},
		{"SELECT a[lo:hi], a[1:n], f(x)[1:m], (:yes)", []string{"yes"}},
		{"SELECT 'unterminated :no", nil},
	}
	for _, tt := range tests {
		if got := Params(tt.sql); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("Params(%q) = %q, want %q", tt.sql, got, tt.want)
		}
	}
}

func TestBindParams(t *testing.T) {
	seven := "7"
	pending := "pending"
	sql := "SELECT * FROM orders WHERE status = :status AND age > :days::int OR :days IS NULL LIMIT :limit"
	got, args, err := BindParams(sql,
		map[string]*string{"status": &pending, "days": &seven, "limit": nil},
		map[string]string{"limit": "int"},
		fakeDialect{})
	if err != nil {
		t.Fatal(err)
	}
	want := "SELECT * FROM orders WHERE status = $1 AND age > $2::int OR $2 IS NULL LIMIT $3::int"
	if got != want {
		t.Errorf("sql = %q, want %q", got, want)
	}
	if !reflect.DeepEqual(args, []any{"pending", "7", nil}) {
		t.Errorf("args = %#v", args)
	}

	if _, _, err := BindParams("SELECT :a", nil, nil, fakeDialect{}); err == nil {
		t.Error("a parameter without a value bound")
	}
	for _, bad := range []string{"int); DROP TABLE t; --", "int) OR (true", "text'"} {
		if _, _, err := BindParams("SELECT :a", map[string]*string{"a": &seven}, map[string]string{"a": bad}, fakeDialect{}); err == nil {
			t.Errorf("type %q accepted", bad)
		}
	}
	for _, ok := range []string{"int", "numeric(12, 2)", "timestamp with time zone", "text[]", "pg_catalog.int8"} {
		if !ValidType(ok) {
			t.Errorf("type %q refused", ok)
		}
	}
	if got, args, _ := BindParams("SELECT 1", nil, nil, fakeDialect{}); got != "SELECT 1" || args != nil {
		t.Errorf("no params: %q %v", got, args)
	}
}
