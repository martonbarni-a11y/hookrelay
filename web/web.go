// Package web embeds the landing page and dashboard into the binary.
package web

import "embed"

// FS holds the static site served at /.
//
//go:embed index.html dashboard.html
var FS embed.FS
