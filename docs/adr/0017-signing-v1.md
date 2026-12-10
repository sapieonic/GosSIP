# 0017. Request signing v1: HMAC-SHA256 over a seven-line canonical string

- Status: Accepted
- Date: 2026-12-08
- Deciders: lead

## Context

Consumers must know that callbacks, inbound offers and media WebSocket upgrades come from the
edge and were not changed or replayed. The brief asks for HMAC-SHA256 over method, URL,
timestamp, nonce and body, in headers.

## Decision

- Headers: `X-Gossip-Consumer`, `X-Gossip-Timestamp` (unix seconds), `X-Gossip-Nonce` (32 hex,
  new per attempt), `X-Gossip-Signature: v1=<hex>[,v1=<hex>]`.
- Canonical string: seven fields joined by a single LF, no trailing LF:
  `v1`, METHOD (upper case), the URL exactly as sent (no normalisation), timestamp, nonce,
  consumer, lower-case hex SHA-256 of the raw body.
- Signature: lower-case hex HMAC-SHA256 keyed with the UTF-8 bytes of the consumer's callback
  secret.
- Verification: constant-time compare against every `v1=` entry, ±300 s skew, replay cache of
  (consumer, nonce) for at least 600 s, checked after the HMAC; ignore unknown versions.
- Rotation: the edge holds at most two secrets and sends one entry per secret.
- WebSocket upgrade: method GET, the full `stream_url`, empty body.
- Test vectors (5 positive, 1 rotation variant, 8 negative) are normative.

## Consequences

- Hashing the body keeps the canonical string small and binary-safe; signing the URL means
  consumers behind rewriting proxies must rebuild the URL they gave the edge.
- Signing the consumer id stops a secret shared across consumer ids from being replayed between
  them.
- Retries are re-signed; consumers de-duplicate by `event_id`, not nonce.

## References

- Brief §3 ("Callbacks").
- `api/signing.md`, `api/fixtures/signing-vectors.json`.
- Prior art: no prior art applies. `docs/research/prior-art.md` covers SIP and RTP behaviour and records no scheme for signing requests to applications; the scheme is specified in full in `api/signing.md`.
