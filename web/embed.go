// Package web embeds static assets served by the control plane.
package web

import "embed"

// Docs holds the bundled Swagger UI (see docs/README.md for provenance).
//
//go:embed docs/index.html docs/docs.js docs/swagger-ui-bundle.js.gz docs/swagger-ui.css.gz
var Docs embed.FS
