// Package conformance checks the edge against its v1 contracts in api/: the golden fixtures
// against their JSON Schemas and OpenAPI components, the OpenAPI and AsyncAPI documents themselves, and every
// request fixture through the real control API of a real edge (internal/app), with each
// response validated against the OpenAPI document. Callback and frame fixtures round-trip
// through the real Go types in internal/callbacks and internal/ws.
package conformance
