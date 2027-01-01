// Package api holds the versioned OpenAPI contract for the control plane.
//
// The Go server/client bindings in internal/api/oas are generated from
// openapi.yaml by ogen, pinned through the go.mod tool directive:
//
//	go generate ./api
//
// CI regenerates and fails on drift.
package api

import _ "embed"

//go:generate go tool ogen --target ../internal/api/oas --package oas --clean openapi.yaml

// Spec is the OpenAPI document as authored (YAML).
//
//go:embed openapi.yaml
var Spec []byte
