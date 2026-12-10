# 0011. No answering-machine detection; drop early media

- Status: Accepted
- Date: 2026-12-08
- Deciders: product owner (brief §2)

## Context

Diallers often want AMD and early-media analysis (ring-back, "number not reachable"
announcements). Both are heuristic, expensive and error-prone, and the consumers can analyse
answered audio themselves.

## Decision

- No AMD and no early-media classification in the edge.
- The first 180 or 183 (with or without SDP) fires the `ringing` callback once and, for a pending
  dial, returns 201. Early RTP is dropped and not latched; no WebSocket is opened before 200 OK.
- 200 OK is trusted as answer. The 200's SDP wins over any 183 SDP.
- With forking, the first 200 wins; later 200s on other forks get ACK then BYE and are counted.

## Consequences

- "Answered" can mean a voicemail or a network announcement that sends 200. Consumers decide
  from the audio.
- Simpler media state: media starts at answer only.

## References

- Brief §2 ("No AMD / early-media classification").
- `docs/research/prior-art.md#PA-13` (FreeSWITCH `ignore_early_media`).
