// Package assets embeds the zero-build-step local control-plane UI assets
// served by `uta serve --web`.
package assets

import "embed"

// Assets holds the static web dashboard bundle (index.html, manifest.webmanifest, sw.js, assets, css, js, fonts).
//
//go:embed index.html manifest.webmanifest sw.js assets css js fonts
var Assets embed.FS
