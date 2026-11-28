// Package shell is the player's page: plain HTML, CSS, and JS served from
// the player's loopback server and driven through window.__player.
package shell

import "embed"

// FS holds the shell: index.html (the player page), selftest.html (runs
// position.js against position_vectors.json), and their scripts.
//
//go:embed *.html *.css *.js *.json
var FS embed.FS
