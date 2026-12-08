# 0005. Media WebSocket: JSON frames, A-law 8 kHz, 20 ms, with clear and mark

- Status: Accepted
- Date: 2026-12-08
- Deciders: product owner (brief §2)

## Context

Both consumers already consume carrier media streams over WebSocket. MagickVoice core has
per-carrier "dialects" with an audio frame, a `clear` frame to flush queued playback on barge-in,
and `mark` playback checkpoints. A single GosSIP dialect must fit both without new engines.

## Decision

- On answer, the edge (as WebSocket **client**) opens the consumer's `stream_url`, signed like a
  callback (ADR 0017), offering sub-protocol `gossip.media.v1`.
- Every message is one JSON text frame. Frames: `start`, `media`, `dtmf`, `mark`, `clear`, `stop`.
- Audio is G.711 A-law, 8000 Hz, mono, 20 ms, base64. Edge-sent `media` frames carry exactly
  160 bytes, a per-socket `sequence` and a `timestamp` in ms of media time.
- Consumer-sent audio may be any length up to 2 s; the edge re-cuts it into 20 ms frames and
  paces it strictly every 20 ms.
- `mark` from the consumer is a checkpoint in the play-out queue; the edge echoes it once the
  audio before it has been played (`cleared: false`). `clear` flushes queued audio and echoes all
  pending marks at once with `cleared: true`.
- Edge-to-consumer frames are open (ignore unknown fields); consumer-to-edge frames are strict.
- Failure handling, back-pressure and hold are in ADR 0025.

## Consequences

- JSON and base64 cost about 33 % more bytes than binary frames; at 50 frames/s per direction
  this is negligible, and it is easy to debug and to match existing dialects.
- The edge owns pacing, so consumers can burst TTS output.
- The contract is `api/asyncapi.yaml` and `api/schemas/ws-*.json`, with fixtures.

## References

- Brief §2 ("Media to consumers").
- `docs/research/prior-art.md#PA-11` (chan_websocket marks and flush, mod_audio_stream).
- `docs/research/prior-art.md#PA-6` (jitter buffer towards the consumer, paced sender towards the trunk).
- `docs/research/library-evaluation.md` §5 (coder/websocket: one writer goroutine).
