# 0029. DID ownership is controlled by consumers

- Status: Accepted (partially supersedes [0002](0002-multi-consumer-model.md): who decides which
  numbers a consumer owns)
- Date: 2026-12-08
- Deciders: product owner

## Context

ADR 0002 makes every DID belong to exactly one consumer. For a short while the edge also had an
operator allowlist per consumer, `GOSSIP_CONSUMER_<ID>_DID_PREFIXES`, so that a consumer could
only claim numbers in ranges the operator had assigned to it. That put the edge's operator in
the middle of every number purchase and port, although the numbers are bought, assigned and
billed by the consuming products themselves. This decision was first recorded as an in-place
"Update" in ADR 0002; it is moved here so that 0002's decision is not edited in place.

## Decision

- Which numbers a consumer owns is the **consuming party's business**, not the edge's. Operators
  do not assign DID ranges to consumers; the `GOSSIP_CONSUMER_<ID>_DID_PREFIXES` allowlist is
  removed.
- The edge only enforces that a number has **exactly one owner at a time**: the first
  `PUT /v1/dids/{number}` wins, and another consumer gets `409 did_owned_by_other_consumer`
  (ADR 0019; mutation guard M4, `internal/dids/table.go`). The DID's trunk must be one of the
  claiming consumer's trunks.
- Each consumer's number of DIDs is bounded by `GOSSIP_CONSUMER_<ID>_MAX_DIDS` (default 10000);
  a PUT claiming one more gets `400 invalid_request` (problem `limit_reached`).
- Consumers are responsible for claiming only numbers they own.

## Consequences

- No operator change is needed when a consumer buys or ports a number.
- A consumer can claim a number it does not own and block its real owner (who then gets 409)
  until the claim is deleted. Both consumers are internal products, so this is handled
  operationally: the 409 names the number, and the owning team asks the other to release it.
- Inbound INVITEs for a number are still accepted only from the trunks of the consumer whose
  DID names that trunk (`internal/inbound`: a DID on another trunk gets 403 `wrong_trunk`), so a
  wrong claim cannot pull another consumer's calls from that consumer's trunk.

## References

- ADR 0002 (multi-consumer model), ADR 0019 (consumer-scoped ids, 409 on conflict).
- `api/openapi.yaml` (`PUT /v1/dids/{number}`), `api/fixtures/error-did_owned_by_other_consumer.json`.
- Prior art: no prior art applies. The servers surveyed in `docs/research/prior-art.md` are
  single-tenant and have no notion of number ownership between tenants.
