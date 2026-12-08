# 0014. Handoff is reserved in the contract and returns 501

- Status: Accepted
- Date: 2026-12-08
- Deciders: product owner (brief §2)

## Context

A later feature should move a live call's media from one consumer to another (for example an AI
agent handing a caller to a human agent in Agency) without touching the trunk leg. Adding the
shape now avoids a breaking change to ids, events and ownership later.

## Decision

- `POST /v1/calls/{id}/handoff` with `target_consumer`, `stream_url`, `stream_params`,
  `callback_urls`, `client_ref` is fully specified in `api/openapi.yaml`.
- In phases 1–3 it authenticates, checks ownership (404 otherwise) and returns
  `501 not_implemented`.
- Intended semantics (documented now): only operator-allowed consumer pairs; the edge opens the
  new socket signed with the target consumer's secret, sends `stop` with reason `handoff` on the
  old socket, and moves ownership, channel count and remaining events to the target. The source
  receives a final `hangup` for its part. If the new socket fails, nothing changes.
- `stop.reason` already includes `handoff`.

## Consequences

- Consumers can code against the shape now. Ownership moving between consumers is the one
  place where the isolation rules of ADR 0002 will need extra care.

## References

- Brief §2 ("Reserve handoff contract").
- `api/openapi.yaml` (`handoffCall`), `api/schemas/ws-stop.json`.
- `docs/research/prior-art.md#PA-12` (drachtio's `proxy`/`redirect`/`route` actions and ARI's Stasis hand-off: why v1 offers only `stream` and `reject` and keeps handoff reserved).
