//go:build !embed_frontend

package frontendembed

import "io/fs"

// Embedded reports whether frontend assets were compiled into the binary.
const Embedded = false

// FS is nil when built without -tags embed_frontend.
var FS fs.FS
