package recording

import "time"

// Observer receives upload outcomes, for metrics (sip_recording_upload_failures_total
// and friends). Methods are called from uploader goroutines and must not block.
type Observer interface {
	// Uploaded reports a stored object; its callback is then queued and kept in the spool
	// until the dispatcher settles it (see the package documentation). attempts counts
	// every Put for it, across restarts, and latency is the time since the file was
	// closed.
	Uploaded(it SpoolItem, attempts int, latency time.Duration)
	// UploadFailed reports one failed Put; it.Attempts includes it.
	UploadFailed(it SpoolItem, err error)
	// GaveUp reports an item given up (once, by the process that gave it up): its upload
	// failed until the maximum spool age, or its audio could not be completed or
	// vanished. Its audio is in the spool's failed/ directory; it.State is failed with
	// it.FailureReason. The recording status becomes failed and a recording callback with
	// status failed is queued (sip_recording_give_ups_total).
	GaveUp(it SpoolItem, err error)
	// SpoolSize reports the number and total size of items waiting for upload whenever
	// it changes.
	SpoolSize(items int, bytes int64)
}

// UploadAttemptObserver is an optional extension of Observer: UploadAttempt is called after
// every Put with its outcome and duration (sip_recording_upload_seconds). An attempt cut
// short by Stop is not reported.
type UploadAttemptObserver interface {
	UploadAttempt(it SpoolItem, ok bool, d time.Duration)
}
