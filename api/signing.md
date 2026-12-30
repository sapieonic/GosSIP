# GosSIP request signing, version 1

Every HTTP request the edge sends to a consumer is signed: callbacks (`ringing`, `answer`,
`hangup`, `recording`, `inbound-status`, `edge-started`), the inbound offer, and the WebSocket
upgrade request for the media stream. Consumers verify the signature before trusting anything in the request.

The signature proves two things: the request came from the edge (only the edge and the consumer
know the consumer's callback secret), and the method, URL, time, nonce, consumer and body were not
changed on the way.

Machine-readable test vectors: [`fixtures/signing-vectors.json`](fixtures/signing-vectors.json).

## 1. Secrets

* Each consumer has one or two **callback secrets**, set by the operator in edge configuration
  (never sent over the control API, never written to disk by the edge).
* A secret is an opaque ASCII string of at least 32 characters. The HMAC key is the secret's
  UTF-8 bytes, used as is (no hex or base64 decoding).
* Callback secrets are separate from the consumer's control API bearer token.

## 2. Headers

| Header | Value |
|---|---|
| `X-Gossip-Consumer` | The consumer id, for example `agency`. |
| `X-Gossip-Timestamp` | Unix time in whole seconds when the request was signed, decimal ASCII, no sign, no leading zeros. |
| `X-Gossip-Nonce` | 32 lower-case hex characters (128 random bits from a CSPRNG), new for every request **and every retry**. |
| `X-Gossip-Signature` | One or more entries `v1=<64 lower-case hex>`, separated by `,`. Optional spaces around entries are allowed. |

Callbacks also carry `X-Gossip-Event`, `X-Gossip-Event-Id` and `X-Gossip-Delivery-Attempt`.
These are **not signed**; read the event name and id from the signed body.

A retry of a callback is signed again with a new timestamp and nonce. The body (and so the
`event_id`) stays the same.

## 3. Canonical string

The bytes that are signed are seven fields joined by a single line feed (`0x0A`), **with no
trailing line feed**:

```
v1
<METHOD>
<URL>
<TIMESTAMP>
<NONCE>
<CONSUMER>
<BODY_SHA256>
```

| Field | Exact content |
|---|---|
| `v1` | The literal ASCII string `v1`. |
| `METHOD` | HTTP method in upper case: `POST` for callbacks and offers, `GET` for the WebSocket upgrade. |
| `URL` | The full URL exactly as the edge was given it and sent it: scheme, host, optional port, path and query, byte for byte. No normalisation: no lower-casing, no default-port removal, no re-encoding, no sorting of query parameters. No fragment. For the media WebSocket it is the `stream_url` itself, with its `ws://` or `wss://` scheme. |
| `TIMESTAMP` | Same characters as the `X-Gossip-Timestamp` header. |
| `NONCE` | Same characters as the `X-Gossip-Nonce` header. |
| `CONSUMER` | Same characters as the `X-Gossip-Consumer` header. |
| `BODY_SHA256` | Lower-case hex SHA-256 of the raw body bytes as sent on the wire (after any `Content-Encoding` is undone; the edge does not compress). For an empty body (the WebSocket upgrade) this is `e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855`. |

All fields are ASCII except the URL, which is used as UTF-8 bytes if it ever contains non-ASCII
characters (the edge only sends URLs it was given, and since ADR 0041 it refuses a URL whose path is not
percent-encoded exactly as it is sent, so in practice the path is ASCII; the query is sent as given).

Hashing the body, rather than putting it in the string, makes the canonical string the same size
for every request and keeps raw (possibly binary) bodies out of the string.

## 4. Signature

```
signature = lower_hex( HMAC-SHA256( key = UTF-8(secret), message = canonical_string ) )
X-Gossip-Signature: v1=<signature>
```

When the consumer has two active secrets (rotation), the edge computes one signature per secret
and sends both, the older one first:

```
X-Gossip-Signature: v1=<signature with old secret>,v1=<signature with new secret>
```

## 5. Verification (consumer side)

A request is valid only if **all** of these hold. Reject with HTTP 401 otherwise and do not act
on the body.

1. All four headers are present. `X-Gossip-Consumer` equals the consumer id you expect.
2. `X-Gossip-Timestamp` is 1–12 decimal digits and `|now − timestamp| ≤ 300` seconds.
3. Rebuild the canonical string from the method and URL you received the request on (see the
   note on proxies below), the three headers, and the SHA-256 of the raw body **before** any JSON
   parsing.
4. Parse `X-Gossip-Signature`: split on `,`, trim spaces, keep entries that start with `v1=`,
   ignore entries with other versions. No `v1=` entry → reject. More than 5 entries → reject.
5. For each of your secrets (one, or two while rotating) compute the expected signature and
   compare it with **every** `v1=` entry using a constant-time comparison (`hmac.Equal` in Go,
   `crypto.timingSafeEqual` in Node, `hmac.compare_digest` in Python). Accept if any pair matches.
6. Replay check: if `(consumer, nonce)` is already in your replay cache, reject. Otherwise add it
   with a lifetime of at least 600 seconds (the whole ±300 s window). Do this **after** the
   signature check, so unsigned junk cannot fill the cache.

Notes:

* **Proxies.** If a load balancer or ingress rewrites the host, scheme or path, rebuild the URL
  you handed to the edge (the configured callback URL or the `stream_url` you returned), not the
  one your framework reports. The simplest rule: verify against the exact string you gave the
  edge, plus the query string you received.
* **Body.** Verify over the raw bytes. Re-serialising parsed JSON will change the bytes.
* **Clock.** Keep consumer clocks in NTP sync; the window is ±300 s.
* **Duplicates.** A retried callback has a new nonce but the same `event_id`. Use `event_id` for
  de-duplication, not the nonce.
* **Multiple consumers.** If one service verifies for several consumer ids, keep secrets per
  consumer id and include the consumer id in the replay key.
* **Several replicas.** If more than one process or host verifies for the same consumer (several
  pods behind a load balancer), they must share **one** replay cache (Redis, the database, …).
  With a cache per replica, a captured request, including a media WebSocket upgrade, can be
  replayed to another replica within the ±300 s window and is accepted there. The upgrade's
  `X-Gossip-Call-Id` header is not signed: bind a socket to a call only from the signed `start`
  frame. (Security audit 2026-12, finding CRYPTO-4.)

## 6. WebSocket upgrade

The edge is the WebSocket **client**. On the HTTP/1.1 upgrade request to `stream_url` it sends:

```
GET /api/v1/webrtc-call/8812/pstn-stream?token=abc123 HTTP/1.1
Host: agency.internal.example
Upgrade: websocket
Connection: Upgrade
Sec-WebSocket-Version: 13
Sec-WebSocket-Key: ...
Sec-WebSocket-Protocol: gossip.media.v1
X-Gossip-Consumer: agency
X-Gossip-Timestamp: 1796724930
X-Gossip-Nonce: 9e8d7c6b5a4f30210fedcba987654321
X-Gossip-Signature: v1=f63d70a3684e1db5f7463c12d75b858f94f6bf93ab9d98fd3c9207f549e05cb7
X-Gossip-Call-Id: call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7
```

The signature uses method `GET`, the full `stream_url` (with `wss://` and the query), and the
SHA-256 of the empty body. The consumer verifies before completing the upgrade and answers 401
if verification fails; the edge then hangs up the call (`stream_unavailable`).
`X-Gossip-Call-Id` is not signed; trust the `call_id` in the `start` frame, which arrives over the
verified connection.

## 7. Secret rotation

1. Operator adds the new secret to the consumer's configuration next to the old one and restarts
   or reloads the edge. The edge now sends two `v1=` entries.
2. The consumer deploys the new secret (it may keep both for a while).
3. Operator removes the old secret from the edge. The edge now sends one entry.

At every step at least one signature matches what the consumer knows. The edge never sends more
than two entries.

## 8. Errors the edge treats as "not delivered"

A consumer that rejects a callback with 401 makes the edge record a delivery failure. 401 is a
4xx, so it is **not** retried; the event is dropped and counted
(`sip_callbacks_dropped_total{consumer,event,reason="http_4xx"}`). This makes a secret mismatch
loud in metrics without filling the retry queue.

## 9. Test vectors

All vectors use timestamp `1796724930` (2026-12-08T10:15:30Z) and these test-only secrets:

| Name | Secret |
|---|---|
| agency (old) | `gsk_test_agency_7f3c2a9e41b84d0c9a6e5f1d2b3c4a5e` |
| agency (new) | `gsk_test_agency_next_0b1c2d3e4f5061728394a5b6c7d8e9f0` |
| voice-core | `gsk_test_voicecore_5a4b3c2d1e0f9a8b7c6d5e4f3a2b1c0d` |

The values below were computed with a reference script and cross-checked with
`openssl dgst -sha256 -hmac`. `\n` in canonical strings means a single line feed byte.
Bodies are given exactly; `fixtures/signing-vectors.json` also has them in base64 (authoritative).

### V1. Normal POST callback (`post_callback`)

* Secret: agency (old). Method `POST`.
* URL: `https://agency.internal.example/api/v1/gossip/events`
* Nonce: `3f2a9c1e5b7d40a8b6c4e2f0a1b3c5d7`, consumer `agency`
* Body (260 bytes, one line, no trailing newline):

```
{"event":"hangup","event_id":"evt_01KBZ3VD4R8S0T2V4W6X8Y0Z2A","sequence":4,"call_id":"call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7","consumer":"agency","direction":"outbound","occurred_at":"2026-12-08T10:15:29.874Z","status":"busy","reason":null,"sip_status":486,"q850":17}
```

* Body SHA-256: `bdb2e46f2dbd1563ded64f27fcc42e713a6aeb9de8d8636a2bf3a73477ea01fb`
* Canonical string:
  `v1\nPOST\nhttps://agency.internal.example/api/v1/gossip/events\n1796724930\n3f2a9c1e5b7d40a8b6c4e2f0a1b3c5d7\nagency\nbdb2e46f2dbd1563ded64f27fcc42e713a6aeb9de8d8636a2bf3a73477ea01fb`
* `X-Gossip-Signature: v1=5a70563be20552baecc24eae18d8e2464048665f83d45b8b261d53cc38257dfb`

### V2. WebSocket upgrade, empty body (`ws_upgrade_get`)

* Secret: agency (old). Method `GET`.
* URL: `wss://agency.internal.example/api/v1/webrtc-call/8812/pstn-stream?token=abc123`
* Nonce: `9e8d7c6b5a4f30210fedcba987654321`, consumer `agency`, body empty.
* Body SHA-256: `e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855`
* Canonical string:
  `v1\nGET\nwss://agency.internal.example/api/v1/webrtc-call/8812/pstn-stream?token=abc123\n1796724930\n9e8d7c6b5a4f30210fedcba987654321\nagency\ne3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855`
* `X-Gossip-Signature: v1=f63d70a3684e1db5f7463c12d75b858f94f6bf93ab9d98fd3c9207f549e05cb7`

### V3. URL with port and query string (`post_query_string`)

* Secret: voice-core. Method `POST`.
* URL: `https://voice.internal.example:8443/hooks/gossip?tenant=t-42&path=a%2Fb&x=1`
  (signed as is: the port stays, `%2F` is not decoded, parameter order is kept)
* Nonce: `00112233445566778899aabbccddeeff`, consumer `voice-core`
* Body: `{"event":"ringing"}`
* Body SHA-256: `75ac2024a64fbd998c27841f6ffacfed244f45b47b51564c775e6f73c9d07460`
* Canonical string:
  `v1\nPOST\nhttps://voice.internal.example:8443/hooks/gossip?tenant=t-42&path=a%2Fb&x=1\n1796724930\n00112233445566778899aabbccddeeff\nvoice-core\n75ac2024a64fbd998c27841f6ffacfed244f45b47b51564c775e6f73c9d07460`
* `X-Gossip-Signature: v1=a935ab438554d81e80c44d5a4522bf7fb785bccaa28dc5855a6dfdd5d6bfe071`

### V4. Non-ASCII body (`unicode_body`)

* Secret: voice-core. Method `POST`.
* URL: `https://voice.internal.example/inbound/offer`
* Nonce: `a1b2c3d4e5f60718293a4b5c6d7e8f90`, consumer `voice-core`
* Body (UTF-8, not `\u` escaped):

```
{"event":"inbound-offer","event_id":"evt_01KBZ3WA0B1C2D3E4F5G6H7J8K","sequence":1,"call_id":"call_01KBZ3W9ZZ8Y7X6W5V4T3S2R1Q","consumer":"voice-core","direction":"inbound","occurred_at":"2026-12-08T10:15:30.002Z","client_ref":"नमस्ते-ग्राहक-७ ✓ café"}
```

* Body SHA-256: `b8ab596e8c93b0133c11f6293b1652e7578744677afc2acb68f3aa6717659476`
* Canonical string:
  `v1\nPOST\nhttps://voice.internal.example/inbound/offer\n1796724930\na1b2c3d4e5f60718293a4b5c6d7e8f90\nvoice-core\nb8ab596e8c93b0133c11f6293b1652e7578744677afc2acb68f3aa6717659476`
* `X-Gossip-Signature: v1=5adfe4dfaf1b62e0894e949181169ababe0cc0f8d027ec5848a85610d7e45bf0`

### V5. Rotation, two signatures (`rotation_two_signatures`)

* Secrets: agency (old) and agency (new). Same URL and body as V1.
* Nonce: `fedcba9876543210fedcba9876543210`, consumer `agency`
* Canonical string:
  `v1\nPOST\nhttps://agency.internal.example/api/v1/gossip/events\n1796724930\nfedcba9876543210fedcba9876543210\nagency\nbdb2e46f2dbd1563ded64f27fcc42e713a6aeb9de8d8636a2bf3a73477ea01fb`
* `X-Gossip-Signature: v1=9b143c39652a4075293c317b5525d94c72734ee5717f9359281900166e2e20ed,v1=7a42b841ee89eead9f94ea6ca57abf88301f6bcb887958024f58f6e71ff119db`
* A verifier holding only the new secret accepts (second entry). A verifier holding only the old
  secret accepts (first entry; vector `rotation_verifier_has_old_secret`).

### Negative vectors

All start from V1 (`post_callback`) unless stated. Verifier time is `1796724937` (timestamp + 7)
unless stated.

| id | Change | Expected |
|---|---|---|
| `neg_tampered_body` | Body has `"sip_status":480` instead of `486`; headers unchanged. | reject: signature mismatch |
| `neg_wrong_secret` | Verifier uses the voice-core secret. | reject: signature mismatch |
| `neg_stale_timestamp` | Verifier time is timestamp + 301. | reject: timestamp out of window |
| `neg_future_timestamp` | Verifier time is timestamp − 301. | reject: timestamp out of window |
| `neg_replayed_nonce` | `(agency, 3f2a9c1e5b7d40a8b6c4e2f0a1b3c5d7)` already in the replay cache. | reject: nonce replayed |
| `neg_wrong_url` | Verifier rebuilds the URL with path `/api/v1/gossip/events2`. | reject: signature mismatch |
| `neg_only_unknown_version` | Header is `v2=5a70…7dfb` (no `v1=` entry). | reject: no v1 signature |
| `neg_consumer_header_mismatch` | `X-Gossip-Consumer: voice-core` sent to the agency verifier. | reject: consumer mismatch |

The Go package `internal/signing` must pass every vector in `fixtures/signing-vectors.json`, in
both directions (sign: produce the exact header; verify: return the expected result). The
`expect_reason` strings (`ok`, `missing_header`, `bad_timestamp`, `timestamp_out_of_window`,
`consumer_mismatch`, `no_v1_signature`, `too_many_signatures`, `signature_mismatch`,
`nonce_replayed`) are the error kinds the Go verifier returns.
