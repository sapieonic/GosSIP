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
  callback sequence and event id, the call's callback URLs, attempts, first-failure time). Both
  are created with mode 0600 in a 0750 directory: the callback URLs may carry the consumer's
  tokens in their query string, so the spool is as sensitive as the configuration. Writes go to a temp file, then `fsync` and
  rename, so a crash leaves the old or the new file, never a half one. The WAV header is fixed
  on close; a file whose call never closed is repaired from its data length at start-up.
- **Upload:** key `<prefix>yyyy/mm/dd/<call_id>.wav` (date of the recording start, UTC), SHA-256
  computed in one read-back pass when the file is closed (the header sizes are only known
  then) and checked by S3 on upload (`x-amz-checksum-sha256`). Retry with back-off; a start-up scan resumes
  every pending item. Delete the audio once the object is stored, and the metadata only once
  the `recording` callback is settled (delivered or dropped for good), so a crash re-sends it
  with the same `event_id` and sequence.
- **Giving up:** an upload is given up only after the configured maximum spool age
  (`GOSSIP_RECORDING_MAX_SPOOL_AGE`, 168 h) and at least one failed attempt; a recording whose
  audio cannot be completed or has vanished, or that the call could not hand to the uploader, is
  given up at once. *(Amended in the final audit, decision D1.)* The hangup promised a
  `recording` callback (`recording_pending: true`), so giving up sends one, with
  `status: "failed"` and a `failure_reason` (`upload_gave_up`, `audio_lost`, `spool_error`); the
  schema gained that value and field additively. The audio moves to `<spool>/failed/` at once;
  the metadata stays in the spool (state `failed`) until the failed callback is settled, exactly
  like an uploaded item's, then joins it. `sip_recording_give_ups_total{consumer}` and an error
  log record it, and the call's recording view shows `failed`. The first version of this ADR
  sent no callback, which left consumers waiting forever for a recording announced as pending.
- **Truncated recordings:** *(Amended for go-live, after chaos testing.)* When a spool write
  fails mid-call (disk full, I/O error, the 4 GiB WAV limit) the recorder stops writing, and the
  file is still completed and uploaded with the audio that reached the disk. That recording used
  to be reported exactly like a complete one, only with a shorter `duration_ms`, so the consumer
  could not tell. The metadata now carries `truncated: true` (persisted, so it survives a
  restart before upload; also kept when the finalisation itself failed and the uploader repairs
  the file), and the `recording` callback with `status: "uploaded"` carries `truncated`
  (`true`, or `false` for a complete recording; additive and optional in the schema, absent
  meaning `false`). `sip_recording_truncated_total{consumer}` and a warning log record it.
  The flag is saved to the metadata as soon as the write fails, not only at finalisation:
  disk full is when the process is most likely to die before finalising. A file the start-up
  scan (or the uploader) repairs from `<id>.wav.tmp` is also `truncated: true`: the recording
  never finalised, so the process died while recording (the call outlived the recorder, and
  the audio still in the write buffer was lost) or finalising failed, and the file is not
  known to cover the whole call.
  Frames dropped because the tap queue overflowed (a slow disk, not a failed one) are filled
  with silence and do not make a recording truncated.

## Consequences

- PCM doubles storage against A-law WAV, but every player and STT service accepts it without a
  codec flag.
- The spool needs local disk sized for the upload backlog; free-space alarms go in
  `docs/operations.md`.
- `<spool>/failed/` only grows: an operator inspects and clears it (runbook in
  `docs/operations.md`). A failed recording's audio may still be there for manual recovery,
  but the consumer has already been told it failed.

## References

- Brief §2 ("Recording"), §3 phase 2.
- `api/schemas/common.json#/$defs/RecordingFormat`, `api/schemas/callback-recording.json`.
- `docs/research/prior-art.md#PA-6` (the paced 20 ms sender: the recorder tap takes the consumer channel as played from it, so both channels stay aligned). The survey has no prior art for recording formats or spooling themselves.
