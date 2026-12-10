# 0009. Inbound calls are offered as signed JSON; no carrier XML

- Status: Accepted
- Date: 2026-12-08
- Deciders: product owner (brief §2)

## Context

Carrier APIs (Twilio, Plivo) answer inbound calls with XML documents (TwiML, Plivo XML) that
form a small programming language. GosSIP must offer inbound calls to the owning consumer and
must never become a SIP-to-SIP router.

## Decision

- After 100 Trying the edge POSTs a signed `inbound-offer` callback to the owning consumer (the
  DID's `offer_url`, else the consumer's configured one). Budget: 4 s from the INVITE.
- The consumer answers with JSON, exactly one of:
  `{"action":"stream","stream_url":…,"stream_params":…,"max_duration_s":…,"record":…}` or
  `{"action":"reject","sip_status":403|404|480|486|503|603}`.
- Any other answer (non-200, invalid JSON, unknown field or action, late) counts as no answer:
  the edge plays the DID's fallback clip (answer, play, BYE) or sends 480. It never defaults to
  `stream`.
- There is no XML, no verbs, no `proxy`, `dial` or `redirect` action.

## Consequences

- Consumers never see SIP, and "never route SIP to SIP" holds by construction.
- Features such as IVR menus or transfers must be built in the consumer over the media stream.
- The 4 s budget is short so slow consumers cannot hold trunk channels; consumers must answer
  quickly (no blocking work before responding).

## References

- Brief §2 ("No carrier XML anywhere"), §3 phase 3.
- `docs/research/prior-art.md#PA-12` (drachtio HTTP routing with a JSON action).
- `api/schemas/callback-inbound-offer.json`, `api/schemas/inbound-offer-response.json`.
