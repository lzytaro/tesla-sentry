package webassets

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var embeddedFS embed.FS

// FS returns the embedded F50 local management UI filesystem (zero Node.js runtime on F50).
func FS() fs.FS {
	sub, err := fs.Sub(embeddedFS, "dist")
	if err != nil {
		return embeddedFS
	}
	return sub
}
