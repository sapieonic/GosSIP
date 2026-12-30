# Failure mapping, version 1

How the edge turns what happened on the SIP leg into the `status`, `reason`, `ended_by` and
`answered` fields of the `hangup` / `inbound-status` callbacks and `GET /v1/calls/{id}`, and into
typed errors for `POST /v1/calls`.

The machine-readable version is [`fixtures/failure-mapping.json`](fixtures/failure-mapping.json):
the maps (`q850_map`, `sip_map`, `sip_class_default`, `error_http_status`) and 129 test rows
(`call_outcomes`, `pre_1xx_errors`). The Go tests in `internal/session` (classifier) and
`test/e2e` run those rows as tables. If this text and the JSON disagree, fix whichever is wrong
and add a row.

## 1. Fields

| Field | Values | Meaning |
|---|---|---|
| `status` | `completed`, `busy`, `no_answer`, `canceled`, `failed` | Final outcome. Set once, when the call ends. |
| `reason` | see `common.json#/$defs/CallReason`, or `null` | Detail. `null` = nothing more to say (normal hang-up, plain busy). |
| `ended_by` | `remote`, `local`, `system` | `remote`: the trunk/far end. `local`: the owning consumer (DELETE, reject). `system`: the edge (timers, drain, failures, socket loss). |
| `answered` | bool | `true` when a 200 OK was ACKed **and** the call was not already being cancelled or abandoned by the edge. |
| `sip_status` | int or `null` | Final non-2xx status of the INVITE (received for outbound, sent by the edge for inbound). `null` when answered or when no final response exists. |
| `q850` | int or `null` | Q.850 cause from a `Reason: Q.850;cause=N` header **received from the trunk** on the final response, CANCEL or BYE that ended the call. Never the cause the edge sent. |

## 2. Decision procedure for a call that has started

Apply the rules in order; the first that matches wins.

### Rule 1. The edge or the consumer ended it

These win over any SIP code or Q.850 cause that arrives as a consequence (for example the 487
that answers our CANCEL).

| Situation | status | reason | ended_by | answered | Reason header the edge sends |
|---|---|---|---|---|---|
| Consumer `DELETE` before answer (we CANCEL, trunk sends 487) | `canceled` | `null` | `local` | false | CANCEL: `Q.850;cause=16;text="consumer_hangup"` |
| Consumer `DELETE` before answer, and a 200 OK crosses our CANCEL (we ACK, then BYE, no socket opened) | `canceled` | `null` | `local` | false | BYE: `Q.850;cause=16;text="consumer_hangup"` |
| Our ring timeout fires (`ring_timeout_s`, counted from the INVITE; we CANCEL) | `no_answer` | `ring_timeout` | `system` | false | CANCEL: `Q.850;cause=19;text="ring_timeout"` |
| Ring timeout, and a 200 OK crosses our CANCEL (ACK, then BYE) | `no_answer` | `ring_timeout` | `system` | false | BYE: `Q.850;cause=19;text="ring_timeout"` |
| Ring timeout, CANCEL sent, no final response within 32 s | `no_answer` | `ring_timeout` | `system` | false | — |
| Consumer `DELETE` after answer (we BYE) | `completed` | `null` | `local` | true | BYE: `Q.850;cause=16;text="consumer_hangup"` |
| `max_duration_s` reached (we BYE) | `completed` | `max_duration` | `system` | true | BYE: `Q.850;cause=16;text="max_duration"` |
| No RTP for 30 s after answer (we BYE). The timer is suspended while the trunk has the call on hold (`a=sendonly` or `a=inactive` towards us); `max_duration` still applies on hold. | `completed` | `media_timeout` | `system` | true | BYE: `Q.850;cause=16;text="media_timeout"` |
| RFC 4028 session expired without a refresh from the trunk (we BYE) | `completed` | `session_expired` | `system` | true | BYE: `Q.850;cause=16;text="session_expired"` |
| Media WebSocket closed by the consumer (any close code) or failed mid-call, and the edge could not reconnect within the reconnect window (`GOSSIP_STREAM_RECONNECT_WINDOW`, default 10 s; at once when reconnect is disabled or the call already reconnected 5 times) (we BYE) | `completed` | `stream_lost` | `system` | true | BYE: `Q.850;cause=16;text="stream_lost"` |
| Media WebSocket could not be opened at answer: connect error, upgrade refused, 401, 3 s timeout (we BYE at once; talk time about 0) | `completed` | `stream_unavailable` | `system` | true | BYE: `Q.850;cause=16;text="stream_unavailable"` |
| Drain deadline reached, call answered (we BYE) | `completed` | `system_shutdown` | `system` | true | BYE: `Q.850;cause=41;text="system_shutdown"` |
| Drain deadline reached, call not answered (we CANCEL) | `canceled` | `system_shutdown` | `system` | false | CANCEL: `Q.850;cause=41;text="system_shutdown"` |
| The edge process died (crash, SIGKILL, OOM, host failure) with the call answered; at its next start it ended the trunk leg from its crash-recovery journal (we BYE; ADR 0030) | `completed` | `edge_restart` | `system` | true | BYE: `Q.850;cause=41;text="edge_restart"` |
| Transport to the trunk failed (TCP reset, ICMP unreachable, send error) before answer | `failed` | `transport_error` | `system` | false | — |
| Same, after answer (we try BYE once) | `completed` | `transport_error` | `system` | true | BYE: `Q.850;cause=41;text="transport_error"` |
| Bug or unexpected failure in the edge, before / after answer | `failed` / `completed` | `internal_error` | `system` | false / true | CANCEL or BYE: `Q.850;cause=41;text="internal_error"` |
| The trunk answered 200 OK without an SDP answer the edge can use (none, malformed, or no G.711): we ACK, then BYE at once | `failed` | `media_not_acceptable` | `system` | false | BYE: `Q.850;cause=88;text="media_not_acceptable"` |

Notes:

* Ring timeout ends as `no_answer`, **not** `canceled`: the consumer did not cancel, the callee
  did not pick up.
* When a 200 OK crosses our CANCEL we must ACK it and then BYE (RFC 3261 §9.1). The call was
  never connected to the consumer, so `answered` stays `false` and no `answer` callback is sent.
* A 200 OK with an unusable SDP answer is the edge's decision, not a final response from the
  trunk: `sip_status` and `q850` are `null`, `answered` is `false` (no media and no `answer`
  callback; the trunk saw the call answered and then our BYE), and it is not counted in
  `sip_final_responses_total`; it is counted in `sip_codec_rejections_total`. Before any 1xx it
  still counts as the first 1xx (`POST /v1/calls` returns 201), and the call ends at once.
  Fixture context `answer_unusable`.
* `edge_restart` comes from the edge's next start, not from the process that held the call:
  `ended_at` is the restart time, so `talk_ms` and `duration_s` (from `answered_at` to the
  restart) are **approximate upper bounds** that include the time the edge was down. The
  media socket saw no `stop` frame (the process died). Only answered calls are journaled: a
  call that was still ringing, or whose 200 OK came less than a moment before the crash (the
  journal write is asynchronous), gets no callback, as before. `recording_pending` is `true`
  when the spool holds the call's recording; its `recording` callback follows with a higher
  `sequence`. Fixture context `edge_restart`.
* "Consumer hung up" always means `DELETE /v1/calls/{id}`. Closing the media socket (any close
  code, 1000 included) is treated as a dropped stream: the edge keeps the call up and redials
  `stream_url` (ADR 0027). Only when no new socket opens within the window does the call end
  as `stream_lost` (`ended_by: system`). A deliberate hang-up must use DELETE.
* A drop that is followed by a successful reconnect does not end the call and changes nothing
  in its outcome. Hang-ups during a reconnect (DELETE, the trunk's BYE, max_duration, the
  no-RTP timer, drain) end the call as they would otherwise.

### Rule 2. The far end hung up after answer

| Situation | status | reason | ended_by | answered |
|---|---|---|---|---|
| BYE from the trunk, any or no Q.850 cause | `completed` | `null` | `remote` | true |

The Q.850 cause on the BYE is reported in `q850` but never changes the status. (§4 row
"200 then BYE / 16".)

### Rule 3. A final non-2xx response to our INVITE, not provoked by us

`ended_by` is `remote` and `answered` is `false` for every row. `sip_status` is the response
code; `q850` is its Reason cause if any. Evaluate in this order:

1. **401 / 407** (after the edge has answered the first challenge with digest credentials, or
   when the trunk is IP-auth and has no credentials) → `failed` / `auth_rejected`. The Q.850
   cause is ignored. A first challenge is not a final response: the edge retries once with
   credentials in a new transaction (same Call-ID, CSeq + 1).
2. **Q.850 cause, if it is informative** (table A) → that row. Q.850 wins over the SIP code
   because Indian carriers often put the real reason in the cause (for example 503 with cause 17
   is a busy subscriber, 480 with cause 34 is congestion).
3. **SIP code** (table B) → that row.
4. **Class default** (table C).

Generic causes **16** (normal clearing), **31** (normal, unspecified), **127** (interworking)
and any cause not in table A are ignored; the SIP code decides.

**Table A. Informative Q.850 causes**

| Q.850 cause | status | reason |
|---|---|---|
| 17 user busy | `busy` | `null` |
| 18 no user responding, 19 no answer, 20 subscriber absent | `no_answer` | `null` |
| 21 call rejected | `canceled` | `declined` |
| 1 unallocated number, 2 no route to transit network, 3 no route to destination, 22 number changed, 28 invalid number format | `failed` | `invalid_number` |
| 34 no circuit available, 38 network out of order, 41 temporary failure, 42 switching equipment congestion, 44 requested circuit not available, 47 resource unavailable | `failed` | `carrier_congestion` |
| 58 bearer capability not available, 65 bearer capability not implemented, 88 incompatible destination | `failed` | `media_not_acceptable` |

**Table B. SIP codes**

| SIP status | status | reason |
|---|---|---|
| 486 Busy Here, 600 Busy Everywhere | `busy` | `null` |
| 480 Temporarily Unavailable, 408 Request Timeout | `no_answer` | `null` |
| 487 Request Terminated (we did not CANCEL: the far end or a proxy cancelled) | `canceled` | `null` |
| 603 Decline | `canceled` | `declined` |
| 404, 410, 484, 485, 604 | `failed` | `invalid_number` |
| 488, 415, 606 | `failed` | `media_not_acceptable` |
| 429 Too Many Requests | `failed` | `rate_limited` |

**Table C. Class defaults** (any code not in table B)

| Class | status | reason |
|---|---|---|
| 3xx (redirects are never followed: no SIP-to-SIP routing) | `failed` | `refused` |
| other 4xx (403, 400, 405, 420, 482, 491, …) | `failed` | `refused` |
| 5xx (500, 502, 503 with or without Retry-After, 504, 580, …) | `failed` | `carrier_congestion` |
| other 6xx (607, 608, …) | `failed` | `refused` |

A 488 for an INVITE whose SDP offered only PCMA/PCMU means the trunk accepts no G.711; the edge
also increments `sip_codec_rejections_total{consumer,direction}`.

## 3. Inbound calls

`ended_by`, `status` and `reason` for calls that arrived on a DID and were offered to a consumer.
INVITEs that match no trunk source, no DID, or a DID on another trunk get 403 or 404 (or are
silently dropped for unknown source IPs) and **never** produce a call or a callback. During drain
new INVITEs get 503 with Retry-After and no callback. So do INVITEs refused by a channel limit,
or because the edge has no free RTP port pair or is out of file descriptors (503, `Retry-After: 1`,
counted in `sip_invites_total{result="capacity_exceeded"}` and `sip_limit_refusals_total{limit}`).

| Situation | status | reason | ended_by | answered | sip_status |
|---|---|---|---|---|---|
| Streamed, then trunk BYE | `completed` | `null` | `remote` | true | `null` |
| Streamed, then consumer `DELETE` | `completed` | `null` | `local` | true | `null` |
| Consumer answered `{"action":"reject","sip_status":N}` | `canceled` | `declined` | `local` | false | N (default 603) |
| No valid answer by the deadline (timeout, non-2xx, bad JSON, schema failure), no fallback clip | `no_answer` | `offer_timeout` | `system` | false | 480 |
| Same, with a fallback clip: answer, play the clip, BYE | `completed` | `fallback_played` | `system` | true | `null` |
| Caller hung up while the clip played | `completed` | `fallback_played` | `remote` | true | `null` |
| Consumer `DELETE` while the clip played (edge sends BYE) | `completed` | `fallback_played` | `local` | true | `null` |
| Caller sent CANCEL while the offer was pending (edge answers 487) | `canceled` | `null` | `remote` | false | 487 |
| Caller's offer had no G.711, or was malformed (edge answers 488, or 400) | `failed` | `media_not_acceptable` | `system` | false | 488 (400) |
| INVITE without SDP: the caller's ACK carried no usable answer to the offer in our 200 (edge sends BYE, `Q.850;cause=88;text="media_not_acceptable"`) | `failed` | `media_not_acceptable` | `system` | false | `null` |
| Consumer `DELETE` while the offer is pending (edge answers 603) | `canceled` | `declined` | `local` | false | 603 |
| Consumer `DELETE` after the edge's 200 OK, before the caller's ACK (edge sends BYE) | `canceled` | `null` | `local` | false | `null` |
| Drain deadline while the offer is pending, or before the edge's 200 (edge answers 503 with Retry-After) | `canceled` | `system_shutdown` | `system` | false | 503 |
| After answer: `max_duration`, `media_timeout`, `session_expired`, `stream_lost`, `stream_unavailable`, drain deadline, `transport_error`, `internal_error`, `edge_restart` | as in rule 1 | | | | |

An answer that arrives after the deadline is ignored (the HTTP request is cancelled at the
deadline).

## 4. Errors before any 1xx (POST /v1/calls)

`POST /v1/calls` returns `201` on the first 1xx (100 Trying counts). If instead a final non-2xx
response, a transport failure or nothing arrives first, the request fails with a typed error and
**no callbacks are sent** for that call. The call still exists for `GET` (24 h) with the
`status`/`reason` from section 2.

| What happened before any 1xx | error.code | HTTP | error.sip_status | retry_after_s |
|---|---|---|---|---|
| No response within the dial response timeout (default 4 s; INVITE retransmitted per Timer A over UDP) | `not_sent` | 504 | `null` | `null` |
| DNS failure, TCP connect failure, ICMP unreachable, send error | `not_sent` | 504 | `null` | `null` |
| 401 / 407 after our digest credentials (or with IP auth) | `auth_rejected` | 502 | 401 / 407 | `null` |
| 429 | `rate_limited` | 429 | 429 | Retry-After value, else 1 |
| 503 **with** Retry-After | `rate_limited` | 429 | 503 | Retry-After value |
| 503 without Retry-After, and every other 5xx | `refused` | 502 | the code | `null` |
| 403, every other 4xx, 3xx, 6xx (including 486, 404, 603, 488) | `refused` | 502 | the code | `null` |

Retry-After values are clamped to 1–3600 s. All of these outcomes are stored under the
`Idempotency-Key`, `rate_limited` too: a retry with the same key replays the answer, so another
attempt needs a new key.

`error.details` always carries `call_id`, `q850` (or `null`), `call_status` and `call_reason`
(section 2 rule 3 applied to the same response; `failed`/`not_sent` for `not_sent`). So a 486
before any 1xx is `refused` (HTTP 502) with `details.call_status = "busy"`.

After `not_sent` the edge abandons the attempt: it stops retransmitting; if a 1xx arrives later
it sends CANCEL (`Q.850;cause=102;text="not_sent"`), if a 200 arrives later it sends ACK then BYE.
The call stays `failed` / `not_sent`, `ended_by: system`, `answered: false`.

A 2xx that arrives before any 1xx is treated as the first 1xx (201) followed at once by answer.

### 4.1 Errors where nothing was sent

Checked in this order before any INVITE is built:

| Check | error.code | HTTP | retry_after_s |
|---|---|---|---|
| Bad or missing token | `unauthorized` | 401 | — |
| Body does not match the schema | `invalid_request` | 400 | — |
| `X-Gossip-Expected-Boot-Id` is not the boot id of this process | `idempotency_conflict` (`details.reason = "boot_id_mismatch"`) | 409 | — |
| Same `Idempotency-Key` with a different body, or still in progress (a stored outcome is replayed here) | `idempotency_conflict` (`details.reason` = `body_mismatch` / `in_progress`) | 409 | `in_progress`: 1 |
| `stream_url` or a callback URL outside the consumer's allowed URL prefixes | `url_not_allowed` | 422 | — |
| `record: true` for a consumer without a recording bucket | `invalid_request` (`details.field = "record"`) | 400 | — |
| `trunk_id` unknown for this consumer | `not_found` (`details.resource = "trunk"`) | 404 | — |
| `to` or `from` would read back as another number in the trunk's `number_format` (ADR 0037) | `invalid_request` (`details.field` = `to` / `from`, `details.problem` = `number_not_dialable_on_trunk`) | 400 | — |
| `to` outside the trunk's `allowed_prefixes` | `destination_not_allowed` | 403 | — |
| `from` outside the trunk's `allowed_caller_ids` | `invalid_request` (`details.field = "from"`, `details.problem = "caller_id_not_allowed"`) | 400 | — |
| Edge is draining | `draining` | 503 | seconds until the drain deadline, at least 1 |
| Trunk is `down` (three failed OPTIONS in a row) | `trunk_down` | 503 | the trunk's probe interval |
| Consumer at its channel maximum, or its CPS budget empty after waiting up to 1 s | `quota_exceeded` (`details.limit` = `consumer_channels` / `consumer_cps`) | 429 | 1 |
| Trunk `max_channels` or trunk `cps` reached, or the shared global pool is full | `capacity_exceeded` (`details.limit` = `trunk_channels` / `trunk_cps` / `global_channels`) | 503 | 1 |
| No free RTP port pair, or the process is out of file descriptors or socket buffers (EMFILE, ENFILE, ENOBUFS) | `capacity_exceeded` (`details.limit` = `rtp_ports` / `system_resources`) | 503 | 1 |

These are not stored under the `Idempotency-Key`.

### 4.2 Errors of the edge itself

A `500 internal_error` says in `details.reason` whether an INVITE was sent (ADR 0046):

| `details.reason` | Meaning | Stored under the `Idempotency-Key` |
|---|---|---|
| `invite_not_sent` | Certainly no INVITE left. There is no call and no callback follows. | no |
| `invite_maybe_sent` | An INVITE cannot be ruled out. `details.call_id` names the call if there is one; the edge ends it and its `hangup` follows. | yes |
| none | Unknown: the edge could not tell, or is a version without `invite_not_sent`. | do not rely on it |

## 5. Complete error code to HTTP status table

| code | HTTP |
|---|---|
| `invalid_request` | 400 |
| `unauthorized` | 401 |
| `destination_not_allowed` | 403 |
| `not_found` | 404 |
| `conflict`, `idempotency_conflict`, `did_owned_by_other_consumer` | 409 |
| `invalid_trunk_host`, `url_not_allowed` | 422 |
| `quota_exceeded`, `rate_limited` | 429 |
| `internal_error` | 500 |
| `not_implemented` | 501 |
| `auth_rejected`, `refused` | 502 |
| `trunk_down`, `capacity_exceeded`, `draining` | 503 |
| `not_sent` | 504 |

## 6. Where this differs from or adds to the brief's §4 table

* Q.850 precedence over the SIP code, and the generic causes (16, 31, 127) that are ignored, are
  our choice; §4 lists both columns without an order.
* Added causes/codes beyond §4: Q.850 2, 3, 22 (invalid number), 20 (no answer), 44, 47
  (congestion), 58, 65, 88 (media); SIP 410, 485 (invalid number), 606 (media), 429
  (rate limited after 1xx), 3xx/other 6xx (refused).
* 503 after a 1xx is always `carrier_congestion`, with or without Retry-After; only before any
  1xx does Retry-After turn it into `rate_limited` (§4 second table).
* Reasons not in §4: `ring_timeout`, `declined`, `session_expired`, `system_shutdown`,
  `stream_lost`, `stream_unavailable`, `offer_timeout`, `fallback_played`, `transport_error`,
  `internal_error`, `edge_restart`, `not_sent`, `auth_rejected`, `refused`, `rate_limited`.
