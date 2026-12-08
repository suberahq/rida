//go:build darwin && cgo

package main

/*
#cgo CFLAGS: -x objective-c
#cgo LDFLAGS: -framework Cocoa
#import <Cocoa/Cocoa.h>

// setAppAppearance sets every window's appearance: 0 follows the system,
// 1 is light and 2 dark. It must run on the main thread.
static void setAppAppearance(int theme) {
	NSAppearance *a = nil;
	if (theme == 1) a = [NSAppearance appearanceNamed:NSAppearanceNameAqua];
	if (theme == 2) a = [NSAppearance appearanceNamed:NSAppearanceNameDarkAqua];
	[NSApp setAppearance:a];
}
*/
import "C"

import (
	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/suberahq/rida/internal/store"
)

// setAppearance makes the window's title bar and native controls follow
// the theme; the page draws itself.
func setAppearance(t store.Theme) {
	n := C.int(0)
	switch t {
	case store.ThemeLight:
		n = 1
	case store.ThemeDark:
		n = 2
	}
	application.InvokeSync(func() { C.setAppAppearance(n) })
}
