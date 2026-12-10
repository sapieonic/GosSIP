# 0013. Single instance with drain mode; state ready for a second instance

- Status: Accepted
- Date: 2026-12-08
- Deciders: product owner (brief §2)

## Context

Load is modest (hundreds of channels), and one EIP per instance is needed for SIP. Running two
instances now would require shared state for limits, DIDs, idempotency and call lookup. Restarts
for deploys must not cut live calls.

## Decision

- Run **one** instance in phases 1–3.
- **Drain mode**, started by `POST /v1/admin/drain` (admin token) or SIGTERM: refuse new outbound
  calls (`503 draining`), answer new inbound INVITEs with 503 and Retry-After, let live calls
  finish, and at the deadline end what is left (`system_shutdown`). Drain cannot be undone
  except by restart. Health shows `status: draining`.
- **Only SIGTERM exits.** An admin drain (`deadline_s`, default 600 s) leaves the process
  running once its calls are gone, so the operator can watch health and metrics and then stop
  the container. SIGTERM drains with `GOSSIP_DRAIN_DEADLINE` (or keeps a running drain's sooner
  deadline), waits for the live calls, flushes uploads and callbacks for a bounded time, then
  exits (`docs/operations.md` §5).
- Keep every piece of shared state behind an interface (call registry, idempotency store,
  limits, trunk and DID tables) and use globally unique ULIDs for calls, so a second instance
  needs new implementations, not new call sites. The list of state to share is in
  `docs/plan.md` §2.4.

## Consequences

- A host failure drops live calls; consumers see `hangup` only if the process survives. This is
  accepted for phases 1–3.
- Deploys: drain, wait, restart, consumers re-push on the new boot id (ADR 0003).

## References

- Brief §2 ("Single instance, with drain mode").
- `api/openapi.yaml` (`/v1/admin/drain`), `api/failure-mapping.md` §2 (drain rows).
- Prior art: no prior art applies. `docs/research/prior-art.md` does not cover process lifecycle or draining; the drain behaviour follows the brief and `api/failure-mapping.md`.
