// Package trunks embeds the example trunk bodies of this directory (see README.md), so the
// test portal can offer them as form templates.
package trunks

import "embed"

// Files holds every *.json file of deploy/trunks.
//
//go:embed *.json
var Files embed.FS
