# 0002. Multi-consumer from day one

- Status: Accepted
- Date: 2026-12-08
- Deciders: product owner (brief §2)

## Context

At least two products (`agency`, `voice-core`) share one edge. They must not see, change or
starve each other's calls, trunks or numbers, and an incident in one must not leak into the
other's data or capacity.

## Decision

Every call, trunk and DID belongs to exactly one **consumer**. The operator configures each
consumer at start-up (never through the API) with:

- one or two control API bearer tokens (two allow rotation); the token identifies the consumer,
- one or two callback signing secrets (ADR 0017),
- a default callback URL and inbound offer URL, and allowed URL prefixes (ADR 0022),
- quotas: reserved channels, maximum channels and a CPS budget (ADR 0021),
- a recording bucket, prefix and region (ADR 0006).

All lookups take the consumer as the first key. Metrics carry a `consumer` label. A DID belongs
to exactly one consumer at a time. How ids and errors hide other consumers' resources is in
ADR 0019.

### Update (2026-12-08): DID ownership is controlled by consumers

The product owner decided that which numbers a consumer owns is the consuming party's
business, not the edge's. Operators do not assign DID ranges to consumers: the short-lived
`GOSSIP_CONSUMER_<ID>_DID_PREFIXES` allowlist was removed. The edge only enforces that a number
has exactly one owner at a time (the first `PUT /v1/dids/{number}` wins; another consumer gets
`409 did_owned_by_other_consumer`, mutation guard M4) and bounds each consumer's DIDs with
`GOSSIP_CONSUMER_<ID>_MAX_DIDS`. Consumers are responsible for claiming only numbers they own.

## Consequences

- Adding a consumer is a configuration change and a restart (or reload), not code.
- Every store and every test needs a second consumer to prove isolation; the e2e suite has a
  "quota isolation between two consumers" test, guarded by mutation check M3.
- An operator admin token, separate from consumer tokens, is needed for actions that are not
  owned by any consumer (drain, health across all trunks).

## References

- Brief §2 ("Multi-consumer from day one").
- `api/openapi.yaml` (Authentication, Isolation between consumers).
- `docs/research/prior-art.md#PA-9` (per-tenant limits as a toll-fraud defence).
