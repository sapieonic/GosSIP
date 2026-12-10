# 0016. Contracts first, generated server types, a Go bundler

- Status: Accepted
- Date: 2026-12-08
- Deciders: lead

## Context

Two consumers in another language depend on the API, callbacks and media frames. Hand-written
handlers drift from documentation. oapi-codegen cannot follow external `$ref`s into
`api/schemas/*.json`, so the OpenAPI document must be bundled first. The build should not depend
on Node.

## Decision

- `api/` is the source of truth: `openapi.yaml` (3.1), `asyncapi.yaml` (3.0), JSON Schemas (draft
  2020-12), `signing.md`, `failure-mapping.md`, golden fixtures with `fixtures/index.json`. A
  behaviour change starts as a contract change in the same pull request. Paths are under `/v1`.
- `go generate` runs a **small Go bundler built on `pb33f/libopenapi`** (in the repo, run with
  `go run`), which writes a single-file bundle, then pinned **oapi-codegen v2.9.0** (models,
  std-http server, strict server) into `internal/control/api`. No Node in the build. CI fails
  on `go generate ./... && git diff --exit-code`.
- The bundler must hoist schemas referenced from `schemas/*.json` into `components/schemas` with
  stable names (for example `common.json#/$defs/E164` → `E164`) so generated type names are
  stable. Acceptance: the bundle passes libopenapi `ValidateDocument()` and the generated code
  compiles (as the Redocly bundle did on 2026-12-08).
- Spec rules for codegen: nullable enums as `anyOf: [{$ref}, {type: 'null'}]`; single-value
  `enum` instead of `const`; `additionalProperties: false` on request bodies; nullable response
  fields `required` and sent as `null`.
- Requests are validated at run time with **libopenapi-validator v0.16.5**; the conformance suite
  validates every response too. Callback and frame types are hand-written and their encoder
  output is validated against the JSON Schemas with **santhosh-tekuri/jsonschema/v6 v6.0.3**.

## Consequences

- One more small tool to maintain (the bundler); if libopenapi's bundling cannot hoist with
  stable names, the fallback is to move shared definitions into `components/schemas` by hand.
- Consumers can pin fixtures and run them in their own tests.

## References

- Brief §5.
- `docs/research/library-evaluation.md` §6.1, §6.2, §6.3.
- `api/fixtures/README.md`.
- Prior art: no prior art applies. `docs/research/prior-art.md` surveys SIP/RTP behaviour, not API tooling; the toolchain choice rests on `docs/research/library-evaluation.md` §6.
