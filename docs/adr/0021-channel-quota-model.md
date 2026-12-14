# 0021. Channel quotas: reserved, shared and maximum

- Status: Accepted; the inbound "channels only, no CPS" part is superseded by
  [0038](0038-inbound-admission.md)
- Date: 2026-12-08
- Deciders: lead (confirmed)

## Context

Each consumer has "reserved channels and a CPS budget" (brief §2), and no consumer may starve
another. A fixed split wastes capacity; a free-for-all lets one dialler campaign take every
channel.

## Decision

- Global ceiling **G**. Each consumer has reserved **R_c** and maximum **M_c**; ΣR_c ≤ G is
  checked at start-up.
- A consumer can always use up to R_c channels. Above R_c it takes from the shared pool
  G − ΣR_c, up to M_c.
- Trunk `max_channels` and trunk `cps` apply on top. Consumer CPS is a token bucket.
- CPS checks wait up to 1 s for a token; channel checks never wait.
- Errors: consumer limits → `429 quota_exceeded` (`consumer_channels`, `consumer_cps`); trunk or
  global limits → `503 capacity_exceeded` (`trunk_channels`, `trunk_cps`, `global_channels`).
- Inbound calls take a channel lease too (channels only, no CPS). A call holds its lease until it
  ends.

## Consequences

- A consumer's reservation is always available to it, whatever other consumers do.
- Operators size G, R_c and M_c per environment; the shared pool absorbs bursts.
- With a second instance, counters must be shared or quotas split per instance (plan §2.4).

## References

- Brief §2, §3 ("Limits").
- `docs/research/prior-art.md#PA-9` (CPS and channel ceilings as toll-fraud defence).
- `api/failure-mapping.md` §4.1.
