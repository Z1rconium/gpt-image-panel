//go:build embed_frontend

package frontendembed

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var rawDistFS embed.FS

// Embedded reports whether frontend assets were compiled into the binary.
const Embedded = true

// FS exposes the embedded frontend build directory rooted at dist/.
var FS fs.FS = func() fs.FS {
	sub, err := fs.Sub(rawDistFS, "dist")
	if err != nil {
		return nil
	}
	return sub
}()
