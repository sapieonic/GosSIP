# 0041. Control API and consumer configuration hardening (security audit 2026-12)

- Status: Accepted; the bucket owner rule is amended by
  [0042](0042-robustness-and-flood-limits.md) item 10 (the owner is stored with each recording)
- Date: 2026-12-13
- Deciders: lead (security audit, fix group C)

## Context

The 2026-12 security audit (`docs/security/threat-model.md`) found a group of low and
informational gaps in the control API and in how consumers are configured. None gives access
to another consumer's calls, but each widens what a client in the VPC, a buggy client, or an
operator's copy-and-paste mistake can do:

- Failed bearer tokens were only counted, so a host in the VPC could try tokens at line rate
  (audit API-1).
- An empty `Idempotency-Key` header was treated as "no key", so a client bug silently turned a
  retry into a second dial (API-7).
- The control API extracted `traceparent` before authentication, so any client could choose
  the trace id of its request and force it to be sampled under any ratio (CRYPTO-2; ADR 0035
  item 6 accepted this as a known risk).
- Only control tokens were checked for uniqueness; a callback secret could equal another
  consumer's callback secret, a control token or the admin token (CRYPTO-3).
- The URL allowlist compared RFC 3986 paths, but consumer servers normalise paths their own
  way (`..;` in Tomcat and Spring, `\` in IIS), and a path that Go re-escapes on the wire is
  signed in one form and received in another (API-3, CRYPTO-7).
- The local-use NAT64 prefix `64:ff9b:1::/48` was classed private without looking at the IPv4
  address it embeds, so `64:ff9b:1::a9fe:a9fe` passed the egress check (verifier finding).
- S3 uploads did not name the account expected to own the bucket (INFRA-3).
- A consumer named `testportal` was accepted silently on any edge (API-8).

Agency and voice-core may share a NAT or egress address, so any per-address limit must never
let one failing client lock the other out for good.

## Decision

1. **Failed-authentication throttle per source address.** A token bucket per source (the
   IPv4 address, or the IPv6 /64) allows 20 failed bearer authentications in a row and earns
   one more attempt every 3 s (20 a minute). Every token is compared in constant time, and a
   **valid token is always accepted**, whatever the bucket holds. Only a wrong or malformed
   token takes from the bucket; a request that authenticates, or carries no token, takes
   nothing. Over budget, a request whose token fails is answered `429 rate_limited` with
   `Retry-After` and `details.reason = auth_failures` instead of 401, costs nothing more, and is
   counted as `sip_control_auth_failures_total{reason="throttled"}`. The limiter holds at most
   4096 sources; sources whose budget is full again are dropped first. Every operation declares
   the 429 (`AuthFailuresThrottled`; `createCall` keeps its `TooManyRequests`). No proxy sits in
   front of the control API, so the peer address is the real client. A correct client behind
   a shared address is never refused because another client keeps failing. Tokens are 32 or
   more random characters, so guessing one online is infeasible whatever the rate; the
   throttle bounds the noise, log volume and CPU that a failing client costs, and availability
   for correct clients matters more than slowing a guesser who cannot win. Guard M50.
   *(Amended after the second code review, 2026-12-13.)* The check and the charge are one
   step under the limiter's lock, so concurrent bad tokens from one source cannot all pass
   the check first. When the limiter holds 4096 sources it forgets, after those whose
   budget is full again, the source closest to a full budget (the least recent failure
   among equals), so a throttled source is forgotten last and a client cannot reset its
   budget by failing from many other addresses. Guard M57.

   *Revised after review (2026-12-13):* the first version refused every request from an
   over-budget address before comparing its token, so a failing neighbour behind a shared NAT
   locked a correct consumer out (11 of 120 requests succeeded in the review's test, 0 of 1200
   in the red team's). Valid tokens are now always accepted.
2. **An empty `Idempotency-Key` is a 400.** A header that is present but empty (or only white
   space) is `400 invalid_request` (`details.field = Idempotency-Key`,
   `details.problem = pattern`), as the contract's 1–255 pattern says.
3. **Only an authenticated caller's `traceparent` parents its span** (amends ADR 0035
   item 6). The bearer token is checked by an identify stage before the tracing middleware
   (the comparison runs once; refusals are still answered, traced and counted inside the
   span). For a request whose token identifies a consumer or the admin, nothing changes: its
   span, and for `POST /v1/calls` the whole call, continue the consumer's trace, and the
   sampler follows the consumer's flag (ADR 0035 item 2, as the consumer guide documents).
   Any other request gets a **new root span**, sampled by the operator's ratio alone, with the
   incoming span context kept only as a **span link** (its `tracestate` dropped), and
   `X-Gossip-Trace-Id` names the edge's trace. `GET /v1/health` without a token is unchanged:
   it makes no span and only echoes the caller's own trace id.
4. **Every secret value is unique.** The admin token, every control token and every callback
   secret go into one set; a value held by two variables refuses to start (exit 2), and the
   error names only the variables. Guard M51.
5. **Consumer URLs are canonical and unambiguous** (amends ADR 0022). `internal/urlpolicy`
   refuses a URL, submitted or allowlisted, whose path is not percent-encoded exactly as Go
   sends it (a raw space, non-ASCII, `|`, ...), so the signed URL is the URL the consumer
   receives, and any path segment that is `.` or `..`, contains `;`, a backslash (raw or
   `%5C`), `%2F` or `%2E`. Requests get `422 url_not_allowed` (the existing code for a URL the
   allowlist refuses). Configuration applies the same rule to `CALLBACK_URL`,
   `INBOUND_OFFER_URL` and `ALLOWED_URL_PREFIXES` (exit 2, without echoing the value), and
   refuses two consumers whose allowlists name the same host and port. The query is not
   restricted. Guard M52. *(Amended after the second code review, 2026-12-13.)* A segment
   is also refused when it ends in a dot or encoded white space (`..%20`, `...`, `a.`:
   Windows and IIS trim them, so `..%20` is `..`), or holds a full-width `.`, `/` or `\`
   (`%EF%BC%8E`, `%EF%BC%8F`, `%EF%BC%BC`, which Windows best-fit maps to ASCII) or an
   encoded NUL. A segment may still start with dots (`.well-known`, `..x`).
6. **Local-use NAT64 addresses are classified by their embedded IPv4.** For
   `64:ff9b:1::/48` (RFC 8215) the IPv4 address in the /96 form (RFC 6052), the one NAT64
   gateways use, is decoded; if it is not public, the address takes its class (link-local,
   loopback, reserved, ...); otherwise it stays private.
7. **Expected bucket owner.** Optional `GOSSIP_CONSUMER_<ID>_RECORDING_BUCKET_OWNER`, a
   12-digit AWS account id, is sent as `ExpectedBucketOwner` on every `PutObject` to that
   consumer's bucket, so S3 refuses the upload (403, retried and alerted like any failed
   upload) when another account owns a bucket of that name. A recording bucket without it
   draws a start-up warning. Presigned GET URLs are not changed: the SDK would put
   `x-amz-expected-bucket-owner` in the signed query string, and whether S3 honours it there
   could not be checked from the audit environment.
8. **`testportal` warns.** A consumer named `testportal` draws a start-up warning unless
   `GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP` is set (local development). It is not refused: the
   staging edge runs the portal on test days, and shows the warning too. The configuration has
   no reliable environment name (`deployment.environment.name` in `OTEL_RESOURCE_ATTRIBUTES`
   is optional and only read when export is on), so the development switch is the signal.

## Consequences

- Consumers with correct tokens see no change from items 1 and 3. A client with a stale token
  after a rotation sees `429` after 20 failures, then one 401 every 3 s.
- Consumer-visible, for odd input only: an empty `Idempotency-Key` is a 400; URLs with `;`,
  backslashes, encoded `/` or `.`, or unencoded characters in the path are
  `422 url_not_allowed`; a 401 or 429 response's `X-Gossip-Trace-Id` is the edge's trace, not
  the caller's. None of the contract fixtures uses such input.
- Operators: start-up refuses reused secrets, non-canonical consumer URLs and two consumers on
  one host and port; it warns about recording buckets without an owner and about a
  `testportal` consumer. `deploy/gossip.env.example` sets the bucket owner.
- `sip_control_auth_failures_total` gains `reason="throttled"`; the existing
  `GossipControlAuthFailures` alert covers it.

## Alternatives considered

- **A lock-out per address** (like the test portal's login lock). Simpler, but on a shared
  NAT one failing client would lock out the other for the whole lock period.
- **Refusing every request from an over-budget address before comparing its token** (the
  first version of item 1). Stops the 200-versus-429 signal, but that signal is worthless
  against tokens of 32 random characters, and a failing neighbour on a shared NAT locks out a
  correct client for as long as it keeps failing.
- **Keying the bucket on (source, token fingerprint).** Also keeps the correct client running,
  but an attacker who varies the token gets a fresh bucket per guess, so it bounds nothing.
- **Always starting a new root and linking every remote parent.** Removes the risk for
  authenticated consumers too, but breaks the documented trace joining (consumer guide §13).
- **Refusing a `testportal` consumer in production.** The edge has no reliable production
  signal; refusing would also need a staging switch.

## References

- `docs/research/prior-art.md#PA-9`: per-source token buckets with automatic expiry (Kamailio
  pike and `ipban`) and security events for repeated authentication failures (Asterisk); the
  throttle applies the same idea to the control API's bearer tokens.
- No prior art applies to items 2 to 8: `docs/research/prior-art.md` covers SIP and RTP
  behaviour, not HTTP idempotency, trace context, URL normalisation, IPv6 address classes or
  S3 access.
- ADR 0022 (URL allowlist), ADR 0035 (trace sampling, item 6 amended here), ADR 0031 (test
  portal), ADR 0006 (recordings into the consumer's bucket).
- RFC 6052 and RFC 8215 (NAT64 prefixes); W3C Trace Context; AWS S3 `ExpectedBucketOwner`
  and the IAM `s3:ResourceAccount` condition key.
