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
- **Known dialogs are not charged** (lead decision D4). The read filter extracts the Call-ID
  (`Call-ID:` or compact `i:`) of every request without parsing it; a request whose Call-ID
  belongs to a live or pending dialog (`sip.Config.KnownDialog`, backed by the dialog layer)
  takes no token from any bucket, and an in-dialog-looking request (ACK, CANCEL, tagged BYE …)
  with an unknown Call-ID takes from the tight bucket. A message with two Call-ID headers, a
  folded one or a comma in it is never treated as known. The same applies on TCP, per message.
  *(Amended in the 2026-12 security audit, finding VOIP-2.)* Only an in-dialog or
  transaction-continuing request (ACK, CANCEL, or a tag on the first To header) of a known
  dialog is exempt; an out-of-dialog request (a new INVITE, OPTIONS, REGISTER …) takes from the
  tight bucket even when it reuses a live Call-ID, so a source cannot send new calls at any rate
  by reusing (or first creating) one. The To-tag test agrees with sipgo: the last `tag`
  parameter counts, and a value followed by anything but white space is not a tag.
  *(Amended by ADR 0042, audit DOS-1.)* "Known" now means the Call-ID **and** the To tag the edge
  issued for it, only for ACK, BYE, re-INVITE, UPDATE, INFO and PRACK (and, since the second
  code review of that audit, OPTIONS, MESSAGE, REFER, NOTIFY and SUBSCRIBE: an in-dialog
  OPTIONS keep-alive must not take from the tight bucket); such requests take from
  a per-IP bucket of their own (2000/s, burst 4000) instead of none. A CANCEL, or an ACK
  without a To tag, of a live Call-ID takes from the dialog bucket. A request that repeats To,
  From, Call-ID or CSeq is never in-dialog and is answered 400. A UDP response whose first Via
  has no `z9hG4bK` branch is dropped before parsing (`stray_response`; over TCP it is parsed
  and ignored); a UDP datagram of 32 KiB or
  more is dropped (`too_large`).
- **TCP connection bounds.** A SIP TCP connection idle for `GOSSIP_SIP_TCP_IDLE_TIMEOUT` (10 min)
  is closed; an accepted one that has not sent a complete header section within
  `GOSSIP_SIP_TCP_FIRST_MESSAGE_TIMEOUT` (30 s) is closed; at most
  `GOSSIP_SIP_TCP_MAX_CONNS_PER_IP` (32) accepted connections per source and
  `GOSSIP_SIP_TCP_MAX_CONNS` (4096) in total, extra ones closed at accept (drop reason
  `too_many_connections`).
- **Bounded allowlist.** Inbound source prefixes must overlap no non-public range (not only at
  their first and last address). Sources of replaced or deleted trunk generations stay in the
  allowlist only while the trunk key has live calls, merged into one entry per trunk and capped
  per consumer (oldest dropped first). The filter looks sources up in sorted, merged ranges
  (binary search), so the per-packet cost does not grow with the list.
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
- **Residual risk (spoofed in-dialog traffic).** UDP sources are spoofable. An attacker who
  forges a trunk's address can still drain that trunk's tight bucket (new INVITEs and
  in-dialog-looking requests of unknown dialogs), delaying the trunk's new calls while the flood
  lasts; this is the price of not banning. They can no longer starve its live calls: real
  in-dialog requests carry a known Call-ID and take no token. An attacker who also knows a live
  Call-ID (on the signalling path, or guessing a trunk's predictable ones) can send requests in
  that dialog uncharged; sipgo then matches them to the dialog by tags and CSeq, so at worst
  they draw 481/400 responses or, with the right tags, act in the dialog (for example a forged
  BYE) — the same exposure as any SIP UA without TLS. Keep-alives and partial TCP reads use the
  large bucket, which no request of a known dialog depends on.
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
