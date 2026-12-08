package app

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/dids"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/telemetry"
)

// lateDIDs is the trunk registry's DIDChecker, bound to the DID table once that exists
// (the table needs the registry first).
type lateDIDs struct{ t atomic.Pointer[dids.Table] }

func (l *lateDIDs) set(t *dids.Table) { l.t.Store(t) }

// DIDCount implements trunks.DIDChecker.
func (l *lateDIDs) DIDCount(c core.ConsumerID, trunkID string) int {
	if t := l.t.Load(); t != nil {
		return t.DIDCount(c, trunkID)
	}
	return 0
}

// lateRecordingObserver is the uploader's Observer, bound to the call manager's
// RecordingObserver once the manager exists (the manager needs the uploader first).
// Until then outcomes only reach the metrics.
type lateRecordingObserver struct {
	metrics *telemetry.Metrics
	next    atomic.Pointer[recording.Observer]
}

func (o *lateRecordingObserver) set(obs recording.Observer) { o.next.Store(&obs) }

func (o *lateRecordingObserver) get() recording.Observer {
	if p := o.next.Load(); p != nil {
		return *p
	}
	return recordingMetrics{o.metrics}
}

func (o *lateRecordingObserver) Uploaded(it recording.SpoolItem, attempts int, latency time.Duration) {
	o.get().Uploaded(it, attempts, latency)
}
func (o *lateRecordingObserver) UploadFailed(it recording.SpoolItem, err error) {
	o.get().UploadFailed(it, err)
}
func (o *lateRecordingObserver) GaveUp(it recording.SpoolItem, err error) { o.get().GaveUp(it, err) }
func (o *lateRecordingObserver) SpoolSize(items int, bytes int64)         { o.get().SpoolSize(items, bytes) }

// recordingMetrics records upload outcomes and the spool size.
type recordingMetrics struct{ m *telemetry.Metrics }

func (r recordingMetrics) Uploaded(it recording.SpoolItem, _ int, _ time.Duration) {
	r.m.RecordingUpload(string(it.Consumer))
}
func (r recordingMetrics) UploadFailed(it recording.SpoolItem, _ error) {
	r.m.RecordingUploadFailure(string(it.Consumer))
}
func (r recordingMetrics) GaveUp(recording.SpoolItem, error) {}
func (r recordingMetrics) SpoolSize(items int, bytes int64) {
	r.m.RecordingSpool(telemetry.ConsumerNone, int64(items), bytes)
}

// dirClips finds operator-installed fallback clips as <dir>/<id>.wav. An empty dir has
// no clips. (The inbound player decides the clip format; ids are validated by the DID
// table before they get here, so they cannot name a path outside dir.)
type dirClips string

// ClipExists implements dids.ClipChecker.
func (d dirClips) ClipExists(id string) bool {
	if d == "" || id == "" || filepath.Base(id) != id {
		return false
	}
	fi, err := os.Stat(filepath.Join(string(d), id+".wav"))
	return err == nil && fi.Mode().IsRegular()
}
