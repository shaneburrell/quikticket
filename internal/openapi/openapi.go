// Package openapi ships the machine-readable API contract.
//
// The spec is hand-maintained (one file, validated in CI) rather than
// generated from handler comments: the contract should be something an
// integrator can review in a diff, not a by-product of code shape.
// openapi-typescript turns it into web/src/lib/api/schema.d.ts.
package openapi

import _ "embed"

// Spec is the OpenAPI 3.1 document for the whole REST surface, served at
// GET /api/v1/openapi.yaml. MCP tools mirror these endpoints 1:1.
//
//go:embed openapi.yaml
var Spec []byte
