# 0029. DID ownership is controlled by consumers

- Status: Accepted (partially supersedes [0002](0002-multi-consumer-model.md): who decides which
  numbers a consumer owns); amended by [0039](0039-optional-operator-did-ranges.md) (optional
  operator DID ranges per consumer)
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
- Several consumers' trunks may accept INVITEs from the same source (`inbound_source_cidrs` is
  not limited to the trunk's own host addresses, because carriers send from secondary and DR
  SBCs too, and two consumers may well use the same carrier). The router then reads the called
  number with each of those trunks' `number_format`, and one wire number can read as two
  different E.164 numbers (`9812345678`: national with country code 91 is `+919812345678`,
  `e164_digits` is `+9812345678`). A consumer could claim the other reading on its own trunk.
  Candidate order must not decide such a call: when the To or Request-URI user matches DIDs
  of more than one consumer, the INVITE is refused with 403 (`sip_invites_total` result
  `ambiguous_number`, logged with both consumers). A wrong claim can therefore block the real
  owner's calls on a shared source, as it can block a claim with 409, but cannot take them;
  it is settled the same way. Matches within one consumer still route to the first match.

## References

- ADR 0002 (multi-consumer model), ADR 0019 (consumer-scoped ids, 409 on conflict).
- `api/openapi.yaml` (`PUT /v1/dids/{number}`), `api/fixtures/error-did_owned_by_other_consumer.json`.
- Prior art: no prior art applies. The servers surveyed in `docs/research/prior-art.md` are
  single-tenant and have no notion of number ownership between tenants.
