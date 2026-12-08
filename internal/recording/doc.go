// Package recording records calls to a local spool and uploads them to the consumer's
// bucket (ADR 0006, ADR 0026).
//
// A Recorder is the media bridge's recorder tap. It decodes the two A-law sides of a
// call to 16-bit linear PCM and writes a stereo WAV file (channel 0: audio from the
// trunk, channel 1: audio the consumer sent, as played to the trunk) at 8 kHz into the
// spool as <call_id>.wav.tmp. Its metadata, <call_id>.json, is written atomically
// (temp file, fsync, rename) when recording starts and again when it is finalised.
//
// No disk I/O happens on the media path or on the call actor. The taps stamp each frame
// with the media clock and hand it to the recorder's own writer goroutine through a
// bounded queue (SpoolOptions.TapQueue); when the disk stalls long enough to fill it,
// frames are dropped and counted (RecorderStats.Overflow) instead of delaying RTP.
// Close only signals the writer and returns an item in state closing with an estimated
// duration; the writer then finalises the file: it pads both sides, flushes, fixes the
// RIFF header, fsyncs, renames to <call_id>.wav, fsyncs the directory, computes the
// SHA-256 and saves the metadata as closed. Recorder.Wait returns that result, and
// Uploader.Enqueue accepts the closing item and waits for it before uploading, so a
// caller that does "Close, then Enqueue" needs no change. Until the metadata says
// closed, a crash leaves a recording the start-up scan repairs. The SHA-256 covers the
// whole file, header included; because the header's sizes are only known at the end,
// it is computed in one sequential read-back pass at finalisation (from the page cache)
// rather than incrementally during the call.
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
// Frames are placed by the time they were tapped, not the time the writer reaches them,
// so a writer that falls behind does not shift the alignment. Recording that starts
// mid-call simply anchors slot 0 at that moment.
//
// # Spool and upload
//
// The Uploader scans the spool at start-up: it repairs the header of a recording whose
// call never closed (from its data length), deletes half-written temp files, gives up
// metadata whose audio is gone (see below), and leaves audio without metadata alone
// (logged). It then uploads every pending item, and items handed to Enqueue, with
// exponential back-off, to the key <prefix>yyyy/mm/dd/<call_id>.wav (start date, UTC)
// with content type audio/wav and a SHA-256 checksum.
//
// An item that still fails after the maximum spool age, or whose audio cannot be
// completed or has vanished, is given up: its audio is moved to the spool's failed/
// directory, its metadata is marked failed (with the failure reason) and reported to the
// Observer, and a recording callback with status failed is queued exactly as for an
// uploaded recording below, so every recording announced with recording_pending gets a
// recording callback. Once that callback is settled the metadata joins the audio in
// failed/.
//
// After a successful upload the metadata is marked uploaded (durably) and the audio is
// deleted; the recording callback is then queued with the stored next sequence number
// and event id through the dispatcher's EmitNotify. The metadata is removed only when
// the dispatcher reports the callback delivered or definitively dropped (callbacks.
// Result.Settled). After a transient drop (the endpoint stayed down past the
// dispatcher's retries, or its queue was full) the callback is re-emitted with back-off;
// a dispatcher shutdown leaves it for the next start, whose scan re-emits every
// uploaded item without uploading again. Re-emission stops once the item is
// MaxSpoolAge old (counted from when the recording closed, as for uploads, or from when
// it was given up for a failed one): the callback is then abandoned, logged, and its
// metadata moved to failed/. Consumers may
// therefore receive a recording callback more than once, always with the same event_id.
package recording
