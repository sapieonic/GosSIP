// Package contract validates payloads against the v1 contracts in api/.
//
// Three kinds of contract are covered:
//
//   - JSON Schemas (api/schemas, draft 2020-12) for callbacks, the inbound offer answer, media
//     WebSocket frames and error bodies: ValidateSchema, ValidateCallback, ValidateFrame. They
//     are checked with santhosh-tekuri/jsonschema/v6 with format assertions on.
//   - OpenAPI components of the bundled control API document: ValidateComponent, with
//     libopenapi-validator.
//   - Whole HTTP exchanges against the control API: HTTPValidator (requests, responses, and a
//     request-validating middleware for the control server).
//
// Everything is built from files embedded in the binary (package api and
// internal/control/api), so it works the same in tests and in production. The compiled
// schemas and the OpenAPI model are built once and are safe for concurrent use.
package contract
