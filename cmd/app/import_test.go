package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/importer"
	"github.com/suberahq/rida/internal/store"
)

// fakeImports records the rows it is given and answers with a fixed check.
type fakeImports struct {
	got   driver.ImportRows
	check driver.ImportCheck
	res   driver.ImportResult
	err   error
}

func (f *fakeImports) Columns(context.Context, string, driver.Object) ([]driver.TableColumn, error) {
	return []driver.TableColumn{{Name: "email", Type: "text"}, {Name: "created_at", Type: "timestamptz"}, {Name: "ltv", Type: "numeric"}}, nil
}

func (f *fakeImports) CheckImport(_ context.Context, _ string, _ driver.Object, in driver.ImportRows) (driver.ImportCheck, error) {
	f.got = in
	return f.check, nil
}

func (f *fakeImports) ApplyImport(_ context.Context, _ string, _ driver.Object, in driver.ImportRows, _ bool) (driver.ImportResult, error) {
	f.got = in
	f.res.Check = f.check
	return f.res, f.err
}

const customersCSV = "Customer list\n\nEmail,Signup date,Lifetime value,Note\n" +
	"t.lepp@example.com,01.12.2026,412.50,x\n" +
	"a.berg@example.com,13.12.2026,\"1,204.10\",\n" +
	"t.lepp@example.com,02.12.2026,1,\n" +
	"k.saar@example.com,nope,2,\n"

func TestImportService(t *testing.T) {
	fake := &fakeImports{check: driver.ImportCheck{
		Problems:   []driver.RowProblem{{Change: 3, Column: "created_at", Message: `"nope" is not a valid timestamp with time zone: bad.`}},
		Match:      []string{"email"},
		Duplicates: map[int]int{2: 0},
		Existing:   map[int]string{1: "id 9921"},
	}}
	r := newHistoryRecorder(nil, nil, nil)
	r.track("staging", store.Connection{Name: "shop", Environment: store.EnvStaging})
	r.track("prod", store.Connection{Name: "shop", Environment: store.EnvProduction})
	s := &ImportService{mgr: fake, history: r}
	f, err := s.Paste(customersCSV)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.Preview(f.ID, importer.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if p.HeaderRow != 3 || p.DataRows != 4 || p.Dates != "dmy" || !p.DatesSure || p.Decimal != "." || p.Raw[0].Line != 1 {
		t.Errorf("preview %+v", p)
	}
	table := driver.Object{Schema: "public", Name: "customers", Kind: driver.KindTable}
	req := ImportRequest{Options: importer.Options{}, Values: importer.ValueOptions{Dates: "dmy", Decimal: ".", EmptyNull: true},
		Mapping: []string{"email", "created_at", "ltv", ""}, OnMatch: driver.ImportSkip, OneTransaction: true}
	v, err := s.Check(context.Background(), "staging", f.ID, table, req)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(fake.got.Columns) != "[email created_at ltv]" || *fake.got.Rows[1][1] != "2026-12-13" || *fake.got.Rows[1][2] != "1204.10" {
		t.Errorf("rows sent %v %v", fake.got.Columns, fake.got.Rows[1])
	}
	if v.TypeProblems != 1 || v.Duplicates != 1 || v.Existing != 1 || v.WillAdd != 1 || v.WillSkip != 3 ||
		v.Dates != 4 || v.DatesRead != 3 || fmt.Sprint(v.Unmapped) != "[Note]" || v.Problems[0].Line != 7 {
		t.Errorf("check view %+v", v)
	}

	// The mapping must match the file's columns.
	bad := req
	bad.Mapping = []string{"email"}
	if _, err := s.Check(context.Background(), "staging", f.ID, table, bad); err == nil {
		t.Error("a short mapping was accepted")
	}

	// Production, or a session Rida does not know, is refused.
	for _, sid := range []string{"prod", "untracked"} {
		if _, err := s.Run(context.Background(), sid, f.ID, table, req); !errors.Is(err, ErrProductionImport) {
			t.Errorf("%s: %v", sid, err)
		}
	}

	fake.res = driver.ImportResult{Added: []int{0}, Statement: "INSERT INTO public.customers (email) VALUES ($1)", Undo: []string{"DELETE FROM x;"}}
	res, err := s.Run(context.Background(), "staging", f.ID, table, req)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Committed || res.Added != 1 || res.SkippedExisting != 1 || res.SkippedDuplicate != 1 || res.Failed != 1 || res.UndoRows != 1 {
		t.Errorf("result %+v", res)
	}
	var reasons []string
	for _, sk := range res.Skipped {
		reasons = append(reasons, fmt.Sprintf("%d %s: %s", sk.Line, strings.Join(sk.Cells, "|"), sk.Reason))
	}
	want := []string{
		"5 a.berg@example.com|13.12.2026: Email already in customers (id 9921)",
		"6 t.lepp@example.com|02.12.2026: Same email as file row 4",
		`7 k.saar@example.com|nope: "nope" is not a valid timestamp with time zone: bad.`,
	}
	if strings.Join(reasons, "\n") != strings.Join(want, "\n") || fmt.Sprint(res.SkippedHeaders) != "[Email Signup date]" {
		t.Errorf("skipped:\n%s\nheaders %v", strings.Join(reasons, "\n"), res.SkippedHeaders)
	}

	// Refused before writing: an error, not a result.
	fake.res, fake.err = driver.ImportResult{}, driver.ErrImportMatches
	if _, err := s.Run(context.Background(), "staging", f.ID, table, req); !errors.Is(err, driver.ErrImportMatches) {
		t.Errorf("refused: %v", err)
	}
	s.Close(f.ID)
	if _, err := s.Preview(f.ID, importer.Options{}); err == nil {
		t.Error("a closed file was still open")
	}
}

func TestProblemKind(t *testing.T) {
	for msg, want := range map[string]string{
		`"x" is not a valid integer: bad.`:                          "type",
		"Not a valid value for placed_at (datetime2).":              "type",
		"Out of range for customer_id (UInt32).":                    "type",
		"name cannot be NULL.":                                      "required",
		"name needs a value: it cannot be NULL and has no default.": "required",
		"Breaks the check constraint c: x > 0.":                     "other",
		"No row in customers has id = 3.":                           "other",
	} {
		if got := problemKind(msg); got != want {
			t.Errorf("problemKind(%q) = %s, want %s", msg, got, want)
		}
	}
}
