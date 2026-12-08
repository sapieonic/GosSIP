// Package recording records calls to a local spool and uploads them to the consumer's
// bucket (ADR 0006, ADR 0026).
//
// A Recorder is the media bridge's recorder tap. It decodes the two A-law sides of a
// call to 16-bit linear PCM and writes a stereo WAV file (channel 0: audio from the
// trunk, channel 1: audio the consumer sent, as played to the trunk) at 8 kHz into the
// spool as <call_id>.wav.tmp. On Close the RIFF header is fixed, the file is fsynced and
// renamed to <call_id>.wav. Its metadata, <call_id>.json, is written atomically
// (temp file, fsync, rename) when recording starts and again when it closes. The
// SHA-256 covers the whole file, header included; because the header's sizes are only
// known at the end, it is computed in one sequential read-back pass at Close (from the
// page cache) rather than incrementally during the call.
//
// # Alignment
//
// The two taps are called by different goroutines (the jitter-buffer output towards
// the consumer and the paced sender towards the trunk), each roughly every 20 ms. The
// Recorder places every frame on a shared 20 ms slot grid anchored at the moment
// recording started (the media clock), so the bridge does not need to call both taps in
// lock-step:
//
//   - a side whose frame arrives more than [AlignSlack] slots after its last written
//     slot (it stopped sending: hold, no RTP, silence suppression) is filled with
//     silence up to the slot of the arriving frame;
//   - the other side is filled with silence up to AlignSlack slots behind, so a side
//     that sends nothing never holds the recording back and buffering stays bounded;
//   - a side running more than [MaxAhead] slots ahead of the clock drops frames;
//   - on Close both sides are padded to the elapsed duration.
//
// Recording that starts mid-call simply anchors slot 0 at that moment.
//
// # Spool and upload
//
// The Uploader scans the spool at start-up: it repairs the header of a recording whose
// call never closed (from its data length), deletes half-written temp files and
// metadata whose audio is gone, and leaves audio without metadata alone (logged). It
// then uploads every pending item, and items handed to Enqueue, with exponential
// back-off, to the key <prefix>yyyy/mm/dd/<call_id>.wav (start date, UTC) with
// content type audio/wav and a SHA-256 checksum. After a successful upload it queues
// the recording callback with the stored next sequence number and event id, and only
// then deletes the local files. An item that still fails after the maximum spool age is
// moved to the spool's failed/ directory and reported to the Observer.
package recording
