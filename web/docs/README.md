# Bundled Swagger UI

Pinned, locally served Swagger UI for the control API (`/docs`). No CDN.

| File | Source | SHA-256 |
|---|---|---|
| `swagger-ui-bundle.js.gz` | swagger-api/swagger-ui v5.32.8 `dist/`, via Go module `github.com/swaggest/swgui@v1.8.9` (`v5/static`, checksum-verified by go.sum at vendoring time) | `36ef81d51bd5c46233f755a65940af586b8268a4a955728a98a37ddf8757a4d4` |
| `swagger-ui.css.gz` | same | `c79e36eeefcd73ec088e3571392583b58ef2f9341a6aa2f9575c124c552eb749` |

License: Apache-2.0 (`LICENSE.swagger-ui`, `NOTICE.swagger-ui`). `index.html` and
`docs.js` are this project's (MIT). Refresh with `make docs-assets SWGUI=vX.Y.Z` and
update the hashes (checked by `internal/api` tests).
