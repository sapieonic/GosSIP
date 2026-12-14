package recording

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
)

// Meta describes a recording when it starts: the call, where the file goes and what the
// recording callback needs.
type Meta struct {
	// CallID is the edge call id (call_<ULID>); it names the spool files.
	CallID    string
	Consumer  core.ConsumerID
	Direction core.Direction
	// ClientRef is echoed in the recording callback; nil encodes as null.
	ClientRef *string
	// CallbackURLs are the call's per-call callback overrides.
	CallbackURLs callbacks.CallbackURLs
	// Bucket, Region and Prefix are the consumer's recording destination.
	Bucket, Region, Prefix string
	// BucketOwner is the AWS account id expected to own Bucket
	// (GOSSIP_CONSUMER_<ID>_RECORDING_BUCKET_OWNER); empty: no expectation. It is stored
	// with the destination, so every upload of this recording is checked against the
	// account it was recorded for, even after the consumer's bucket changes (audit COV-2).
	BucketOwner string
	// NextSequence is the callback sequence the recording callback will carry if the
	// process dies before the call closes. The session updates it with the value
	// returned by Dispatcher.EndCall before Enqueue.
	NextSequence int64
	// TraceParent is the call span's W3C traceparent (telemetry.FormatTraceParent), kept
	// in the spool item so uploads continue the call's trace; empty: none.
	TraceParent string
}

// ItemState is the lifecycle state of a spool item on disk.
type ItemState string

// Item states.
const (
	// StateRecording: audio is still being written to <call_id>.wav.tmp.
	StateRecording ItemState = "recording"
	// StateClosing: in memory only, returned by Recorder.Close while the writer
	// finalises the file (the metadata on disk still says recording).
	StateClosing ItemState = "closing"
	// StateClosed: <call_id>.wav is complete and waiting for upload.
	StateClosed ItemState = "closed"
	// StateUploaded: the object is stored and the audio deleted; only the metadata is
	// kept, until the recording callback is delivered or definitively dropped. At
	// start-up such items are re-emitted with their stored event_id and sequence.
	StateUploaded ItemState = "uploaded"
	// StateFailed: the recording was given up (FailureReason says why); its audio, if
	// any, is in failed/. Only the metadata stays in the spool, until the failed
	// recording callback is delivered or definitively dropped; it then joins the audio
	// in failed/. At start-up such items are re-emitted like uploaded ones.
	StateFailed ItemState = "failed"
)

// SpoolItem is the metadata of one recording, stored as <spool>/<call_id>.json.
type SpoolItem struct {
	Version   int             `json:"version"`
	State     ItemState       `json:"state"`
	CallID    string          `json:"call_id"`
	Consumer  core.ConsumerID `json:"consumer"`
	Direction core.Direction  `json:"direction"`
	ClientRef *string         `json:"client_ref,omitempty"`
	// CallbackURLs are re-applied to the dispatcher before the recording callback.
	CallbackURLs callbacks.CallbackURLs `json:"callback_urls"`
	Bucket       string                 `json:"bucket"`
	Region       string                 `json:"region"`
	Prefix       string                 `json:"prefix"`
	// BucketOwner is the account id expected to own Bucket, fixed with the destination
	// when recording starts and sent as ExpectedBucketOwner on every upload of the item
	// ("" when the consumer had none). nil: the item was spooled by a version that did not
	// store it; the store then falls back to its owner table for the bucket (ADR 0042).
	BucketOwner *string `json:"bucket_owner,omitempty"`
	// Key is the object key, fixed when recording starts.
	Key string `json:"key"`
	// EventID is the recording callback's event_id, fixed when recording starts so a
	// callback re-sent after a crash carries the same id.
	EventID string `json:"event_id"`
	// NextSequence is the sequence number the recording callback carries.
	NextSequence int64     `json:"next_sequence"`
	StartedAt    time.Time `json:"started_at"`
	EndedAt      time.Time `json:"ended_at,omitzero"`
	DurationMS   int64     `json:"duration_ms"`
	SizeBytes    int64     `json:"size_bytes"`
	// SHA256 is the lower-case hex SHA-256 of the whole file.
	SHA256 string `json:"sha256,omitempty"`
	// CreatedAt is when the item was created in the spool (recording start).
	CreatedAt time.Time `json:"created_at"`
	// ClosedAt is when the file was completed (closed or repaired); the spool age that
	// bounds upload retries counts from it.
	ClosedAt time.Time `json:"closed_at,omitzero"`
	// UploadedAt is when the object was stored (state uploaded).
	UploadedAt time.Time `json:"uploaded_at,omitzero"`
	// Repaired is true when the header was fixed by the start-up scan.
	Repaired bool `json:"repaired,omitempty"`
	// Truncated is true when the recorder stopped writing audio before the call ended
	// because a write failed (disk full, I/O error, maximum WAV size): the file holds only
	// the audio that reached the disk. It is reported as recording.truncated.
	Truncated      bool      `json:"truncated,omitempty"`
	Attempts       int       `json:"attempts"`
	FirstFailureAt time.Time `json:"first_failure_at,omitzero"`
	LastError      string    `json:"last_error,omitempty"`
	// FailureReason and FailedAt are set when the item is given up (state failed).
	FailureReason callbacks.RecordingFailureReason `json:"failure_reason,omitempty"`
	FailedAt      time.Time                        `json:"failed_at,omitzero"`
	// TraceParent is the W3C traceparent of the call's span, so uploads and the recording
	// callback continue the call's trace (telemetry.FormatTraceParent); empty: a root.
	TraceParent string `json:"traceparent,omitempty"`

	// givenUp: this process gave the item up (markFailed), so the Observer is told once.
	givenUp bool
}

const itemVersion = 1

// ownerUnknown reports an item spooled before the bucket owner was stored with it.
func (it SpoolItem) ownerUnknown() bool { return it.BucketOwner == nil }

// Location returns where the recording is (or will be) stored.
func (it SpoolItem) Location() Location {
	return Location{Region: it.Region, Bucket: it.Bucket, Key: it.Key}
}

// callIDPattern is common.json#/$defs/CallId. Spool file names are built from call
// ids, so nothing else is accepted.
var callIDPattern = regexp.MustCompile(`^call_[0-9A-HJKMNP-TV-Z]{26}$`)

// Errors returned when starting a recording.
var (
	ErrInvalidCallID   = errors.New("recording: invalid call id")
	ErrNoDestination   = errors.New("recording: consumer has no recording bucket")
	ErrAlreadyStarted  = errors.New("recording: already recording this call")
	ErrRecorderClosed  = errors.New("recording: recorder closed")
	errInvalidMetadata = errors.New("recording: invalid metadata")
)

func (m Meta) validate() error {
	switch {
	case !callIDPattern.MatchString(m.CallID):
		return fmt.Errorf("%w: %q", ErrInvalidCallID, m.CallID)
	case m.Bucket == "" || m.Region == "":
		return ErrNoDestination
	case !m.Consumer.Valid():
		return fmt.Errorf("recording: invalid consumer %q", m.Consumer)
	case !m.Direction.Valid():
		return fmt.Errorf("recording: invalid direction %q", m.Direction)
	}
	return nil
}

func (it SpoolItem) validate() error {
	if it.Version != itemVersion || !callIDPattern.MatchString(it.CallID) || it.Bucket == "" ||
		it.Region == "" || it.Key == "" || it.EventID == "" || it.StartedAt.IsZero() ||
		(it.State != StateRecording && it.State != StateClosed && it.State != StateUploaded && it.State != StateFailed) {
		return errInvalidMetadata
	}
	return nil
}

// ObjectKey returns the object key for a recording: the prefix, then
// yyyy/mm/dd/<call_id>.wav with the start date in UTC. A slash is inserted after a
// non-empty prefix that does not end with one.
func ObjectKey(prefix, callID string, startedAt time.Time) string {
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return prefix + startedAt.UTC().Format("2006/01/02") + "/" + callID + ".wav"
}

// FailedCallback builds the recording callback with status failed for an item that never
// reached the Uploader (Enqueue failed): it carries the item's stored event_id, so a
// consumer that also gets a later callback for the same recording drops it as a
// duplicate.
func (it SpoolItem) FailedCallback(reason callbacks.RecordingFailureReason, occurredAt time.Time) *callbacks.Recording {
	it.State, it.FailureReason = StateFailed, reason
	return it.callback(occurredAt)
}

// callback builds the recording callback for an uploaded or failed item.
func (it SpoolItem) callback(occurredAt time.Time) *callbacks.Recording {
	if it.State == StateFailed {
		return &callbacks.Recording{
			Envelope: callbacks.Envelope{
				EventID:    it.EventID,
				CallID:     it.CallID,
				Consumer:   it.Consumer,
				Direction:  it.Direction,
				OccurredAt: callbacks.At(occurredAt),
				ClientRef:  it.ClientRef,
			},
			Recording: callbacks.RecordingInfo{
				Status:        callbacks.RecordingFailed,
				FailureReason: it.FailureReason,
				Bucket:        it.Bucket,
				Key:           it.Key,
				Region:        it.Region,
				ContentType:   ContentType,
				Format:        callbacks.StereoWAV(),
				StartedAt:     callbacks.At(it.StartedAt),
			},
		}
	}
	return &callbacks.Recording{
		Envelope: callbacks.Envelope{
			EventID:    it.EventID,
			CallID:     it.CallID,
			Consumer:   it.Consumer,
			Direction:  it.Direction,
			OccurredAt: callbacks.At(occurredAt),
			ClientRef:  it.ClientRef,
		},
		Recording: callbacks.RecordingInfo{
			Status:      callbacks.RecordingUploaded,
			Bucket:      it.Bucket,
			Key:         it.Key,
			Region:      it.Region,
			ContentType: ContentType,
			Format:      callbacks.StereoWAV(),
			DurationMS:  it.DurationMS,
			SizeBytes:   it.SizeBytes,
			SHA256:      it.SHA256,
			StartedAt:   callbacks.At(it.StartedAt),
			EndedAt:     callbacks.At(it.EndedAt),
			Truncated:   it.Truncated,
		},
	}
}
