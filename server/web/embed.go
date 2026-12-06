package web

import "embed"

//go:embed dist/index.html dist/app.css dist/app.js
var FS embed.FS
