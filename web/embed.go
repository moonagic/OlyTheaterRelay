// Package web embeds the public service portal assets into the binary.
package web

import (
	"embed"
	"io/fs"
)

//go:embed index.html style.css app.js
var assets embed.FS

// FS returns the embedded portal files.
func FS() fs.FS { return assets }
