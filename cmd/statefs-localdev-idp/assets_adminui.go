//go:build adminui

// assets_adminui.go embeds the admin page Vite built into adminui/dist
// (npm run build in adminui/; `make devidp` does both steps).
package main

import (
	"embed"
	"io/fs"
)

//go:embed all:adminui/dist
var adminDist embed.FS

// adminAssets is the built page, index.html at its root.
func adminAssets() fs.FS {
	sub, err := fs.Sub(adminDist, "adminui/dist")
	if err != nil {
		return nil
	}

	return sub
}
