# 0042. Robustness and flood limits (security audit 2026-12)

- Status: Accepted
- Date: 2026-12-13
- Deciders: lead (security audit, fix group D)

## Context

The robustness part of the 2026-12 security audit (findings DOS-1 to DOS-7,
`docs/security/threat-model.md`) found ways in which one allowed SIP source, a spoofer of a
trunk's address, a host in the VPC or a single bug could cost the edge far more than it
should:

- **DOS-1.** After the VOIP-2 fix a live Call-ID still exempted any request with a To tag from
  the per-IP limit (ADR 0007, lead decision D4), whatever its method, and with no limit at all.
  A forged tag on a known Call-ID let OPTIONS, MESSAGE or INVITE through at line rate, each
  holding a sipgo transaction for 32 s. A request with two To headers was read as tagged by
  the read filter (first To) and as untagged by sipgo (last To), so a new INVITE could pass as
  in-dialog.
- **DOS-2.** Response-shaped datagrams take no token, because dropping a trunk's responses
  kills live calls. A spoofer could therefore make sipgo parse responses at line rate, and a
  response without an RFC 3261 branch made sipgo log `Client tx failed to handle response` at
  ERROR with a reason phrase of any length (9 MB of logs for 300 datagrams). ADR 0040 had
  reduced only lines that carry the raw message (`data`).
- **DOS-3.** The control and ops HTTP servers had no connection cap and allowed 1 MiB of
  headers; idle unauthenticated connections were kept for 120 s. A VPC host could hold tens of
  thousands of file descriptors, which RTP, SIP TCP, media WebSockets and the spool share.
- **DOS-5.** Five duration variables had no maximum; the largest dial response timeout made
  the control API's write timeout wrap negative, which `net/http` treats as none.
- **DOS-6.** sipgo reads UDP into a 32 KiB buffer (`TransportBufferReadSize`), while the edge
  sends UDP messages up to 64 KB; a larger datagram was cut by the kernel and then logged as a
  parse failure.
- **DOS-7.** sipgo has no `recover` anywhere. Our code on its goroutines (read filter, request
  dispatcher, unmatched responses) and other goroutines that read network or disk input
  outside a call (the inbound router, trunk probes, REGISTER loops, boot recovery, uploads)
  had none either, so one panic stopped every call. Two fuzz targets recovered sipgo parser
  panics and so would have hidden one.

## Decision

1. **A known dialog is named by its Call-ID and the edge's own tag** (amends ADR 0007, D4).
   `sip.Config.KnownDialog` takes the Call-ID and the local tag (`dialog.Layer.KnownBytes`). Only an
   ACK, BYE, INVITE (re-INVITE), UPDATE, INFO or PRACK, the methods the dialog layer handles,
   whose single To header carries exactly the tag the edge issued for that Call-ID (its From
   tag on an outbound call, the To tag of its responses on an inbound one) is `known_dialog`.
   A CANCEL, or an ACK without a To tag, of a live Call-ID takes from the dialog bucket. Every
   other request, OPTIONS, MESSAGE, NOTIFY and REFER included, takes from the tight bucket
   whatever its Call-ID. Guards M41 (updated) and M61.

   *(Amended after the second code review, D1, 2026-12-13.)* The method list was too short.
   Carriers and SBCs send in-dialog OPTIONS as a keep-alive for every live call (often every
   30 to 60 s, all from one SBC address), and those took from the tight bucket that new
   INVITEs need: 2000 calls at 30 s use 67 of its 100 tokens a second, and a keep-alive that
   is not answered makes the carrier end the call. The known-dialog methods are now every
   method a peer may send inside a dialog the edge holds: ACK, BYE, INVITE, UPDATE, INFO,
   PRACK, OPTIONS, MESSAGE, REFER, NOTIFY and SUBSCRIBE (the edge answers OPTIONS itself and
   refuses the others with 405, or drops SUBSCRIBE, as before). Each still needs exactly the
   tag the edge issued for that Call-ID, so the reason for item 1 stands: a source that does
   not know the tag gets the tight bucket. An out-of-dialog OPTIONS (no To tag, or a tag the
   edge did not issue), REGISTER and PUBLISH (which never belong to a dialog) and CANCEL (as
   above) are unchanged. Test: `TestInDialogOptionsDoNotStarveNewInvites`.
2. **Requests of a known dialog take from a bucket of their own**, per source IP
   (`netguard.Limits.KnownRate` 2000/s, `KnownBurst` 4000), not from none. ADR 0007 exempted
   them so that forged requests could not drain the bucket a trunk's real in-dialog requests
   need. Item 1 keeps that property: a source that does not know the edge's random tag cannot
   put anything in this bucket, and one that does (the carrier, or an observer on
   the signalling path) can already end the call with a BYE. The rate is twenty times the
   tight bucket, far above a carrier's real in-dialog traffic. Guard M62.

   *(Amended after the red-team review, RT-02, 2026-12-13.)* That holds only if the tag cannot
   be predicted. sipgo's `GenerateTagN` and `GenerateBranchN`, and the Via that its
   `Client.Do` and `DoDigestAuth` add, draw from process-global `math/rand`, whose output can
   be predicted from enough observed values. Every tag the edge issues now comes from
   `core.NewSIPTag` and every Via branch from `core.NewSIPBranch` (`crypto/rand`, 130 bits;
   branches keep the `z9hG4bK` cookie). Probes and REGISTER send through `sip.Stack.Do`, which
   replaces sipgo's branch, and answer a challenge with `sip.Stack.DoDigest` instead of
   sipgo's `DoDigestAuth`. The linter (forbidigo, `.golangci.yml`) refuses the sipgo
   generators and sipgo's `Client.Do` outside `test/` (`Client.Do` is allowed only inside
   `sip.Stack.Do`).

   *(Amended after the second code review, D6, 2026-12-13.)* The same holds for the ULIDs
   in the edge's ids (`boot_`, `call_`, `str_`, `evt_`, and the local part of our SIP
   Call-ID): `core.NewULID` draws 80 fresh bits from `crypto/rand` for every id. It used a
   monotonic reader, which makes an id made in the same millisecond as another the previous
   one plus a random value below 2^32, so one observed id (the public boot id, a Call-ID a
   carrier sees) narrowed its neighbours to 2^32 guesses. Ids made in the same millisecond
   no longer sort in the order they were made; nothing relied on that (lists sort by time,
   ids only break ties, and the API promises no order of ids).
3. **A repeated To, From, Call-ID or CSeq is never in-dialog and is refused.** The read filter
   treats such a request as new (sipgo keeps the last of each header, the filter will not
   guess which one counts), and the stack answers it `400 Repeated Header` (an ACK gets no
   answer), like its other sanity checks; a source not allowed is still dropped silently.
   Guard M60.
4. **A response that cannot match a client transaction of the edge is dropped before
   parsing.** Every request the edge sends carries a branch with the RFC 3261 magic cookie
   `z9hG4bK`, and a response echoes the top Via, so a response whose first Via (first hop)
   has no such branch is `stray_response`: dropped and counted in
   `sip_unknown_source_drops_total{reason="stray_response"}`, never parsed. The check is
   lenient about spelling (white space, letter case), so it never drops a real response.
   Real responses still take no token: a per-IP response bucket would let a spoofer drain it
   and drop the trunk's responses, which is what ADR 0007 avoids. A forged response that does
   carry a cookie is still parsed; it then matches no transaction and is logged at debug.
   Guard M63.

   *(Amended after the second code review, D3, 2026-12-13.)* The check applies to UDP only.
   On TCP a read filter cannot drop one message and keep the stream framed, so a stray
   verdict closed the connection, and every dialog signalled on it, because the trunk's SBC
   sent one response whose Via it had rewritten without the cookie. A TCP connection cannot
   be opened from a forged address, so the check protected nothing there. On a stream such a
   response is now charged as a response (no token), parsed and ignored like any unmatched
   response; requests framed in the same read are still charged. Test:
   `TestTCPStrayResponseKeepsConnection`. On UDP the check remains a speed bump rather than a
   limit (a spoofer can add the cookie and be parsed, as said above).
5. **UDP receive limit: 32 KiB.** A datagram of 32 768 bytes or more (sipgo's read buffer, so
   the kernel may have cut it) is charged as a new request and dropped before parsing
   (`reason="too_large"`). The buffer is not raised: sipgo uses the same size for every TCP
   connection's read buffer, so 64 KiB would double the memory of 4096 SIP TCP connections.
   The edge itself still sends UDP messages up to 64 KB (ADR 0007's large INVITE and 200 OK);
   trunks read those. No edge ever needs to read another edge's UDP (GosSIP never routes SIP to
   SIP), but a trunk that answers with a response over 32 KiB over UDP would lose it: such a
   trunk must use TCP. Guard M63.
6. **sipgo's transaction failure lines carry no peer text** (extends ADR 0040). `Client tx
   failed to handle response` and `Server tx failed to handle request` are logged at Warn, their
   error reduced to a fixed class (`no_branch`, `no_via`, `no_cseq`, `network`, `other`) and
   their request start line to its method, and limited across the process like parse failures
   (burst 10, then 2 a second, with `suppressed`), by a limiter of their own. In every other
   sipgo line, whatever its key, no attribute keeps more than 256 bytes. The rule is by key and
   value size where it can be (ADR 0040's `data` key, any long value); the two message texts
   are matched only because their `error` key is shared with lines that carry no peer text.
   Guard M65.
7. **Bounded HTTP servers.** The control and ops listeners each keep at most
   `GOSSIP_HTTP_MAX_CONNS` (1024) connections and `GOSSIP_HTTP_MAX_CONNS_PER_IP` (256) from one
   client IP; more are closed at accept (Accept never blocks, so a full server does not leave
   other clients waiting in the backlog). Two servers at their caps use 2048 descriptors, far
   below the deployment's 65 536. Request headers are limited to 64 KiB (`431`). A `401`, and
   the `429` of a source over its failed-authentication budget (ADR 0041), carry
   `Connection: close`, so a client without a valid token does not keep its connection for the
   idle timeout. Guard M64. *(Amended after the second code review, 2026-12-13.)* Both
   variables accept at most 16384, so the two servers at their caps never use more than half
   of the 65 536 descriptors (they accepted up to 100 000). A connection closed at accept is
   counted in `sip_http_connections_refused_total{component="control"|"ops",
   reason="per_ip"|"total"}`: a client that had already written its request sees a reset
   that looks like a network fault, so the operator needs to see it (two consumers behind
   one NAT address share the per-IP cap).
8. **Every duration variable has a maximum.** `GOSSIP_DIAL_RESPONSE_TIMEOUT` at most 60s,
   `GOSSIP_OFFER_BUDGET` 30s, `GOSSIP_NO_RTP_TIMEOUT` 3600s, `GOSSIP_RECORDING_MAX_SPOOL_AGE`
   720h, `GOSSIP_CALL_RETENTION` 168h (`GOSSIP_RECORDING_PRESIGN_TTL`'s existing 168h is now
   documented). A test requires every duration variable to document "at most", and
   `TestDurationBoundaries` enforces it. The control write timeout saturates instead of
   wrapping.
9. **Panics outside a call are contained.** Each of these recovers, logs the panic with its
   stack and a value cut to 256 bytes (never the message), and counts it in
   `sip_panics_total{consumer="none", component}` (`core.SetPanicCounter`):

   | `component` | Where | Effect |
   |---|---|---|
   | `sip` | the read filter | that datagram is dropped, or that TCP connection closed |
   | `sip` | the request dispatcher (sanity checks, dialog layer, inbound checks) | that request gets `500` (an ACK nothing) |
   | `sip` | unmatched responses (dialog layer's 2xx retransmissions) | that response is ignored |
   | `inbound` | the goroutine that routes a new call (`Router.Route`) | the caller gets `500` |
   | `trunks` | a probe, and a trunk's probe loop | the probe counts as an error |
   | `register` | a REGISTER send, and the loop | the attempt fails and is retried with back-off |
   | `recovery` | a crashed call's BYE, and its recovery goroutine | the BYE counts as failed; its final callback still goes out |
   | `uploader` | an upload attempt | it counts as a failed attempt: retried with back-off, and given up (failed recording callback) after `GOSSIP_RECORDING_MAX_SPOOL_AGE` |

   A panic inside sipgo's own parser on its read loop still stops the process; that needs a
   change upstream. The fuzz targets no longer recover sipgo panics, and six targets drive the
   real stack over UDP and TCP, the whole control API, the journal and spool readers and BYE
   records built from the journal.

   *(Amended after the second code review, D4 and D5, 2026-12-13.)* Containing a panic must
   not leak what the panicking code held, or a bug that a crafted input trips at line rate
   turns a clean restart into a slow, silent leak. An upload attempt closes its WAV file and
   ends its span (as failed, `error.type="panic"`) in defers, and a panic follows the rule of
   a failed attempt: the attempt counts, the metadata is saved with a fixed `last_error`
   (never the panic value), and at the maximum spool age the item gives up and the failed
   recording callback goes out; before, it was retried for ever and leaked a file
   descriptor each time. `AcceptInbound` holds the channel lease (with its unconfirmed-call
   slot, ADR 0038) and the RTP port pair until the call's actor runs; a panic before then,
   which the inbound router contains and answers `500`, now releases both (and the call's
   registry entry, if it was made). Guard M55. *(Amended 2026-12-30.)* `Dial` does the same: the
   control server contains a panic there, and without the release each one cost a channel until
   the next restart.

   *(Amended after the red-team review, RT-03, 2026-12-13.)* Panic log lines, in a call or
   outside one, are limited across the process to a burst of 10, then 1 a second, as parse
   failure lines are (ADR 0040); the next line written carries `suppressed`. A packet that
   trips a bug, sent at line rate, would otherwise write a full stack at ERROR for each one.
   `sip_panics_total` still counts every panic. Guard M54.

10. **A recording keeps the bucket owner it started with** *(amended after the coverage
    review, COV-2, 2026-12-13; amends the owner rule of ADR 0041).* The spool item stores
    `bucket_owner` (the consumer's `RECORDING_BUCKET_OWNER` when the recording starts, `""`
    when none) next to its bucket, region and key, and every upload of the item sends that
    value as `ExpectedBucketOwner`. Before, the owner was looked up by bucket name in a table
    built from the current configuration, so a recording spooled before the consumer's bucket
    changed went out with no owner check, or with the owner of another consumer that now
    names the old bucket. Items written by an older version (no `bucket_owner`) still use
    that table, and the start-up scan logs one warning per item. An item whose bucket is no
    longer the consumer's current bucket is neither refused nor re-targeted: during a planned
    move its old bucket is still valid and owned by the same account, while refusing would
    strand those recordings in `failed/`, and re-targeting could change region and the key
    prefix the role allows. `docs/operations.md` section 8 gives the order for a bucket move.
    Guard M58.
11. **Crash recovery re-applies the call-time rules to journal entries** *(amended after the
    coverage review, COV-1, 2026-12-13; amends ADR 0030).* Journal entries are checked for
    their shape only when they are read, and they outlive configuration changes. Before a
    recovered call's BYE, its destination (and the redial address of an inbound TCP call) is
    classified with the trunk guard (`trunks.HostGuard.DestinationProblem`, the same rule
    as for a resolved trunk host: public only, never the edge's own addresses, with
    loopback and private ones allowed only under `GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS`). A
    refused destination gets no BYE and is not let through the source filter (reported as
    `bye_skipped`); a refused redial address is dropped. Each stored per-call callback URL
    must pass the consumer's current allowed prefixes (`urlpolicy`, as at call time), or it
    is dropped and that event goes to the consumer's configured URL; a removed consumer's
    callback is dropped by the dispatcher, as before. A deleted trunk or removed consumer
    does not stop the BYE: ending the carrier leg is the journal's purpose, and no trunk is
    configured at that moment anyway. Signing journal entries was not done: the key would
    sit with the same uid as the journal. Guards M59 and M66.

    *(Amended by fix group H, 2026-12-13.)* The same rule applies to recording spool
    items, which outlive configuration changes in the same way: when the uploader resumes
    the spool at start-up, each per-call callback URL stored in an item must pass the
    consumer's current allowed prefixes, or it is dropped with a log line (`recording
    spool: stored callback URL outside the consumer's allowed prefixes`) and the recording
    callback goes to the consumer's configured URL. The item on disk is not rewritten; the
    check is made again at every start. Test: `TestSpoolResumeReappliesCallbackURLRules`.
    Guard M67.
12. **Trunk host resolution at `PUT /v1/trunks` has its own deadline** *(amended after the
    coverage review, item 5, 2026-12-13).* The lookup ran under the request's context only,
    which ends when the client goes away, so a DNS server that never answers held the
    request for as long as Go's resolver kept retrying. It is now bounded to 5 s
    (`trunks.DefaultResolveTimeout`); a lookup that runs out is refused like any other
    unresolvable host (`invalid_trunk_host`, `problem: unresolvable`).

## Consequences

- Normal traffic sees no change. A carrier that floods requests inside its own dialogs is
  limited at 2000/s per address; a request with a repeated dialog header, which no correct
  SIP element sends, gets 400; a trunk answering over UDP with a response over 32 KiB loses
  it (use TCP).
- Operators: two new variables with safe defaults; five duration variables now refuse values
  above their maximum at start-up (exit 2). `sip_unknown_source_drops_total` gains the reasons
  `stray_response` and `too_large`, which the existing `GossipUnknownSourceDropSpike` alert
  covers; `sip_panics_total` gains components with consumer `none`.
- Recordings: the spool item gains `bucket_owner`; an older edge reading it ignores the
  field and falls back to its owner table, so a rollback is safe. A recording spooled before
  a bucket move and uploaded after it is refused (403, then `status: failed` after
  `GOSSIP_RECORDING_MAX_SPOOL_AGE`) if its old bucket now belongs to another account, instead
  of being stored there.
- Consumers: no API change. A consumer that keeps more than 256 connections open to the
  control API from one address needs the per-IP cap raised.
- Not done: a per-dialog bucket (one dialog cannot starve its siblings of the known bucket
  either), and checking a response's branch against sipgo's client transactions before
  parsing (sipgo does not expose them, and the edge does not choose its branches).

## Alternatives considered

- **Keep known-dialog requests without a token, restricted by method and tag.** Safe against
  spoofers, but a carrier could still send unbounded requests in its own dialogs.
- **A per-IP response bucket.** Bounds parsing cost, but a spoofer could drain it and drop a
  trunk's real responses: exactly what ADR 0007 refuses.
- **Raise sipgo's read buffer to 64 KiB.** Doubles the memory of every SIP TCP connection for
  datagrams no trunk sends in practice.
- **`golang.org/x/net/netutil.LimitListener`.** Blocks Accept at the cap, so one client holding
  every slot leaves the others waiting; it has no per-IP cap.

## References

- `docs/research/prior-art.md#PA-9`: per-source token buckets (Kamailio pike), size limits and
  `sanity_check()` before any work (Kamailio), which items 1 to 5 refine.
- No prior art applies to items 6 to 9: `docs/research/prior-art.md` covers SIP and RTP
  behaviour, not log handling, HTTP server limits, configuration bounds or panic containment.
- ADR 0007 (security model, D4 amended here), ADR 0040 (privacy of SIP diagnostics, extended
  here), ADR 0041 (control API hardening), `docs/operations.md` sections 2, 6 and 12.
- RFC 3261 §8.1.1.7 (branch magic cookie), §12.2 (dialog identification by tags), §18.1.1
  (message size and transport).
