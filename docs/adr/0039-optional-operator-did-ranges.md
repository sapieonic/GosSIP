# 0039. Optional operator DID ranges per consumer

- Status: Accepted (amends [0029](0029-did-ownership-by-consumers.md): the operator may again
  restrict which numbers a consumer can claim; by default nothing changes)
- Date: 2026-12-13
- Deciders: lead (security audit 2026-12, finding VOIP-4)

## Context

ADR 0029 made DID ownership the consumers' business: the first `PUT /v1/dids/{number}` wins and
the operator's `GOSSIP_CONSUMER_<ID>_DID_PREFIXES` allowlist was removed. It accepted that a
wrong claim can block the real owner, and said a wrong claim "cannot take" the owner's calls.

DID tables live in memory and are empty after every start (ADR 0003). After a restart a
consumer that re-pushes first (a compromised or buggy one can watch the public `boot_id` on
`/v1/health`) can claim the other consumer's numbers on its own trunk, whose
`inbound_source_cidrs` may cover the shared carrier. The real owner's re-push then gets 409 and
the inbound calls, caller audio included, go to the wrong consumer until an operator acts. The
"cannot take" statement of 0029 does not hold across restarts.

## Decision

- `GOSSIP_CONSUMER_<ID>_DID_PREFIXES` returns as an **optional** operator setting:
  comma-separated E.164 prefixes of the numbers the consumer may claim. Empty (the default)
  allows any number, exactly as under 0029.
- When it is set, a `PUT /v1/dids/{number}` for a number outside the prefixes is refused with
  `403 destination_not_allowed`, `details.number`, `details.allowed_prefixes` (the consumer's
  own ranges) and `details.reason = did_outside_consumer_prefixes`, counted as
  `sip_did_puts_total{result="not_allowed"}` (mutation guard M43). The check runs before the
  ownership check, so a refused claim never reveals that another consumer holds the number.
- With two or more consumers, start-up logs a warning for each consumer without prefixes.
- The error reuses `destination_not_allowed` (the contract's 403 for "this number is outside
  an operator allowlist") instead of a new error code, so generated clients need no new enum
  value.

## Consequences

- Where the operator sets ranges, push order after a restart no longer decides ownership
  between consumers with disjoint ranges.
- Those operators are back in the path of number purchases and ports outside a consumer's
  ranges, the cost 0029 removed; that is why the setting is optional. Ranges that overlap
  between consumers leave the overlap first-claim-wins, as before.
- Not consumer-visible unless the operator sets the variable; not breaking.
- Not done: persisting DID ownership across restarts, or per-consumer operator-set inbound
  source CIDRs. Either would also close the gap and may be revisited.

## References

- No prior art applies: the servers in `docs/research/prior-art.md` are single-tenant and have
  no ownership of numbers between tenants (as recorded in ADR 0029).
- ADR 0003 (in-memory tables and boot id), ADR 0019 (409 on conflict), ADR 0029.
