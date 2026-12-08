# 0010. DTMF: receive RFC 4733 only

- Status: Accepted
- Date: 2026-12-08
- Deciders: product owner (brief §2)

## Context

IVR is not a priority. Some AI flows want to know when the caller presses a key. In-band tone
detection costs CPU and is unreliable on compressed or noisy paths; SIP INFO DTMF is rare on
Indian trunks.

## Decision

- Offer `telephone-event/8000` (events 0–15) in SDP and receive RFC 4733 events.
- Each digit becomes one `dtmf` frame (`digit`, `duration_ms`, `timestamp`) on the media
  WebSocket, sent when the end of the event is seen (the three repeated end packets count once,
  keyed by SSRC and timestamp), or after a 1 s timeout if the end is lost.
- No in-band detection, no SIP INFO, no sending of DTMF to the trunk, no DTMF callbacks.

## Consequences

- Our own RFC 4733 parser (pion has none), fuzzed.
- A trunk that only sends in-band tones gives no `dtmf` frames; the consumer still hears the
  tones in the audio and could detect them itself.
- Sending DTMF towards the trunk can be added later with a new consumer frame.

## References

- Brief §2 ("IVR not a priority").
- `docs/research/prior-art.md#PA-7` (event timestamp as key, repeated ends, lost ends).
- `docs/research/library-evaluation.md` §4 (no RFC 4733 parser in pion).
