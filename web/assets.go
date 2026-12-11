// Package web carries the built admin console inside the binary.
//
// The console used to be read from `web/dist` at request time, which made every
// deployment ship two things that had to agree: the binary and the directory
// next to it. A binary built without a frontend served
// "Console build not found; run npm run build in web/" long after the build had
// finished, and moving the binary to a new machine left the console behind.
// Embedding makes the pair one artifact.
//
// `all:dist` rather than `dist` so Vite's dotfiles and underscore-prefixed
// chunks are kept; a `.gitkeep` in the tree is what lets this compile before the
// frontend has ever been built (CI runs `go test ./...` without a Node
// toolchain). An empty tree is not an error here — the console route falls back
// to the directory on disk, and then to the "not built" notice it always gave.
package web

import (
	"embed"
	"io/fs"
)

// Dist is the build output of web/, rooted at the directory that contains
// index.html.
//
//go:embed all:dist
var dist embed.FS

// Assets returns the embedded console, rooted at dist, and whether it carries a
// real index.html. The boolean is false for a tree that holds only the
// placeholder, which is how a frontend-less build stays a warning rather than
// an empty page.
func Assets() (fs.FS, bool) {
	root, err := fs.Sub(dist, "dist")
	if err != nil {
		return nil, false
	}
	if _, err := fs.Stat(root, "index.html"); err != nil {
		return nil, false
	}
	return root, true
}
