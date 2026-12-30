# 0003. Trunks and DIDs in memory, pushed by consumers, with a boot id

- Status: Accepted; how a consumer learns of a new boot id amended by
  [0044](0044-edge-started-callback.md)
- Date: 2026-12-08
- Deciders: product owner (brief §2)

## Context

Trunk records carry digest passwords. Consumers already hold their tenants' trunk settings in
their own databases. A database inside the edge would add a second source of truth, a place
where secrets rest on disk, and a migration story.

## Decision

- Trunks (`PUT /v1/trunks/{id}`) and DIDs (`PUT /v1/dids/{number}`) are kept **in memory only**.
  PUT is a full replace. Passwords are write-only and never returned or logged.
- Each process start creates a new **boot id** (`boot_` + ULID). It is in `GET /v1/health` and
  in the `X-Gossip-Boot-Id` header of every response.
- When a consumer sees a new boot id it re-pushes all its trunks, then its DIDs. Call records
  (kept 24 h) and idempotency keys are also lost on restart.

## Consequences

- No secret ever touches disk on the edge. Restart is cheap.
- Consumers need a small "sync on boot id change" loop (described in the consumer guide).
- Between a restart and the re-push, dials to unknown trunks get `404 not_found` and inbound
  INVITEs for unknown DIDs get 404 (no callback). This window is short; drain (ADR 0013) avoids
  it for planned restarts.
- A second instance would need either per-instance pushes or a shared store (ADR 0013).

## References

- Brief §2 ("Trunk table in memory only").
- `api/openapi.yaml` (`X-Gossip-Boot-Id`, `PUT /v1/trunks/{id}`).
- `docs/research/prior-art.md#PA-9` (atomic reload of allowlists from the trunk table).
