# 0019. Consumer-scoped ids; 404 across consumers; DID conflict is 409

- Status: Accepted
- Date: 2026-12-08
- Deciders: lead (confirmed)

## Context

Isolation (ADR 0002) must also hide existence: a consumer must not learn which calls or trunks
another consumer has. Telephone numbers, though, are global: only one consumer can own a DID.

## Decision

- Call ids are global ULIDs (`call_…`). Trunk ids are chosen by the consumer and scoped to it
  (two consumers may both have `main`). DIDs are keyed by E.164 number.
- Asking for another consumer's call, trunk or DID returns **404 `not_found`**, exactly as if it
  did not exist (never 403).
- Exception: `PUT /v1/dids/{number}` for a number another consumer owns returns
  **409 `did_owned_by_other_consumer`**, without naming the owner. A number is released only by
  its owner's DELETE (or a restart).
- DID PUTs are counted per consumer so enumeration attempts show in metrics.

## Consequences

- Accepted leak: a consumer that already knows a number can learn that someone else owns it.
  The alternatives (pretend success, or a vague 404 on PUT) would silently break inbound routing
  and hide a conflict the operator must resolve.
- Every store keys by consumer first, and every handler test includes the "other consumer gets
  404" case. Mutation check M4 guards DID ownership.

## References

- `api/openapi.yaml` ("Isolation between consumers"), `api/fixtures/error-did_owned_by_other_consumer.json`.
- Prior art: no prior art applies. The surveyed servers (`docs/research/prior-art.md`) are single-tenant; consumer scoping follows the brief's multi-consumer decision (ADR 0002).
