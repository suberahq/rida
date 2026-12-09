package main

import "testing"

func TestClosest(t *testing.T) {
	names := []string{"id", "email", "created_at", "customer_id", "status"}
	for wrong, want := range map[string]string{"emial": "email", "stauts": "status", "created": "", "id": "", "custmer_id": "customer_id", "zzz": ""} {
		got, ok := closest(wrong, names)
		if (want == "" && ok) || (want != "" && got != want) {
			t.Fatalf("%s: %q %v", wrong, got, ok)
		}
	}
	// Two names as near are not guessed between.
	if _, ok := closest("cat", []string{"bat", "car"}); ok {
		t.Fatal("tie")
	}
}

func TestReplaceName(t *testing.T) {
	in := "SELECT id, emial, \"emial\" FROM customers -- emial here\nWHERE note = 'emial''s' AND c.emial IS NOT NULL AND emial2 = 1"
	want := "SELECT id, email, \"email\" FROM customers -- emial here\nWHERE note = 'emial''s' AND c.email IS NOT NULL AND emial2 = 1"
	if got := replaceName(in, "emial", "email"); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

func TestUndefinedNames(t *testing.T) {
	for msg, want := range map[string]string{
		`column "emial" does not exist`:       "emial",
		`column c.emial does not exist`:       "emial",
		`column "c.emial" does not exist`:     "emial",
		`column o.created_att does not exist`: "created_att",
	} {
		if m := undefinedColumn.FindStringSubmatch(msg); m == nil || m[1] != want {
			t.Fatalf("%s: %v", msg, m)
		}
	}
	if m := undefinedTable.FindStringSubmatch(`relation "public.custmers" does not exist`); m == nil || m[1] != "custmers" {
		t.Fatalf("%v", m)
	}
}

func TestStatements(t *testing.T) {
	got := (&QueryService{}).Statements("", "SELECT 1;\nUPDATE t SET a = ';' WHERE id = 1;\n-- done\n")
	if len(got) != 2 || got[0].Command != "SELECT" || !got[0].Reads || got[1].Command != "UPDATE" || got[1].Reads || got[1].SQL != "UPDATE t SET a = ';' WHERE id = 1" {
		t.Fatalf("%+v", got)
	}
	if got := (&QueryService{}).Statements("", "  -- nothing\n"); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}
