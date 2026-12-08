package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/store"
)

func TestApplyRowsOnProductionNeedsTheName(t *testing.T) {
	r := newHistoryRecorder(nil, nil, nil)
	r.track("prod", store.Connection{Name: "shop", Environment: store.EnvProduction})
	s := &QueryService{history: r}
	table := driver.Object{Schema: "public", Name: "orders", Kind: driver.KindTable}
	ctx := context.Background()
	for _, confirm := range []string{"", "Shop", "shop-prod"} {
		if _, err := s.ApplyRows(ctx, "prod", table, nil, confirm); !errors.Is(err, ErrConfirmProduction) {
			t.Errorf("confirm %q: err = %v", confirm, err)
		}
	}
	// A session Rida cannot tie to a connection is refused, whatever is typed.
	if _, err := s.ApplyRows(ctx, "untracked", table, nil, "shop"); !errors.Is(err, ErrProductionRows) {
		t.Errorf("untracked: err = %v", err)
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
