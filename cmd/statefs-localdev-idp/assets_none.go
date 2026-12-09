//go:build !adminui

// assets_none.go: a binary built without the tag adminui has no admin
// page to serve. /admin/ then says how to build it; the API still answers.
package main

import "io/fs"

// adminAssets is nil: no page was built in.
func adminAssets() fs.FS { return nil }
