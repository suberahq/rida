//go:build !darwin || !cgo

package main

import "github.com/suberahq/rida/internal/store"

// setAppearance does nothing here: the page draws its own theme.
func setAppearance(store.Theme) {}
