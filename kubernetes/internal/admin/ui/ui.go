// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Package ui holds the admin UI's build (admin/, npm run build), embedded
// into the backend. Only dist/.keep is committed, so that the module
// builds without npm; such a binary answers that the UI is not built.
package ui

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var dist embed.FS

// FS is the built application.
func FS() fs.FS {
	f, _ := fs.Sub(dist, "dist") // a fixed, valid path: fs.Sub fails on none
	return f
}
