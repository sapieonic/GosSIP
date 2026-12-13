# 0022. Consumer URLs must match configured prefixes

- Status: Accepted
- Date: 2026-12-08
- Deciders: lead

## Context

Consumers pass URLs per call: `stream_url`, `callback_urls`, a DID `offer_url`, and the stream URL
in an inbound answer. The edge then makes signed requests to them from inside the private
network. Consumer services live on private addresses, so the trunk-host rule (public addresses
only, ADR 0007) cannot apply. Without a check, one consumer's token could make the edge call any
internal host, or send another consumer's audio somewhere unexpected.

## Decision

*Amended by ADR 0041: URLs must also be canonical (no re-escaped path, no ambiguous
segments), and two consumers may not list the same host and port.*

- Each consumer is configured with **allowed URL prefixes** (scheme, host, optional port and
  path prefix), for example `wss://agency.internal.example/api/v1/`.
- Every consumer-supplied URL must start with one of that consumer's prefixes, compared on the
  parsed URL (scheme and host case-insensitive, no userinfo, no fragment). Otherwise
  **422 `url_not_allowed`** with `details.field` and `details.url`.
- `wss://` and `https://` are required unless the operator enables plain schemes for local
  development.
- Redirects are not followed for callbacks, offers or WebSocket upgrades.
- The configured default callback and offer URLs are trusted (operator-set).

## Consequences

- A leaked consumer token cannot be used to probe the private network through the edge.
- Consumers must tell the operator about new hosts before using them.
- `stream_url` is treated as a secret (it often carries a token) and is never echoed in API
  responses.

## References

- `docs/research/prior-art.md#PA-9` (no routing of untrusted input to arbitrary destinations).
- `docs/research/library-evaluation.md` §5 (custom `HTTPClient` for the WebSocket dial).
- `api/fixtures/error-url_not_allowed.json`.
