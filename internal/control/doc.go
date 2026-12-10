// Package control serves the HTTP control API (api/openapi.yaml): calls, trunks, DIDs,
// health and the admin drain.
//
// Server implements the generated strict server interface of internal/control/api on a Go
// 1.22 ServeMux. Every request passes, in order: request id → recover (500 internal_error) →
// X-Gossip-Boot-Id → bearer authentication (consumer tokens, admin token) → route check →
// body capture → libopenapi-validator request validation (400 invalid_request) → the
// operation handler. All failures are rendered by one error mapper (toError + Error.render)
// as the contract's typed error body, with the HTTP status of core.ErrorCode.HTTPStatus and
// Retry-After when known.
//
// The handlers talk to the rest of the edge only through the narrow interfaces in
// backends.go (Calls, Trunks, DIDs, Drainer). They always pass the authenticated consumer, so
// isolation (404 for another consumer's resources, ADR 0019) is enforced by the
// consumer-scoped lookups of the backends. Consumer-supplied URLs are checked against the
// consumer's allowed prefixes (ADR 0022) before any backend is called, and POST /v1/calls
// implements Idempotency-Key replay (idempotency.go).
package control
