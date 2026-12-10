# 0006. The edge records calls, stereo, into the consumer's S3 bucket

- Status: Accepted
- Date: 2026-12-08
- Deciders: product owner (brief §2)

## Context

Consumers need call recordings for quality and compliance. Recording in the consumer would only
capture what passed over the WebSocket, would lose audio dropped on a backed-up socket, and
would be implemented twice.

## Decision

- The edge records, but **only** calls that asked: `record: true` at dial time or in the inbound
  offer answer, or `POST /v1/calls/{id}/recording` during the call (recording then covers only
  the rest of the call).
- Recordings are stereo, one channel per side (channel 0: audio from the trunk; channel 1: audio
  from the consumer), written to a local spool during the call.
- After the call the file is uploaded to the consumer's configured bucket and prefix (AWS SDK v2),
  then the `recording` callback is sent. Upload failures are retried from the spool, including
  after a crash (start-up scan).
- `GET /v1/calls/{id}/recording` redirects (302) to a presigned URL valid for 5 minutes.
- File format and spool layout: ADR 0026.

## Consequences

- Recordings capture exactly what the trunk heard and sent, independent of WebSocket drops.
- The edge needs IAM permission to put objects into each consumer's bucket and local disk for
  the spool; both are operational items in `docs/operations.md`.
- Recording callbacks can arrive long after `hangup`; their `sequence` is higher and survives
  restarts.

## References

- Brief §2 ("Recording"), §3 phase 2.
- `api/schemas/callback-recording.json`, `api/openapi.yaml` (`/v1/calls/{id}/recording`).
- Prior art: no prior art applies. `docs/research/prior-art.md` surveys how SIP/RTP servers handle signalling and media (PA-1 to PA-15); none of the sections covers where recordings are stored or how they reach an object store.
