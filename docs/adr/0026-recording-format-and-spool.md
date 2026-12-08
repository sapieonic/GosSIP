# 0026. Recording format and spool

- Status: Accepted
- Date: 2026-12-08
- Deciders: lead

## Context

ADR 0006 makes the edge record selected calls in stereo and upload them to the consumer's bucket,
surviving crashes. The file format must play everywhere and feed speech-to-text tools; the spool
must never lose or double-report a recording.

## Decision

- **Format:** WAV (RIFF), **stereo, 16-bit signed little-endian PCM, 8000 Hz**. Channel 0 is audio
  from the trunk, channel 1 is audio the consumer sent (as actually played, after the play-out
  queue). Audio is **decoded from A-law** (or μ-law) to linear PCM when written; silence fills
  gaps so both channels stay aligned to the 20 ms media clock. 128 kbit/s, about 0.96 MB a
  minute.
- **Spool:** `<spool>/<call_id>.wav` plus `<call_id>.json` (consumer, bucket, key, region, next
  callback sequence, attempts, first-failure time). Writes go to a temp file, then `fsync` and
  rename, so a crash leaves the old or the new file, never a half one. The WAV header is fixed
  on close; a file whose call never closed is repaired from its data length at start-up.
- **Upload:** key `<prefix>yyyy/mm/dd/<call_id>.wav` (date of the recording start, UTC), SHA-256
  computed in one read-back pass when the file is closed (the header sizes are only known
  then) and checked by S3 on upload (`x-amz-checksum-sha256`). Retry with back-off; a start-up scan resumes
  every pending item. Delete local files only after the `recording` callback is queued. Give up
  (`failed`) only after a configured maximum spool age and at least one failed attempt. The
  `recording` callback schema only has `status: "uploaded"`, so giving up sends **no**
  callback: the files move to `<spool>/failed/` for an operator, a metric and an error log
  record it, and the call's recording view shows `failed`.

## Consequences

- PCM doubles storage against A-law WAV, but every player and STT service accepts it without a
  codec flag.
- The spool needs local disk sized for the upload backlog; free-space alarms go in
  `docs/operations.md`.

## References

- Brief §2 ("Recording"), §3 phase 2.
- `api/schemas/common.json#/$defs/RecordingFormat`, `api/schemas/callback-recording.json`.
- `docs/research/prior-art.md#PA-6` (the paced 20 ms sender: the recorder tap takes the consumer channel as played from it, so both channels stay aligned). The survey has no prior art for recording formats or spooling themselves.
