// Package web embeds the front end, so the server ships as one binary.
package web

import "embed"

//go:embed *.html *.css *.js *.svg lib
var Files embed.FS
