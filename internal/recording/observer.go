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
	// GaveUp reports an item abandoned after the maximum spool age (or whose audio
	// vanished); its files are in the spool's failed/ directory. The recording status
	// becomes failed; the contract has no callback for it.
	GaveUp(it SpoolItem, err error)
	// SpoolSize reports the number and total size of items waiting for upload whenever
	// it changes.
	SpoolSize(items int, bytes int64)
}
