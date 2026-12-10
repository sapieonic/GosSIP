package session

import (
	"time"

	"github.com/sapieonic/gossip/internal/recording"
)

func recordingLocation(r *RecordingView) recording.Location {
	return recording.Location{Region: r.Region, Bucket: r.Bucket, Key: r.Key}
}

// setRecordingStatus updates the recording of a call (upload outcome), live or ended. It
// never moves a recording back from a final state.
func (m *Manager) setRecordingStatus(callID string, st RecordingStatus, it *recording.SpoolItem) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.calls[callID]; ok {
		// Still being retired: retire reads e.view under m.mu, after this.
		e.mu.Lock()
		defer e.mu.Unlock()
		if nr := nextRecording(e.view.Recording, st, it); nr != nil {
			e.view.Recording = nr
		}
		return
	}
	ec, ok := m.ended.byID[callID]
	if !ok {
		return // from an earlier boot, or no longer retained
	}
	if nr := nextRecording(ec.view.Recording, st, it); nr != nil {
		ec.view.Recording = nr // copy-on-write: readers cloned the old one
	}
}

// nextRecording returns r moved to st, or nil when r is absent or final.
func nextRecording(r *RecordingView, st RecordingStatus, it *recording.SpoolItem) *RecordingView {
	if r == nil || r.Status == RecordingUploaded || r.Status == RecordingFailed {
		return nil
	}
	nr := *r
	nr.Status = st
	if it != nil {
		nr.Bucket, nr.Region, nr.Key = it.Bucket, it.Region, it.Key
		if !it.EndedAt.IsZero() {
			nr.EndedAt = it.EndedAt
		}
		nr.DurationMS, nr.HasDuration = it.DurationMS, true
	}
	return &nr
}

// RecordingObserver returns a recording.Observer for the Uploader that keeps the calls'
// recording status current (uploaded, or failed when the uploader gives up) and passes
// every report on to next (for metrics; may be nil).
func (m *Manager) RecordingObserver(next recording.Observer) recording.Observer {
	return recordingObserver{m: m, next: next}
}

type recordingObserver struct {
	m    *Manager
	next recording.Observer
}

func (o recordingObserver) Uploaded(it recording.SpoolItem, attempts int, latency time.Duration) {
	o.m.setRecordingStatus(it.CallID, RecordingUploaded, &it)
	if o.next != nil {
		o.next.Uploaded(it, attempts, latency)
	}
}

func (o recordingObserver) UploadFailed(it recording.SpoolItem, err error) {
	if o.next != nil {
		o.next.UploadFailed(it, err)
	}
}

func (o recordingObserver) GaveUp(it recording.SpoolItem, err error) {
	o.m.setRecordingStatus(it.CallID, RecordingFailed, nil)
	if o.next != nil {
		o.next.GaveUp(it, err)
	}
}

func (o recordingObserver) SpoolSize(items int, bytes int64) {
	if o.next != nil {
		o.next.SpoolSize(items, bytes)
	}
}
