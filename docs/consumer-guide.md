# Consumer guide

How a product (Agency, voice-core, or a future one) integrates with GosSIP. GosSIP is built to
look like "one more carrier", so the integration should be a new carrier adapter next to the
VoiceLink, Plivo, Twilio and VoBiz ones, not a new engine.

**In Node.js, start with the SDK** in [`sdk/node`](../sdk/node/README.md). It has what this guide asks for:
the push of trunks and DIDs (section 5), repeats of a dial (section 4), signature checks, callbacks and the
media WebSocket. Read this guide for what they mean, and for other languages.

The contracts are the source of truth; this guide explains how to use them:

| Contract | What |
|---|---|
| [`api/openapi.yaml`](../api/openapi.yaml) | Control API and the callback webhooks |
| [`api/asyncapi.yaml`](../api/asyncapi.yaml) | Media WebSocket |
| [`api/schemas/`](../api/schemas/) | JSON Schemas for every callback, frame and the offer answer |
| [`api/signing.md`](../api/signing.md) | Request signing v1, with test vectors |
| [`api/failure-mapping.md`](../api/failure-mapping.md) | How SIP outcomes become `status` / `reason` and errors |
| [`api/fixtures/`](../api/fixtures/) | Golden examples to pin in your tests |

## 1. What you get from the operator

The operator configures your consumer in GosSIP (never through the API):

| Item | Use |
|---|---|
| Consumer id (`agency`, `voice-core`) | Sent in `X-Gossip-Consumer`; signed. |
| Control token (1 or 2, for rotation) | `Authorization: Bearer <token>` on every control API call. It identifies you. |
| Callback secret (1 or 2) | Verifies callbacks, inbound offers and WebSocket upgrades. |
| Default callback URL | Where callbacks go unless you override per call. |
| Default inbound offer URL | Where inbound offers go unless a DID overrides it. |
| Allowed URL prefixes | Every URL you pass (stream, callbacks, offer) must start with one, or you get `422 url_not_allowed`. Ask the operator before using a new host or path. The URL must also be in canonical form: its path percent-encoded exactly as it is sent (`%20`, not a space; `%C3%A9`, not `é`), with no `.`/`..` segments, no `;` path parameters, no backslash, no `%2F`, `%2E`, `%5C`, `%00` or full-width `.`, `/` or `\` in the path, and no segment ending in a dot or encoded white space (`a.`, `..%20`); otherwise it is `422 url_not_allowed` too (ADR 0041). The query is not restricted. |
| Your own host and port | No two consumers may have allowed URL prefixes on the same host and port: the edge refuses to start if they do (ADR 0041). If you share an API gateway with another consumer, you need your own host name on it (or your own port), and all your callback, offer and stream URLs must use it. |
| Quotas | Reserved channels, maximum channels and CPS. |
| Recording bucket, prefix, region | Where your recordings land. GosSIP's role needs `s3:PutObject` there. |
| Control API base URL | A private address, for example `http://10.0.1.20:8080`. |

**BREAKING in the 2026-12 security audit release** (for some deployments; the API contract is
unchanged):

* **Shared host and port.** If your allowed URL prefixes name the same host and port as
  another consumer's (for example both behind one API gateway), the edge no longer starts.
  You and the operator must move your URLs to a host name or port of your own (row "Your own
  host and port" above) before that release is deployed.
* **Stricter URL paths.** A URL whose path has a segment ending in a dot or encoded white
  space (`a.`, `..%20`, `x%09`), an encoded NUL (`%00`) or a full-width `.`, `/` or `\` is
  now `422 url_not_allowed`. Check the stream, callback and offer URLs you pass; rename any
  path segment that ends in a dot. The operator's configured URLs follow the same rule (the
  edge refuses to start otherwise).

## 2. Mapping to your existing carrier shape

| Today (VoiceLink, Plivo, Twilio, VoBiz) | With GosSIP |
|---|---|
| REST "make call" | `POST /v1/calls` with `to`, `from`, `trunk_id`, `stream_url`, optional `stream_params`, `callback_urls`, `ring_timeout_s`, `max_duration_s`, `record`, `client_ref`; `Idempotency-Key` header. |
| Carrier account / SIP domain | A trunk you push with `PUT /v1/trunks/{id}` (host, auth, number format, caller-ID header, limits). |
| REST "hang up" | `DELETE /v1/calls/{id}` (CANCEL before answer, BYE after). |
| Signed status webhooks | Signed callbacks: `ringing`, `answer`, `hangup`, `recording`, `inbound-status`; and `edge-started`, which is about GosSIP itself (section 5). |
| Carrier opens a media WebSocket to you | GosSIP opens a WebSocket to the `stream_url` you gave, on answer. |
| Inbound call webhook answered with XML | Signed `inbound-offer` POST answered with JSON `stream` or `reject`. |
| Recording URL from the carrier | Recording in your own S3 bucket; `recording` callback; `GET /v1/calls/{id}/recording` gives a 302 to a presigned URL. |

**Agency.** Keep your existing media endpoint. Pass it as the `stream_url` when dialling:
`wss://agency.internal.example/api/v1/webrtc-call/8812/pstn-stream?token=abc123`. GosSIP
connects to it when the callee answers, exactly as VoiceLink/Plivo/Twilio do today. Your server
relays the audio to the agent's browser or app as before. The `token` in the query is yours;
GosSIP signs the whole URL as given (section 8) and never echoes `stream_url` in API responses.

**voice-core.** Your `generic_sip` provider can become the GosSIP adapter: replace
`sip:{number}@{sip_domain}` dialling with `POST /v1/calls` against a trunk you pushed for the
customer's SIP connection. Add a "gossip" media dialect next to the existing ones (section 7).

## 3. Dialling

```http
POST /v1/calls HTTP/1.1
Authorization: Bearer <agency token>
Idempotency-Key: lead-48213-attempt-1
Content-Type: application/json

{"to":"+919812345678","from":"+918045671234","trunk_id":"vobiz-mumbai-1",
 "stream_url":"wss://agency.internal.example/api/v1/webrtc-call/8812/pstn-stream?token=abc123",
 "stream_params":{"campaign":"diwali-2026"},"ring_timeout_s":45,"max_duration_s":3600,
 "record":true,"client_ref":"lead-48213"}
```

Numbers are E.164 with `+`; GosSIP rewrites them to the trunk's `number_format` on the wire.
A `to` or `from` that the format would turn into a different number is refused with `400
invalid_request`, `details.field` `to` or `from`, `details.problem:
number_not_dialable_on_trunk`, and nothing is sent. On a `national_0` or `national` trunk with
country code 91, `+910441234567` or `+9100441234567` would be written `00441234567`, which the
carrier dials as the international number +44…. Real numbers whose national part starts with 0
after the country code (Italy +39 06…, Côte d'Ivoire +225 0…) are refused the same way on
`national` and `national_0` trunks, because those formats cannot represent them unambiguously;
dial them on a trunk with an `e164_plus` or `e164_digits` format.

The request **blocks** until the first SIP 1xx (usually 100 Trying, well under a second), a final
response, or about 4 s:

| Result | Meaning | Callbacks |
|---|---|---|
| `201` with the call (`id: call_…`, `state: dialing`, or `ringing` when the first 1xx was 180/183) | The trunk accepted the INVITE. | `ringing` (once), `answer`, then exactly one `hangup`. |
| `502 refused` / `502 auth_rejected` / `429 rate_limited` | The trunk said no before any 1xx. `details.call_status` / `call_reason` still say "busy" or "invalid number". | **none** |
| `504 not_sent` | No answer from the trunk in time, or DNS/connect failure. The attempt is abandoned. | **none** |
| `500 internal_error` with `details.reason: invite_maybe_sent` | GosSIP failed when the INVITE may have been out: the phone may have rung. GosSIP ends that call itself. | `hangup` if `details.call_id` names a call; you never got a `201` for it |
| `500 internal_error` with `details.reason: invite_not_sent` | GosSIP failed before the INVITE: nobody was called, the attempt is over. | **none** |
| `500 internal_error` without a `details.reason` | Unknown (section 4). | do not wait for one |
| other 4xx, `503` | Refused by GosSIP; this request sent nothing. | none |

Handle the same outcome on both paths. A trunk that sends `180` and then a final failure
within a millisecond or so can be seen in either order, so the same number may give a `502
refused` one time and `201` followed by a `failed` `hangup` the next.

After `201`, everything else comes as callbacks. Use `GET /v1/calls/{id}` (live calls, and ended
calls for 24 h) to reconcile, not to poll.

**Hang up** with `DELETE /v1/calls/{id}`: `202` with `state: ending`; the `hangup` callback
follows. `404` means the call has already ended. Closing the media socket is **not** a hang-up:
GosSIP keeps the call up and reconnects (section 7); only if that fails does the call end as
`stream_lost`.

**Recording**: `record: true` at dial time, or `POST /v1/calls/{id}/recording` during the call
(covers only the rest of the call; cannot be stopped early). Your consumer needs a recording
bucket: without one a dial with `record: true` gets `400 invalid_request`
(`details.problem: no_recording_bucket`), `POST …/recording` gets `409 conflict`
(`details.reason: no_recording_bucket`), and an offer answer with `record: true` counts as no
answer (section 6). After the call the `hangup` callback has `recording_pending: true`, and
exactly one `recording` callback follows: `recording.status: uploaded` when the file is in your
bucket (minutes later, or after a GosSIP restart), or `recording.status: failed` with a
`failure_reason` when GosSIP gave up on it (`upload_gave_up`: your bucket refused the upload for
the operator's maximum spool age, 7 days by default; `audio_lost`; `spool_error`). A failed
recording is gone: there is nothing to fetch. An uploaded recording with `recording.truncated:
true` is incomplete: GosSIP's spool disk filled up (or a write failed) during the call, or
GosSIP stopped mid-call and repaired the file when it started again, so the file holds only the
audio up to that point and `duration_ms` is shorter than the call; treat it
as partial (for example, do not bill or transcribe it as the whole call). `truncated: false` (or
the field missing, from older GosSIP versions) means the recording covers the whole call, or
the rest of it for a recording started mid-call. `recording_pending: false` means no `recording`
callback will come (nothing was recorded, or recording could not start; `GET /v1/calls/{id}`
then shows `recording.status: failed` if it was asked for).

## 4. Idempotency

Send an `Idempotency-Key` header on every `POST /v1/calls` (1–255 printable ASCII; use your own
attempt id). Keys are per consumer, kept 24 h in memory. An `Idempotency-Key` header that is
present but empty (or only white space) is refused with `400 invalid_request`
(`details.field: Idempotency-Key`); leave the header out if you have no key.

| Situation | Answer |
|---|---|
| Same key, same body | The stored answer is replayed byte for byte with `Idempotent-Replayed: true`. "Same" is the same JSON value: key order, whitespace, string escapes and number spelling (`1`, `1.0`, `1e0`) do not matter; numbers compare by exact value. |
| Same key, different body | `409 idempotency_conflict`, `details.reason: body_mismatch`. |
| Same key while the first request still waits for the trunk | `409 idempotency_conflict`, `details.reason: in_progress`, retry after 1 s. |
| Refusal by GosSIP (`invalid_request`, limits, `trunk_down`, `draining`, …) | Not stored: retrying with the same key is safe and may succeed. |
| The trunk's refusal or no response: `auth_rejected`, `refused`, `rate_limited`, `not_sent` | Stored: the same key replays it for 24 h, also after `retry_after_s`. Another attempt needs a new key. |
| `500 internal_error` with `details.reason: invite_maybe_sent` | Stored: the same key replays it. The callee may have been called, so do not start a new attempt because of it. |
| `500 internal_error` with `details.reason: invite_not_sent` | Not stored, and certainly nothing was sent: close the attempt, or retry it once with the same key. No callback will come. (The error code `not_sent` is something else: the INVITE got no response.) |
| `500 internal_error` without a `details.reason` | Unknown: GosSIP failed where it could not tell, or is an older version. The phone may have rung and the key may be gone: do not repeat the request, and do not dial again by yourself. |
| After a GosSIP restart (new boot id) | Keys are gone: the same key **dials again**, unless the request carries `X-Gossip-Expected-Boot-Id` (below). |
| `X-Gossip-Expected-Boot-Id` is not the boot id of the process that answers | `409 idempotency_conflict`, `details.reason: boot_id_mismatch`. This request dialled nothing and did not use the key. |

**New attempt:** use a **new** key, and send in `X-Gossip-Expected-Boot-Id` the boot id of the latest
answer you have from GosSIP: `boot_id` of `GET /v1/health`, or `X-Gossip-Boot-Id` of any response.
Keep both with the attempt. If you know no boot id yet, leave the header out (a placeholder such as
`none` is a `400`) and do not repeat that dial. GosSIP needs the header only on a repeat, so you may
also just keep the boot id with the first request and send it with the repeats.

**No answer** (a network error, a time-out, or a response without `X-Gossip-Boot-Id`, such as a `502`
or `504` of a proxy in between): you do not know whether the phone rang. Repeat the request with the **same** key, the same body and the **same**
`X-Gossip-Expected-Boot-Id`, never a newer one:

1. Read `GET /v1/health`. If its `boot_id` is not the one you kept, or you kept none, stop: GosSIP
   restarted, and the call, if there was one, ended with the old process.
2. Send the request again. The header covers a restart between the two steps: the new process
   answers `409 boot_id_mismatch` instead of dialling.

| Answer | What it says about the first request |
|---|---|
| `201`, `502`, `504`, `429 rate_limited` with a `details.call_id`, `500` with `invite_maybe_sent` | The outcome. It is replayed, or the first request never arrived and this one dialled. |
| `409` `in_progress` | It still waits for the trunk. Repeat after 1 s. |
| `409` `boot_id_mismatch` | GosSIP restarted. The first request may have dialled: treat the attempt as unknown, and do not dial it again by yourself. If you sent the request only once, and nothing between you and GosSIP repeats requests (a proxy or an HTTP client that retries by itself), nothing was dialled: sync (section 5) and send it with the new boot id. |
| Another refusal by GosSIP (limits, `trunk_down`, `draining`, `404`, …), or `500` with `invite_not_sent` | The key was free, so the first request dialled nothing. |
| `500` without a `details.reason` | Nothing. Treat the attempt as unknown. |
| `401`, `409` `body_mismatch`, `429` with `details.reason: auth_failures` | Nothing. Fix the request and repeat it. |

**A GosSIP version from before the header** (before ADR 0046) ignores it, and nothing in its answers
tells you. That is why step 1 stays. Against such a version a restart between steps 1 and 2 still
dials twice, and any `500` may be a call that went out and whose key was dropped. Its `500` has no
`details.reason`, so it is unknown, as above.

## 5. Push trunks and DIDs on every new boot id

GosSIP keeps trunks and DIDs in memory only. A process that starts has empty tables and a new
**boot id**, which `GET /v1/health` returns and every response carries in `X-Gossip-Boot-Id`. You
push your trunks and DIDs to it, and again after each restart. You do not need to poll for that:
GosSIP tells you when it starts. In Node.js, `TrunkSync` of the [SDK](../sdk/node/README.md) does all of this
section; you give it a function that reads your tables.

**When to push.** Remember two things: `last_pushed_boot_id`, the boot id of the process you last
pushed everything to, and `dirty`, which says that this process may not have what your tables say.

| Trigger | What to do |
|---|---|
| **You start** (deploy, crash, new replica) | `dirty = true`, then sync. Push everything, always, even if the boot id is one you know: your tables may have changed while you were down. |
| **An `edge-started` callback arrives** | Answer 2xx at once, then sync. |
| **A response has an `X-Gossip-Boot-Id` other than `last_pushed_boot_id`** | Sync. |
| **A dial gets `404 not_found` with `details.resource: trunk`** for a trunk you have | Unless GosSIP refused that trunk in the last push: `dirty = true`, then sync. If the trunk's `PUT` succeeded, send the dial again, once. |
| **You change a trunk or DID** | Change your table, then call `edit()`. |
| **Every 5 minutes** | Sync. This only covers what all of the above missed. |

```
last_pushed_boot_id = none
dirty = true                                  (at start-up: your tables may have changed)

send(request):                                "done", "refused" or "later"
    no response, 429, 5xx, or 422 invalid_trunk_host with details.problem unresolvable: "later"
    401: report it: "later"                   (your token is wrong; the rest would fail too)
    any other 4xx: report it: "refused"       (a DELETE answered 404 is "done")
    2xx: "done"

edit(item):                                   (one trunk or DID, after you changed your table)
    PUT the item as your table has it now, or DELETE it if your table no longer has it
    if "later": dirty = true, and sync with back-off

sync():                                       (one at a time; see "One sync at a time" below)
    h = GET /v1/health                        (with your token: you also get your trunk states)
    if h failed: try again with back-off (1 s doubling to 1 min)
    if h.consumer is there and is not you: report it and stop     (you hold another consumer's token)
    if h.boot_id == last_pushed_boot_id and not dirty: done
    last_pushed_boot_id = none                (so a push that does not finish is not taken for one)
    dirty = false                             (an edit that fails from here on sets it again)
    for each item of GET /v1/dids that your table does not have:    DELETE /v1/dids/{number}
    for each trunk of yours:                                        PUT /v1/trunks/{id}
    for each DID of yours:                                          PUT /v1/dids/{number}
    for each item of GET /v1/trunks that your table does not have:  DELETE /v1/trunks/{id}
    at any response whose X-Gossip-Boot-Id is not h.boot_id: stop, and sync again at once
    if any of these was "later":  sync again with back-off
    else:                         last_pushed_boot_id = h.boot_id     (also when some were refused)
```

* **One sync at a time.** A trigger that arrives while a sync runs is remembered, and the sync runs
  once more after it. While a sync waits to try again, `edge-started` ends the wait; the other
  triggers change nothing, or every dial would start a push while GosSIP is in trouble. The
  responses of the sync's own requests are not triggers.
* **Check whose token you hold** before you change anything: with the token of another consumer a sync
  would delete its trunks and DIDs and push yours in their place. An older GosSIP sends no `consumer`.
* **`edge-started` is a hint.** Do not push because of its `boot_id`; push because
  `GET /v1/health` shows a boot id you have not pushed to. Then an event that is late, repeated
  or from a process that has died since does no harm. The event has no `call_id` and no
  `sequence`: route it before the code that looks up a call (section 9).
* You get one per GosSIP start, at your configured callback URL, once the control API accepts
  requests. If your endpoint is down it is retried for up to 10 minutes. If you are down for
  longer you miss it, and lose nothing: you push everything when you start.
* **After a crash** the `hangup` callbacks of the calls it cut (`edge_restart`, section 9) come at
  about the same time, before or after `edge-started`. Neither needs the other.
* **If GosSIP restarts again while you push**, part of the push went to a process that is gone.
  The responses of the new one carry its boot id: compare every response with `h.boot_id`, as
  above. The new process also sends its own event, so a trigger during a sync must not be
  dropped.
* **Without `dirty` a failed edit is lost.** GosSIP did not restart, so the boot id says that all is
  well, and no later sync would send the change.
* **Read before you send.** An edit can overtake a sync, and the sync's older copy would undo it.
  Read each trunk or DID from your table right before its request, and again after it: if it has
  changed, send it again. A lock shared by `edit` and `sync` does the same if all your replicas
  use it.
* **With several replicas** the event reaches one of them. That one can push for all; keep
  `last_pushed_boot_id` and `dirty` where all of them see them, or in each (then each pushes when
  it notices, and only the replica whose edit failed knows about it, so it must retry it).
  Pushing twice is harmless: the same body again changes nothing.
* **Refusals are not retried, with one exception.** A request answered 400, 403, 404, 409 or 422
  needs a change on your side. Report it and go on with the other trunks and DIDs, so one bad
  trunk does not keep the rest out. The exception is `422 invalid_trunk_host` with
  `details.problem: unresolvable`: the DNS lookup failed, which is usually temporary, for example
  when GosSIP and its host have just started. Retry it with back-off. Report it too if it goes on:
  a misspelt host looks the same.
  Its DIDs get `404 not_found` (`details.resource: trunk`) until it is in; the retry of the whole
  push brings them.
* **Deletes.** After a GosSIP restart the tables are empty. But a trunk or DID that you removed while
  you could not reach GosSIP is still there, and a `PUT` never removes it. So a sync also deletes
  what your tables do not have: DIDs before the trunks they use (a trunk with DIDs answers
  `409 conflict`, `details.did_count`), and before new DIDs, which may need the room. Read every
  page of the lists (`next_cursor`). If reading your own tables fails, stop: an empty result is
  not an empty table. Leave the deletes out if another system pushes with the same consumer.

Rules for the push:

* Trunks first, then DIDs (a DID must point at one of your existing trunks).
* `PUT` is a full replace; send every field each time. The password is write-only.
* While `h.status == "draining"`, do not start new calls; expect an `edge-started` soon.
* Between a restart and your push, dials get `404 not_found` (trunk), and inbound INVITEs from
  your trunks are **silently dropped** (their source addresses are unknown until the trunk is
  pushed again, so GosSIP does not answer them at all; the carrier retransmits, then gives up or
  fails over). Once the trunk is back but before its DIDs, such calls get 404 at SIP level. Push
  as soon as you are told.
* **A GosSIP version without `edge-started`** (before ADR 0044) never sends it. The other triggers
  still work, but until it is upgraded keep the check at every 5 s instead of 5 minutes.

Trunk example (`api/fixtures/trunk-put-request.json`):

```json
{
  "host": "sip.trunk-provider.example", "port": 5060, "transport": "udp",
  "auth": {"mode": "digest", "username": "agency_7731", "password": "…", "realm": "sip.trunk-provider.example"},
  "register": {"enabled": true, "expires_s": 3600, "contact_user": "918045671234"},
  "number_format": "e164_digits", "country_code": "91", "caller_id_header": "p_asserted_identity",
  "allowed_prefixes": ["+91"], "allowed_caller_ids": ["+918045"],
  "inbound_source_cidrs": ["203.0.113.10/32", "203.0.113.11/32"],
  "max_channels": 60, "cps": 5, "codecs": ["pcma", "pcmu"],
  "options": {"enabled": true, "interval_s": 30}
}
```

* `host` must resolve only to public addresses (`422 invalid_trunk_host` otherwise;
  `details.problem` says why, and only `unresolvable` is worth retrying unchanged). It is
  resolved once at PUT; PUT again to re-resolve.
* `auth.mode`: `ip` (the trunk trusts the edge's address) or `digest`.
* `auth.username` and `register.contact_user` may use only `A-Z a-z 0-9 _ . + -` (`400
  invalid_request`, problem `pattern`, otherwise): both are written into SIP URIs (From, To,
  Contact) and the username into the digest header, unescaped. An account name with `@` or
  spaces cannot be used.
* `number_format`: `e164_plus`, `e164_digits`, `national_0` or `national`. A dial whose `to`
  or `from` would not read back as the same number in this format is refused (`400
  invalid_request`, problem `number_not_dialable_on_trunk`).
* `caller_id_header`: `from`, `p_asserted_identity` or `p_preferred_identity`. Which one works
  is per trunk; the phase-0 spike records it.
* `allowed_prefixes` is a destination allowlist (toll-fraud guard). Set it. The operator may
  also set an edge-wide allowlist (`GOSSIP_ALLOWED_DESTINATION_PREFIXES`, for example `+91`); a
  number must match both, else `403 destination_not_allowed` (its `details.allowed_prefixes` is
  the effective list).
* `allowed_caller_ids` (optional) lists the caller ids (E.164 prefixes) this trunk may send in
  `from`, for example the numbers the carrier assigned to your account. A dial with any other
  `from` gets `400 invalid_request` with `details.field: from` and
  `details.problem: caller_id_not_allowed`, and nothing is sent. Empty or absent allows any.
* Re-pushing a trunk with exactly the same body (and the same DNS answers) changes nothing:
  its state, OPTIONS schedule and registration are kept. Any change, or a host that now
  resolves differently, replaces it (state back to `unknown`, registration restarted when
  `register` is enabled).
* The operator must also open the trunk's IPs in the AWS security group.

## 6. Inbound calls

1. Claim your numbers: `PUT /v1/dids/+918047112233` with `{"trunk_id":"airtel-pri-1",
   "offer_url":"…","fallback_clip_id":"busy-hi-en"}`. Claim only numbers your product owns:
   the edge makes sure a number has one owner at a time (first claim wins), and checks number
   ranges only when the operator has set them for you (`GOSSIP_CONSUMER_<ID>_DID_PREFIXES`,
   ADR 0039): then a number outside them gets `403 destination_not_allowed` with
   `details.reason: did_outside_consumer_prefixes` and `details.allowed_prefixes` (your
   ranges); ask the operator to add a range when you buy or port numbers outside it. A `409 did_owned_by_other_consumer` means another consumer holds the
   number; settle it with that consumer (it must delete its DID before you can claim it). You
   can hold at most your `MAX_DIDS` numbers (`400 invalid_request`, problem `limit_reached`).
   Claim numbers in E.164 as your carrier means them. When your trunk and another consumer's
   trunk accept INVITEs from the same carrier address, the called number is read with each
   trunk's `number_format`; if those readings hit DIDs of both consumers (for example
   `9812345678` read as national `+919812345678` by one trunk and as `e164_digits`
   `+9812345678` by the other), the edge gives the call to neither: the carrier gets
   `403` and the operator sees `sip_invites_total{result="ambiguous_number"}` and a log naming
   both consumers. Settle it like a 409: the consumer that does not own the number deletes
   its DID.
2. When a call arrives GosSIP sends `100 Trying` to the trunk and POSTs a signed
   `inbound-offer` to the DID's `offer_url` (else your default). The body has `call_id`, `did`,
   `from`, `to`, `trunk_id` and `offer_deadline_at`. `from` is the caller (from
   `P-Asserted-Identity`, then `P-Preferred-Identity`, then `From`), normalised to E.164 when the
   trunk's number format allows. When the caller withheld their number (the INVITE carries
   `Privacy: id`, `user` or `header`), `from` is `anonymous`, as the schema says, even if the
   carrier sent the real number in `P-Asserted-Identity`: the edge never passes a withheld
   number on (ADR 0040). Treat `anonymous`, and any `from` that is not E.164, as "no caller ID"
   and do not show or dial it.
3. Answer **within 4 s of the INVITE** (check `offer_deadline_at`) with a 2xx status (200
   recommended) and exactly one of:

   ```json
   {"action":"stream","stream_url":"wss://voice.internal.example/media/gossip?session=s-77c1",
    "stream_params":{"agent_id":"support-hi-v3"},"max_duration_s":1800,"record":true,
    "client_ref":"conv-99102","callback_urls":{"default":"https://voice.internal.example/hooks/gossip"}}
   ```

   ```json
   {"action":"reject","sip_status":486}
   ```

   `sip_status` may be 403, 404, 480, 486, 503 or 603.
4. On `stream`, GosSIP sends 180 and 200 to the trunk and, after the ACK, opens your
   `stream_url`. On `reject` it sends your status.
5. Anything else (a non-2xx status, a redirect, invalid JSON, an unknown field, `record: true`
   when your consumer has no recording bucket, a `stream_url` or `callback_urls` entry outside
   your allowed prefixes, late) counts as **no answer**: the DID's fallback clip is played and
   the call is hung up, or the trunk gets 480. GosSIP never streams by default. The offer is not
   retried after any HTTP response; only a connection failure (no response at all) is retried,
   once and at once, if time remains, with the same `X-Gossip-Event-Id` and
   `X-Gossip-Delivery-Attempt: 2`, so de-duplicate offers by `event_id`.
6. When the call ends you get exactly one `inbound-status` callback (the inbound twin of
   `hangup`), whether or not you answered the offer.
7. A caller can give up at any moment, so expect these two cases:
   * **The caller cancels while the offer is on its way.** GosSIP drops the offer request. The
     `inbound-status` (`canceled`) can then reach you before the offer, or without it: handle an
     `inbound-status` for a `call_id` you have never seen, and do not start work for an offer
     whose `inbound-status` you already have.
   * **The caller cancels at once**, within a few milliseconds of the INVITE and before GosSIP has
     taken the call. The trunk gets 487. No call exists: you get **no offer and no callback**, and
     there is nothing to clean up. The trunk's own records list such an attempt; if you compare
     them with yours, this is the difference. INVITEs GosSIP refuses itself (a limit, draining, an
     unknown number) reach you just as little.

Do no slow work before answering the offer. Accept, answer `stream`, then prepare your pipeline
while the WebSocket opens.

## 7. The media WebSocket

GosSIP is the **client**. On answer it opens your `stream_url` (3 s timeout) with a signed
upgrade (section 8) and offers sub-protocol `gossip.media.v1`. Verify the signature before you
complete the upgrade; answer 401 if it fails.

Every message is one JSON text frame. Audio is **G.711 A-law**, 8000 Hz, mono, base64.

| Frame | Direction | Content |
|---|---|---|
| `start` | GosSIP → you | First frame: `call_id`, `stream_id`, `consumer`, `direction`, `from`, `to`, `did`, `trunk_id`, `client_ref`, `media_format`, your `stream_params`, `record`. On a reconnected socket also `resumed: true` and `previous_stream_id`. |
| `media` | GosSIP → you | Exactly 160 bytes (20 ms) per frame, with `sequence` (per socket) and `timestamp` (ms of media time since the call's first `start`). |
| `media` | you → GosSIP | `{"event":"media","payload":"<base64>"}`, 1–16000 bytes; any length, any pace up to 2 s ahead. |
| `mark` | you → GosSIP | `{"event":"mark","name":"utterance-17"}` after some audio. |
| `mark` | GosSIP → you | Echo when the audio before it has been sent to the trunk (`cleared: false`), or flushed by `clear` or a socket drop (`cleared: true`). |
| `clear` | you → GosSIP | `{"event":"clear"}`: drop all queued audio now (barge-in). |
| `dtmf` | GosSIP → you | One per digit (RFC 4733): `digit`, `duration_ms`. |
| `stop` | GosSIP → you | Last frame, with `reason`; then close 1000. `remote_hangup`, `consumer_hangup`, `system_shutdown` (drain deadline only), or the call's own ending: `max_duration`, `media_timeout`, `ring_timeout`, `session_expired`, `stream_lost`, `stream_unavailable`, `transport_error`, `media_not_acceptable`, `fallback_played`, `internal_error` (the same reason as the `hangup` or `inbound-status` callback). |

Mapping onto the dialects you already have (field names differ by carrier; this is the shape):

| Your dialect | GosSIP |
|---|---|
| connected / start event with a stream id and custom parameters | `start`: `stream_id`, `call_id`, `stream_params` (flat strings) |
| media event with a nested payload, often μ-law | `media` with a flat `payload`, **always A-law**. If a pipeline expects μ-law (Twilio style), switch it to A-law (`audio/x-alaw`, 8 kHz) or convert with a 256-entry table. |
| play audio / send audio | `media` from you, base64 A-law, any length up to 2 s per frame |
| clear / clear audio (barge-in) | `clear`: same meaning; the 20 ms frame being sent finishes, pending marks come back with `cleared: true` |
| mark / checkpoint, echoed when played | `mark` with `name`; echoed with `cleared: false` when played |
| DTMF event | `dtmf` |
| stop event | `stop` with `reason` |

Rules:

* Edge → you frames are **open**: ignore unknown fields and unknown `event` values. New `stop`
  reasons may be added within v1: treat an unknown one like `system_shutdown` and take the
  outcome from the `hangup` or `inbound-status` callback.
* You → edge frames are **strict**: an unknown field makes the frame invalid; it is dropped and
  counted, and the socket stays open.
* Back-pressure: GosSIP never blocks. If you read too slowly it drops the oldest media frames
  (gaps in `sequence`); `start`, `dtmf`, mark echoes and `stop` are never dropped. If you send
  more than 2 s ahead, the oldest queued audio is dropped.
* Keep the socket healthy: GosSIP pings as soon as the socket opens and then every 5 s, and treats
  10 s without a pong as a dead socket. Keep reading your socket (your WebSocket library answers
  pings while it reads): a socket you accept but do not read does not count as reconnected.
* **Reconnect** (ADR 0027). If the socket drops mid-call (your side closes it with any code, it
  dies, or pings go unanswered), GosSIP keeps the call up and opens your `stream_url` again:
  at once, then after 0.25 s, 0.5 s, 1 s and every 2 s, for up to the operator's reconnect
  window (`GOSSIP_STREAM_RECONNECT_WINDOW`, default 10 s). Each attempt is a normal, freshly
  signed upgrade. A reconnect succeeds only when the new socket is **alive**: you answered a
  ping (GosSIP sends one at once) or sent any frame. Until then the window keeps running, and
  if that socket dies too it is redialled within the same window. Only if no socket is alive
  within the window after the drop does GosSIP hang up the trunk (`completed` / `stream_lost`),
  so a consumer that accepts upgrades but has stopped reading costs the call at most the
  window, not a ping timeout per attempt. A call reconnects at most 5 times; the next drop
  ends it. If the upgrade
  fails at answer (refused, 401, 3 s timeout) the call ends at once (`completed` /
  `stream_unavailable`, `answered: true`): the first socket is not retried.
* **Handling a resumed `start`.** The new socket's `start` has the same `call_id` and call
  fields, a new `stream_id`, `resumed: true`, `previous_stream_id` (the socket that dropped) and
  `timestamp` = the media time reached (`sequence` restarts at 1; `timestamp` continues, with a
  gap for the time without a socket). Right after it come the echoes of the marks GosSIP
  had received but not echoed when the socket dropped, in order: `cleared: true` when the drop
  flushed audio queued before the mark, `cleared: false` when no audio was left before it (you
  sent it on an empty queue, or its audio had just been played). So read `cleared` on these echoes
  too; do not assume it. Each mark is echoed at most once per call, so do not wait for
  echoes the old socket may have lost: treat the drop as a `clear`. What you do:
  * key per-call state by `call_id`, not by connection, and attach the new connection to the
    live call (the upgrade carries `X-Gossip-Call-Id`, but trust the signed `start` frame);
  * handle it idempotently: a resumed `start` for a call you still run continues it (re-send
    any prompt that was cut off); one for a call you have already finished or do not know
    should be refused (any non-101 answer) or followed by `DELETE /v1/calls/{id}`;
  * during the gap the caller hears silence and their audio and DTMF are lost;
  * the operator can turn reconnect off (window 0): then a drop ends the call at once as
    `stream_lost`.
* On hold (the trunk sends `sendonly`/`inactive`) no media frames arrive; the call stays up.
* To hang up, use `DELETE /v1/calls/{id}`. Never send `stop`.

## 8. Verifying signatures

Every callback, inbound offer and WebSocket upgrade carries:

```
X-Gossip-Consumer: agency
X-Gossip-Timestamp: 1796724930
X-Gossip-Nonce: 3f2a9c1e5b7d40a8b6c4e2f0a1b3c5d7
X-Gossip-Signature: v1=<hex>[,v1=<hex>]
```

Steps (full text in [`api/signing.md`](../api/signing.md) §5):

1. All four headers present; `X-Gossip-Consumer` is your id.
2. Timestamp is 1–12 digits and within ±300 s of now.
3. Hash the **raw body bytes** (empty for the upgrade) with SHA-256, lower-case hex.
4. Build the canonical string: `v1`, METHOD, URL, timestamp, nonce, consumer, body hash, joined by
   `\n`, no trailing newline. The URL is **exactly the string you gave GosSIP** (configured
   callback URL, `callback_urls` entry, `offer_url`, or `stream_url`), including scheme, port and
   query, not what your framework reconstructs behind a proxy.
5. Compute `HMAC-SHA256(secret, canonical)` for each of your secrets and compare with every `v1=`
   entry in constant time. No match → 401.
6. Only then check the nonce against a replay cache keyed by (consumer, nonce), kept ≥ 600 s.
   Seen → 401. Otherwise store it. Every replica that verifies for the same consumer must use
   the **same** cache (for example Redis); a cache per replica lets a captured request,
   including a media WebSocket upgrade, be replayed to another replica (`api/signing.md` §5).
7. De-duplicate events by `event_id` (retries have a new nonce but the same `event_id`).

Node.js sketch:

```js
import crypto from "node:crypto";

const SKEW_S = 300;

export function verifyGossip({ method, signedUrl, headers, rawBody, consumerId, secrets, nonceCache }) {
  const consumer = headers["x-gossip-consumer"];
  const ts = headers["x-gossip-timestamp"];
  const nonce = headers["x-gossip-nonce"];
  const sigHeader = headers["x-gossip-signature"];
  if (!consumer || !ts || !nonce || !sigHeader) return fail("missing_header");
  if (consumer !== consumerId) return fail("consumer_mismatch");
  if (!/^[0-9]{1,12}$/.test(ts)) return fail("bad_timestamp");
  if (Math.abs(Math.floor(Date.now() / 1000) - Number(ts)) > SKEW_S) return fail("timestamp_out_of_window");

  const entries = sigHeader.split(",").map((s) => s.trim());
  if (entries.length > 5) return fail("too_many_signatures");
  const sigs = entries.filter((s) => s.startsWith("v1=")).map((s) => Buffer.from(s.slice(3), "utf8"));
  if (sigs.length === 0) return fail("no_v1_signature");

  const bodyHash = crypto.createHash("sha256").update(rawBody ?? Buffer.alloc(0)).digest("hex");
  const canonical = ["v1", method.toUpperCase(), signedUrl, ts, nonce, consumer, bodyHash].join("\n");

  const ok = secrets.some((secret) => {
    const want = Buffer.from(crypto.createHmac("sha256", Buffer.from(secret, "utf8")).update(canonical).digest("hex"), "utf8");
    return sigs.some((got) => got.length === want.length && crypto.timingSafeEqual(got, want));
  });
  if (!ok) return fail("signature_mismatch");

  if (!nonceCache.addIfAbsent(`${consumer}:${nonce}`, 600)) return fail("nonce_replayed");
  return { ok: true };
}
const fail = (reason) => ({ ok: false, reason });
```

* For callbacks, read the raw body (for example Fastify `addContentTypeParser` with
  `parseAs: "buffer"`) before JSON parsing.
* For the WebSocket, verify in the HTTP upgrade handler with `method = "GET"`, the full
  `stream_url` you issued, and an empty body; reject with 401 before upgrading.
* Test it against every vector in `api/fixtures/signing-vectors.json` (positive, rotation and
  negative). Each negative vector names the `expect_reason` above.

Answer callbacks quickly with 2xx (GosSIP waits up to 5 s per attempt). 408, 429, 5xx, time-outs
and connection errors are retried with back-off for up to 10 minutes, keeping per-call order;
any other 4xx (401 included) drops the event and GosSIP counts it.

**Answer 2xx to event names you do not know**, once the signature is valid, and ignore them. New
events may be added within v1 (`edge-started` was), and a 4xx or 5xx for each would show up as
failed callbacks on the operator's side.

## 9. Callbacks and outcomes

All callbacks about a call share an envelope: `event`, `event_id`, `sequence` (per call, from 1),
`call_id`, `consumer`, `direction`, `occurred_at`, `client_ref`. GosSIP numbers a call's events
without gaps and delivers them in order, but you can still **see a gap**: an event that was
dropped (your endpoint answered a non-retried 4xx, stayed down past the 10-minute retry window,
or GosSIP's queue for you was full) is not sent again, and the next event follows with its own
number. Do not wait for a missing number; order by `sequence` and treat a gap as "an event was
lost" (reconcile with `GET /v1/calls/{id}`). Fields may be added within v1: ignore unknown
fields.

| Event | When |
|---|---|
| `ringing` | Once, on the first 180 or 183. Early media is dropped; 183 is reported as ringing. |
| `answer` | The trunk's 200 OK was ACKed. The WebSocket opens at the same moment, so `answer` and the `start` frame may arrive in either order. |
| `hangup` | Exactly once per outbound call that got `201`. |
| `recording` | Exactly once per `hangup` / `inbound-status` with `recording_pending: true`: `recording.status` is `uploaded` (the file is in your bucket) or `failed` (given up, with `failure_reason`; no `sha256`, `size_bytes`, `duration_ms` or `ended_at`). Can come long after `hangup` (days for a failed one). |
| `inbound-offer` | Request-response, see section 6. |
| `inbound-status` | Exactly once per offered inbound call. An attempt the caller cancels before GosSIP has taken the call, and one GosSIP refuses, is never offered (section 6). |
| `edge-started` | Once per start of the GosSIP process: push your trunks and DIDs (section 5). Not about a call: it has only `event`, `event_id`, `consumer`, `occurred_at` and `boot_id`, no `X-Gossip-Call-Id` header, and no order relative to any call's events. |

`hangup` and `inbound-status` carry `status`, `reason`, `sip_status`, `q850`, `ended_by`,
`answered`, timings, `ring_ms`, `talk_ms`, `duration_s`. Summary of
[`api/failure-mapping.md`](../api/failure-mapping.md):

| status | Typical reasons | Meaning |
|---|---|---|
| `completed` | `null`, `max_duration`, `media_timeout`, `session_expired`, `stream_lost`, `stream_unavailable`, `system_shutdown`, `transport_error`, `fallback_played`, `edge_restart` | The call was answered and has ended. `ended_by` says who: `remote` (far end BYE), `local` (your DELETE), `system` (GosSIP). |
| `busy` | `null` | 486, 600 or Q.850 17. |
| `no_answer` | `null`, `ring_timeout`, `offer_timeout` | 480, 408, Q.850 18/19/20, or your `ring_timeout_s`. |
| `canceled` | `null`, `declined`, `system_shutdown` | Your DELETE before answer; 603 / Q.850 21 (`declined`); caller hung up while offered. |
| `failed` | `invalid_number`, `carrier_congestion`, `media_not_acceptable`, `refused`, `auth_rejected`, `rate_limited`, `not_sent`, `transport_error`, `internal_error` | The call never connected. |

`edge_restart` means the GosSIP process died (crash, out of memory, host failure) while the
call was answered: at its next start it ended the trunk leg with BYE and sent you this `hangup`
(or `inbound-status`) from its crash-recovery journal. `ended_at` is the restart time, so
`talk_ms` and `duration_s` include the time GosSIP was down: treat them as an upper bound. The
media socket got no `stop` frame. A `recording` callback follows when `recording_pending` is
`true`. Calls still ringing at the crash, or answered a moment before it, get no callback.
A per-call callback URL that your allowed URL prefixes (set by the operator) no longer accept
at the restart is not used: that callback goes to your configured callback URL instead. The
same holds for a `recording` callback sent after a restart from a recording that was waiting
in the edge's spool.

Precedence: an end caused by you or GosSIP wins; a far-end BYE after answer is always
`completed`; then an informative Q.850 cause wins over the SIP code (Indian carriers often send
503 with cause 17 for a busy subscriber).

## 10. Errors

Every error is `{"error":{"code","message","sip_status","retry_after_s","details"}}`. Each code
always has the same HTTP status.

| code | HTTP | What to do |
|---|---|---|
| `invalid_request` | 400 | Fix the request (`details.field`, `details.problem`). Do not retry. `problem` is a short code (for a schema violation the rule that failed: `pattern`, `format`, `required`, ...) and `message` is `<field>: <problem>`; the edge never echoes the value you sent, so match on `field` and `problem`, not on the text. |
| `unauthorized` | 401 | Wrong or missing token. Check configuration. |
| `destination_not_allowed` | 403 | `to` is outside the trunk's `allowed_prefixes` or the operator's edge-wide allowlist. Do not retry. |
| `not_found` | 404 | Unknown id, another consumer's resource, or (DELETE) the call already ended. After a restart: push trunks and DIDs again (section 5). |
| `conflict` | 409 | One `details` key says why: `did_count` (trunk still used by DIDs), `recording_status` (GET recording: not uploaded yet, with `retry_after_s`, or failed), `state: ending` / `ended` or `reason: no_recording_bucket` (POST recording). |
| `idempotency_conflict` | 409 | `details.reason`: `body_mismatch`, `in_progress` or `boot_id_mismatch`. See section 4. |
| `did_owned_by_other_consumer` | 409 | Another consumer holds the number. Do not retry; settle ownership with that consumer. |
| `invalid_trunk_host` | 422 | `details.problem: unresolvable`: the DNS lookup failed, usually for a short time; retry with back-off (section 5). Any other `problem`: the host is not valid or resolves to an address that is not public (`private_address`, `loopback_address`, …). Fix the host. |
| `url_not_allowed` | 422 | A URL is outside your allowed prefixes, or its path is not canonical (section 1). Fix the URL or ask the operator. |
| `quota_exceeded` | 429 | Your channels or CPS are used up (`details.limit`). Retry after `retry_after_s`. |
| `rate_limited` | 429 | The trunk said 429 or 503 with Retry-After. Dial again after `retry_after_s` with a **new** key; the old one replays this answer. With `details.reason: auth_failures` (any path): your address sent too many wrong tokens (more than 20 in a row, then one every 3 s), and this request's token was wrong too. A valid token is always accepted, so this never happens to a correct client. Fix the client that fails, then retry after `retry_after_s`. |
| `internal_error` | 500 | Bug: report it. On a dial with `details.reason: invite_maybe_sent` the callee may have been called: do not dial again; the edge ends the call and `GET /v1/calls/{call_id}` shows how. With `invite_not_sent` nobody was called, and one retry with the same key is fine. Without a reason it is unknown, as every `500` of a GosSIP version before ADR 0046: do not dial again (section 4). |
| `not_implemented` | 501 | Handoff is reserved, not built yet. |
| `auth_rejected` | 502 | Trunk credentials are wrong. Fix the trunk, do not retry the number until then; the dial after that needs a new key. |
| `refused` | 502 | The trunk refused before any 1xx; read `details.call_status` (`busy`, `failed`/`invalid_number`, …) as you would a `hangup`. If you decide to call again later, use a new key. |
| `trunk_down` | 503 | Three OPTIONS probes failed. Use another trunk or wait `retry_after_s`. |
| `capacity_exceeded` | 503 | Trunk or global limit, or the edge is out of RTP ports or file descriptors (`details.limit`: `trunk_channels`, `trunk_cps`, `global_channels`, `rtp_ports`, `system_resources`). Retry after `retry_after_s`. |
| `draining` | 503 | GosSIP is about to restart. Retry after `retry_after_s`; push when `edge-started` arrives (section 5). |
| `not_sent` | 504 | The trunk did not answer. Safe to treat as "not dialled"; a later retry needs a new key. |

## 11. Fixtures to pin in your tests

Copy these from [`api/fixtures/`](../api/fixtures/) (use `index.json` to find each one's schema)
and run them through your adapter:

* **Signing:** `signing-vectors.json`: your verifier must accept every positive vector and
  reject every negative one with the stated reason.
* **Callbacks:** `callback-ringing.json`, `callback-answer.json`, every `callback-hangup-*.json`,
  `callback-recording.json`, `callback-recording-failed.json`, every `callback-inbound-status-*.json`, `callback-inbound-offer.json`,
  `callback-edge-started.json`. Map each of a call to your internal call state and check the result.
* **Offer answers:** `inbound-offer-response-stream.json`, `inbound-offer-response-reject.json`:
  what your offer handler must produce (validate yours against
  `schemas/inbound-offer-response.json`).
* **Frames:** `ws-start.json`, `ws-start-inbound.json`, `ws-start-resumed.json`, `ws-media-from-edge.json`, `ws-dtmf.json`,
  `ws-mark-from-edge.json`, `ws-mark-from-edge-cleared.json`, `ws-stop.json`, `ws-stop-session-expired.json` (parse), and
  `ws-media-from-consumer.json`, `ws-mark-from-consumer.json`, `ws-clear.json` (what you send).
* **Control API:** `call-create-request.json`, `call-create-response.json`, `trunk-put-request.json`,
  `did-put-request.json`, `health-response-*.json`, and every `error-*.json`.
* **Failure mapping:** `failure-mapping.json` if you want to check your own status handling
  against the same table GosSIP uses.

Remember the compatibility rule when pinning: GosSIP may add fields to anything it sends within
v1, so do not compare edge-to-consumer payloads strictly.

## 12. What not to rely on

* **Field order or extra fields** in callbacks and frames: ignore unknown fields.
* **Nonces for de-duplication:** use `event_id`.
* **`X-Gossip-Event`, `X-Gossip-Event-Id`, `X-Gossip-Call-Id` headers:** they are not signed; read
  the signed body (or the `start` frame) instead.
* **`traceparent` and `X-Gossip-Trace-Id`:** they are for correlation only, are not signed, and
  are absent while the operator has trace export off (section 13).
* **State across a restart:** trunks, DIDs, live calls, call records and idempotency keys are lost
  when the boot id changes. Only recordings in the spool, and the final callbacks of calls a
  crash cut (`edge_restart`), survive.
* **A `hangup` for every call:** calls refused before any 1xx get none (you got the error
  synchronously). After a crash, answered calls get theirs (`edge_restart`) when GosSIP starts
  again, which may be minutes later or, if the host is lost with its disk, never; calls that
  were still ringing get none. Time calls out on your side.
* **Early media or AMD:** early audio is dropped; 200 OK is trusted as answer, even if it is
  voicemail or an announcement.
* **One socket per call:** after a drop GosSIP reconnects with a resumed `start`; closing the
  socket never hangs up.
* **DTMF towards the trunk, in-band DTMF detection, SIP INFO:** not supported.
* **Codecs other than A-law on the socket:** never sent.
* **Exact timing of `answer` versus `start`:** either can come first.
* **Handoff:** the endpoint exists but returns 501.
* **One instance forever:** do not cache "GosSIP has my trunk" beyond one boot id, and do not
  assume call ids encode anything.

## 13. Tracing: `traceparent` and `X-Gossip-Trace-Id`

When the operator turns on trace export (`OTEL_ENABLED=true`, see
[`operations.md`](operations.md)), GosSIP speaks [W3C Trace Context](https://www.w3.org/TR/trace-context/)
on every HTTP exchange with you, so a call shows up in your tracing back end as part of your
own trace. It is optional on both sides: nothing changes if you ignore it.

**Send `traceparent` on control API requests.** Put the `traceparent` (and `tracestate`, if you
have one) of the span that makes the request on every control call; any OpenTelemetry HTTP
client instrumentation does this. When your bearer token is valid, GosSIP continues that trace: the request's span, and for
`POST /v1/calls` the whole call (SIP set-up, your callbacks, the media socket, the recording
upload), become children of your span, even though the call outlives your request. Without a
`traceparent` every request starts a new trace. A request that does not authenticate (401, or
429 `auth_failures`) also starts a new trace: your `traceparent` is only linked to it, and
`X-Gossip-Trace-Id` names GosSIP's trace (ADR 0041). GosSIP's sampler follows yours: a
`traceparent` whose sampled flag is `00` is not recorded at the edge either, unless the
operator chose to sample independently (ADR 0035).

**Read `X-Gossip-Trace-Id` from responses.** While tracing is on, every response carries
`X-Gossip-Trace-Id`, the request's trace id (32 lower-case hex digits, yours when you sent a
`traceparent` and your token is valid), next to `X-Request-Id`. Log it with the `call_id`, and quote both when you
report a problem: the operator opens the trace first. Do not require the header; it is absent
when tracing is off.

**Accept `traceparent` on what GosSIP sends you.** Callbacks, inbound offers and the media
WebSocket upgrade carry the `traceparent` (and `tracestate`) of GosSIP's span for that attempt.
Continue it in your handler (an OpenTelemetry HTTP server instrumentation does) so your
handling joins the call's trace. Each retry of a callback is its own span with its own
`traceparent` in the same trace; a callback re-sent after a GosSIP restart still joins the
call's trace. An inbound call starts a new trace at GosSIP (SIP carries none): continue the
offer's `traceparent`, and the call's later callbacks share its trace id.

**Never trust it.** `traceparent` is outside the request signature (`api/signing.md`): use it
to correlate, never to authenticate, authorise or de-duplicate (use `event_id`), and never
reject a request because it lacks one or carries an invalid one. GosSIP ignores an invalid
`traceparent` from you and starts a new trace. Do not put secrets or personal data in
`tracestate`: it is copied into GosSIP's outgoing requests. GosSIP itself never puts phone
numbers, URLs or tokens in span attributes.
