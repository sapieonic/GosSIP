# 0007. Security model: no SIP-to-SIP, silent drop, per-IP limits, resolve and pin

- Status: Accepted
- Date: 2026-12-08
- Deciders: product owner (brief §2)

## Context

A SIP edge on a public address is attacked within minutes (scanners, toll fraud). The control
API can dial paid calls, and consumer-supplied trunk hosts could be used to reach internal
addresses (SSRF).

## Decision

- **Never route SIP to SIP.** An inbound INVITE can only become a WebSocket stream; an outbound
  INVITE is only built from an authenticated control call. There is no proxy, redirect or
  refer path. 3xx responses are never followed.
- **Silent drop of unknown sources** in the sipgo transport read filter, before parsing; TCP
  connections from unknown peers are refused at accept. No response of any kind. Counted in
  `sip_unknown_source_drops_total`.
- **Per-IP token bucket** for allowed sources, plus message sanity checks. Only new
  out-of-dialog requests and TCP connects meet the tight bucket (default 100/s, burst 200);
  in-dialog requests have a large one (1000/s, burst 2000); responses are never limited. No
  timed ban: a UDP source is spoofable, so a ban would let anyone cut a trunk's live calls off.
  REGISTER and SUBSCRIBE from anyone are dropped: we are not a registrar for third parties.
- **Control API** binds to a private address only (start-up refuses a public one), bearer auth
  per consumer, constant-time token comparison.
- **Outbound guard rails** before any INVITE: optional per-trunk destination-prefix allowlist
  (`destination_not_allowed`), per-trunk CPS, per-trunk, per-consumer and global channel ceilings.
- **Resolve and pin** trunk hosts at PUT: every resolved address must be public; private, CGNAT,
  ULA, loopback, link-local, multicast, unspecified, documentation and our own addresses are
  refused (`422 invalid_trunk_host`). SIP is only sent to the pinned addresses.
- Consumer-supplied URLs are covered by ADR 0022.

## Consequences

- Attackers learn nothing from probing: no 401, no 403, no timing difference.
- A trunk that changes IP needs a re-PUT. A trunk whose name resolves to one private address
  among public ones is refused entirely.
- Each guard line carries a `// guard:M<n>` comment and has a mutation check so it cannot be
  removed silently: M1 signature check, M2 source-IP drop, M3 quota isolation (limits, the API's
  consumer binding `M3-api`, per-consumer idempotency eviction `M3-idem`), M4 DID ownership, M5
  SSRF refusal. `scripts/mutation-guards.sh` (`make mutation`, CI job `mutation`) disables each
  one in a temporary copy of the tree and requires the tests listed in
  `scripts/mutation-guards.txt` to fail; a marker without a mutant fails the script.

## References

- Brief §2 ("Security").
- `docs/research/prior-art.md#PA-9` (Kamailio permissions, pike, sanity; Asterisk security events).
- `docs/research/library-evaluation.md` §2.4 (read filter runs before parsing; never return an error on UDP).
