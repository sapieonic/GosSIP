package session

import (
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

// RecordingStatus is the state of a call's recording (common.json RecordingStatus).
type RecordingStatus string

// Recording states.
const (
	RecordingRequested RecordingStatus = "requested"
	RecordingRecording RecordingStatus = "recording"
	RecordingUploading RecordingStatus = "uploading"
	RecordingUploaded  RecordingStatus = "uploaded"
	RecordingFailed    RecordingStatus = "failed"
)

// RecordingView is a call's recording as GET and POST /v1/calls/{id}/recording show it.
type RecordingView struct {
	CallID      string
	Status      RecordingStatus
	RequestedAt time.Time
	StartedAt   time.Time // zero until recording started
	EndedAt     time.Time // zero until the recording closed
	// DurationMS is valid when HasDuration (after the recording closed).
	DurationMS  int64
	HasDuration bool
	// Bucket, Region and Key are set once the object is uploaded.
	Bucket, Region, Key string
}

// CallView is a read-only snapshot of a call (the Call schema of api/openapi.yaml). Zero
// values stand for null.
type CallView struct {
	ID        string
	Consumer  core.ConsumerID
	Direction core.Direction
	State     core.CallState
	To, From  string
	DID       string // inbound only
	TrunkID   string
	SIPCallID string
	Codec     string // "pcma" or "pcmu"; "" until answered

	// SIPStatus is the final non-2xx status of the INVITE, 0 for null.
	SIPStatus int
	// Q850 is the cause received from the trunk, valid when HasQ850.
	Q850    int
	HasQ850 bool

	// Status, Reason and EndedBy are set when the call has ended (State ended).
	Status   core.Status
	Reason   core.Reason
	EndedBy  core.EndedBy
	Answered bool

	ClientRef *string
	Record    bool
	Recording *RecordingView

	CreatedAt, RingingAt, AnsweredAt, EndedAt time.Time
}

// Ended reports whether the call has ended.
func (v CallView) Ended() bool { return v.State == core.StateEnded }

// RingMS is the time from creation to answer, or to the end when not answered; ok is false
// while it is not known yet (live and unanswered).
func (v CallView) RingMS() (ms int64, ok bool) {
	switch {
	case !v.AnsweredAt.IsZero():
		return millis(v.AnsweredAt.Sub(v.CreatedAt)), true
	case !v.EndedAt.IsZero() && v.Ended():
		return millis(v.EndedAt.Sub(v.CreatedAt)), true
	}
	return 0, false
}

// TalkMS is the time from answer to the end (0 when not answered); ok is false until the
// call has ended.
func (v CallView) TalkMS() (ms int64, ok bool) {
	if !v.Ended() {
		return 0, false
	}
	if v.AnsweredAt.IsZero() || v.EndedAt.Before(v.AnsweredAt) {
		return 0, true
	}
	return millis(v.EndedAt.Sub(v.AnsweredAt)), true
}

// DurationS is the talk time in whole seconds, rounded up; ok is false until the call has
// ended.
func (v CallView) DurationS() (s int64, ok bool) {
	ms, ok := v.TalkMS()
	if !ok {
		return 0, false
	}
	return (ms + 999) / 1000, true
}

func millis(d time.Duration) int64 {
	if d < 0 {
		return 0
	}
	return d.Milliseconds()
}

func (v CallView) clone() CallView {
	if v.Recording != nil {
		r := *v.Recording
		v.Recording = &r
	}
	if v.ClientRef != nil {
		s := *v.ClientRef
		v.ClientRef = &s
	}
	return v
}

// DrainStatus describes drain mode (the DrainStatus schema).
type DrainStatus struct {
	StartedAt   time.Time
	DeadlineAt  time.Time
	ActiveCalls int
}
