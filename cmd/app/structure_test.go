package main

import (
	"testing"
	"time"
)

func TestMigrationFile(t *testing.T) {
	now := time.Date(2026, 12, 8, 9, 30, 5, 0, time.UTC)
	if got := migrationFile("public.Orders 2", now); got != "20261208093005_alter_public_orders_2.sql" {
		t.Errorf("file = %q", got)
	}
	if got := migrationFile("../..", now); got != "20261208093005_alter_table.sql" {
		t.Errorf("file = %q", got)
	}
	want := "-- public.orders: 1 column added\n-- Written by Rida on 2026-12-08 09:30 UTC.\n\nBEGIN;\n\nALTER TABLE public.orders\n  ADD COLUMN x int;\n\nCOMMIT;\n"
	if got := migrationText("public.orders", "1 column added", []string{"ALTER TABLE public.orders\n  ADD COLUMN x int;"}, now); got != want {
		t.Errorf("text = %q", got)
	}
}
