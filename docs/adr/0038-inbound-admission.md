# 0038. Inbound admission: a call rate per trunk and a cap on calls not yet ACKed

- Status: Accepted (partially supersedes [0021](0021-channel-quota-model.md): inbound calls are
  no longer "channels only, no CPS")
- Date: 2026-12-13
- Deciders: lead (security audit 2026-12, finding VOIP-3)

## Context

ADR 0021 gives inbound calls a channel lease and nothing else. The lease is taken at the
INVITE, before the caller has shown it can receive our replies, and held through the offer
(up to 4 s) and then, after our 200, up to 64·T1 = 32 s waiting for the ACK. The source
filter (ADR 0007) admits a trunk's address, which is not secret, and UDP source addresses can
be forged. A blind spoofer that sends INVITEs "from" a carrier for a public DID therefore holds
one channel per INVITE for about 36 s: about 3 INVITEs per second keep 100 channels busy. The
per-IP bucket (100/s) does not stop that. With `RESERVED_CHANNELS` at 0 (the default) the whole
edge refuses calls; with reservations, the targeted consumer loses everything above its
reservation.

## Decision

- Each trunk has an **inbound call rate**, `GOSSIP_INBOUND_CPS_PER_TRUNK` (default 10 per
  second, burst 10), separate from the trunk's outbound `cps`, which is the carrier's limit
  for our calls and says nothing about theirs. It is refused at once, never waited for.
- An inbound call is **unconfirmed** from its INVITE until the caller's ACK of our 200 (or the
  end of the call). Unconfirmed calls are capped per trunk
  (`GOSSIP_INBOUND_UNCONFIRMED_PER_TRUNK`, default 20) and per consumer over all its trunks
  (`GOSSIP_INBOUND_UNCONFIRMED_PER_CONSUMER`, default 50). The ACK confirms the lease
  (`limits.InboundLease.Confirm`); the channel itself is kept until the call ends, as before.
- Refusals are SIP 503 with `Retry-After: 1`, counted in `sip_invites_total` (result
  `capacity_exceeded` or `quota_exceeded`) and `sip_limit_refusals_total` with the new limit
  values `inbound_trunk_cps`, `inbound_unconfirmed_trunk` and `inbound_unconfirmed_consumer`.
  The consumer cap is a quota (it is the consumer's own budget), the trunk ones are capacity.
- Checks run after the consumer's channel maximum and before the trunk and global channels
  for the consumer cap; after them for the trunk cap and rate (mutation guard M42). 0 disables
  each limit; a start-up warning says when both unconfirmed caps are off. The existing warning
  for a consumer without a reservation now names this risk too.

## Consequences

- A spoofer can hold at most 20 channels per trunk and 50 per consumer for the ACK wait, and
  open at most 10 calls per second per trunk; the other consumer's channels and the rest of
  the shared pool stay available. The targeted trunk's real inbound calls are refused while the
  attack runs (503 with Retry-After: the carrier retries or fails over), which is the smaller
  harm.
- The caps apply on top of reservations: a consumer below its reservation can be refused by
  them. They bound the consumer's own inbound traffic, not what other consumers take.
- Real traffic is unconfirmed only for the offer and one round trip, normally well under a
  second, so the defaults leave room for about 5 inbound calls per second per trunk even with a
  consumer that uses the whole 4 s offer budget. Operators with more inbound traffic on one
  trunk raise them (`docs/operations.md`, "Channel quotas").
- Not done: a shorter ACK wait for unconfirmed UDP calls, or answering only after 100rel/PRACK
  (both change SIP behaviour towards real carriers); a per-trunk setting in the API (the trunk
  belongs to the consumer, and these limits protect against it as much as for it).
- `limits.Limits.AcquireInbound` returns an `InboundLease` (a `Lease` with `Confirm`); callers
  must confirm at the ACK or the call keeps counting until it ends.

## References

- `docs/research/prior-art.md#PA-9` (toll-fraud defences: per-source rate limits, pike, and
  channel ceilings; this adds the same idea per trunk for inbound calls).
- ADR 0007 (security model, per-IP limits), ADR 0021 (channel quotas),
  `docs/security/threat-model.md` (TB1, X2: spoofed source addresses).
