package webassets

import "embed"

// FS embeds static assets (including vendored htmx.min.js and app.js),
// HTML templates, and built-in synthetic demo fixtures.
//
//go:embed static/* templates/* demo/*
var FS embed.FS
