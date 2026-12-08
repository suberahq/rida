// Package frontend embeds the built web UI (frontend/dist) into the binary.
package frontend

import (
	"embed"
	"io/fs"
)

// dist holds the Vite build output. The directory is kept in git with a
// placeholder so the Go packages compile before the first frontend build.
//
//go:embed all:dist
var dist embed.FS

// Assets returns the built UI rooted at index.html.
func Assets() fs.FS {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		panic(err) // the embed pattern guarantees the directory exists
	}
	return sub
}
