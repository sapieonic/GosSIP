// Package api embeds the v1 contract files so that Go code and tests can read them without
// knowing where the repository is checked out: the JSON Schemas (schemas/*.json), the golden
// fixtures (fixtures/*.json) and the source OpenAPI and AsyncAPI documents.
//
// The bundled OpenAPI document used at run time lives in internal/control/api; use
// internal/contract to validate payloads against any of these.
package api

import "embed"

// Files holds the contract files, with paths relative to this directory, for example
// "schemas/callback-hangup.json" or "fixtures/index.json".
//
//go:embed openapi.yaml asyncapi.yaml schemas/*.json fixtures/*.json
var Files embed.FS
