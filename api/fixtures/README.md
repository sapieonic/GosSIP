# Golden fixtures

Example payloads that consumers can pin in their own tests, and that the edge's contract
conformance suite runs through the real encoders and handlers. Every fixture is valid against
its schema; that is checked in CI.

**Use [`index.json`](index.json)** to find what each fixture validates against. It is the
machine-readable list the Go conformance suite reads. Each entry has:

| key | meaning |
|---|---|
| `fixture` | File name in this folder. |
| `kind` | `callback`, `inbound_offer_response`, `ws_frame`, `request`, `response`, `error`, `signing_vectors`, `failure_mapping`. |
| `schema` | JSON Schema (draft 2020-12) path relative to `api/`, optionally with a `#/$defs/...` fragment. |
| `openapi` | JSON pointer into `api/openapi.yaml` (for example `#/components/schemas/Call`), for control API bodies. |
| `http_status` | HTTP status the body is sent with (responses and errors). |
| `direction` | `edge_to_consumer` or `consumer_to_edge` (callbacks and frames). |
| `note` | What the example shows. |

## Naming

| Pattern | What | Validates against |
|---|---|---|
| `callback-<event>.json` | One callback event: `ringing`, `answer`, `recording`, `inbound-offer`; `callback-recording-failed.json` is the `recording` callback with `status: failed` (upload given up or audio lost). | `schemas/callback-<event>.json` |
| `callback-edge-started.json` | The consumer-level `edge-started` event: no call, no sequence. Its `boot_id` is the one in `health-response-*.json`. | `schemas/callback-edge-started.json` |
| `callback-hangup-<status>[-<reason>].json` | `hangup` for each row of the brief's §4 table and the extra reasons: `completed`, `completed-local`, `busy`, `no-answer`, `no-answer-ring-timeout`, `canceled`, `canceled-declined`, `failed-invalid-number`, `failed-carrier-congestion`, `failed-media-not-acceptable`, `completed-media-timeout`, `completed-max-duration`, `completed-stream-lost`, `completed-stream-unavailable`, `completed-system-shutdown`. | `schemas/callback-hangup.json` |
| `callback-inbound-status-<outcome>.json` | `inbound-status`: `completed`, `rejected`, `offer-timeout`, `fallback-played`, `caller-canceled`. | `schemas/callback-inbound-status.json` |
| `inbound-offer-response-<action>.json` | The consumer's answer to an inbound offer: `stream`, `reject`. | `schemas/inbound-offer-response.json` |
| `ws-<frame>[-from-<side>].json` | Media WebSocket frames: `start` (and `start-inbound`, `start-resumed` for a socket reopened after a drop, ADR 0027), `media-from-edge`, `media-from-consumer`, `dtmf`, `mark-from-consumer`, `mark-from-edge`, `mark-from-edge-cleared`, `clear`, `stop`. | `schemas/ws-<frame>.json` (with `#/$defs/from_edge` or `#/$defs/from_consumer` for `media` and `mark`) |
| `<resource>-<operation>-request.json` / `-response.json` | Control API bodies: `call-create`, `call-get` (ended), `call-recording-start`, `call-handoff`, `trunk-put`, `trunk-list`, `trunk-check`, `did-put`, `did-list`, `health` (`public`, `consumer`, `draining`), `admin-drain`. | `openapi.yaml#/components/schemas/...` |
| `error-<code>.json` | One error body per `error.code`. File name uses the code exactly. | `schemas/error.json` |
| `error-<code>-<variant>.json` | The same code with `details` of their own: `invalid_request-number_not_dialable_on_trunk`, `destination_not_allowed-did_outside_consumer_prefixes` (`PUT /v1/dids/{number}`), `rate_limited-auth_failures` (any operation, after repeated failed authentication), `idempotency_conflict-boot_id_mismatch` (`POST /v1/calls` with `X-Gossip-Expected-Boot-Id`), `internal_error-invite_maybe_sent` (`POST /v1/calls`, a failure after which an INVITE cannot be ruled out), `internal_error-invite_not_sent` (`POST /v1/calls`, a failure before any INVITE). | `schemas/error.json` |
| `signing-vectors.json` | Signing test vectors. | Described in `api/signing.md` (no schema). |
| `failure-mapping.json` | SIP/Q.850 → status/reason maps and test rows. | Described in `api/failure-mapping.md` (no schema). |

## Shared example values

So that fixtures read as one story:

* Outbound call `call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7`, consumer `agency`, trunk `vobiz-mumbai-1`,
  from `+918045671234` to `+919812345678`, created at `2026-12-08T10:15:00.000Z`,
  `client_ref` `lead-48213`.
* Inbound call `call_01KBZ3W9ZZ8Y7X6W5V4T3S2R1Q`, consumer `voice-core`, trunk `airtel-pri-1`,
  DID `+918047112233`, caller `+919900112233`.
* Host names use `.example` and addresses use the documentation ranges (`203.0.113.0/24`,
  `198.51.100.0/24`). Secrets and passwords are test-only.

## Rules for consumers

* Edge-to-consumer payloads (callbacks, `start`, `media`, `dtmf`, `mark` echo, `stop`) may gain
  fields within v1. **Ignore fields you do not know.** Do not pin with a strict "no extra
  fields" comparison.
* Consumer-to-edge payloads (inbound offer answer, `media`, `mark`, `clear`) and control API
  request bodies are strict: unknown fields are rejected.
* Nullable fields are always present, as `null` when there is no value.

## Changing fixtures

Change the schema and the fixture in the same commit, and keep `index.json` in step. The
conformance suite fails if a file in this folder is missing from `index.json` or the other way
round, if a fixture does not validate, or if an error code has no `error-<code>.json`.
