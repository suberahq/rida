package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

func TestApplyRowsRefusesProduction(t *testing.T) {
	r := newHistoryRecorder(nil, nil, nil)
	r.track("prod", store.Connection{Name: "shop", Environment: store.EnvProduction})
	s := &QueryService{history: r}
	table := driver.Object{Schema: "public", Name: "orders", Kind: driver.KindTable}
	for _, sid := range []string{"prod", "untracked"} {
		if _, err := s.ApplyRows(context.Background(), sid, table, nil); !errors.Is(err, ErrProductionRows) {
			t.Errorf("%s: err = %v", sid, err)
		}
	}
}

func TestUndoText(t *testing.T) {
	now := time.Date(2026, 12, 8, 9, 30, 5, 0, time.UTC)
	got := undoText("public.orders", []string{"DELETE FROM public.orders\nWHERE id = 3;"}, now)
	want := "-- Undo for row changes to public.orders, committed by Rida on 2026-12-08 09:30 UTC.\n-- Run it to put the rows back as they were.\n\nBEGIN;\n\nDELETE FROM public.orders\nWHERE id = 3;\n\nCOMMIT;\n"
	if got != want {
		t.Errorf("undo = %q", got)
	}
}

func TestIsWriteMixedRowTag(t *testing.T) {
	if !isWrite("INSERT, DELETE 3") || !isWrite("UPDATE 1") || isWrite("SELECT 1") {
		t.Error("isWrite misreads row edit tags")
	}
	if tagRows("INSERT, DELETE 3") != 3 {
		t.Error("tagRows misreads row edit tags")
	}
}
