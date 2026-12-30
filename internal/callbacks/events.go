package callbacks

import (
	"encoding/json"

	"github.com/sapieonic/gossip/internal/core"
)

// EventName is the value of a callback's "event" field and X-Gossip-Event header.
type EventName string

// Event names (callback-envelope.json, and callback-edge-started.json).
const (
	EventRinging       EventName = "ringing"
	EventAnswer        EventName = "answer"
	EventHangup        EventName = "hangup"
	EventRecording     EventName = "recording"
	EventInboundOffer  EventName = "inbound-offer"
	EventInboundStatus EventName = "inbound-status"
	EventEdgeStarted   EventName = "edge-started"
)

// Envelope holds the fields every callback of a call carries (callback-envelope.json). Event,
// EventID and Sequence are filled by the Dispatcher (or the OfferClient); Direction is
// filled for events that only exist in one direction.
type Envelope struct {
	Event      EventName       `json:"event"`
	EventID    string          `json:"event_id"`
	Sequence   int64           `json:"sequence"`
	CallID     string          `json:"call_id"`
	Consumer   core.ConsumerID `json:"consumer"`
	Direction  core.Direction  `json:"direction"`
	OccurredAt Timestamp       `json:"occurred_at"`
	// ClientRef is echoed from the dial request or offer answer; nil encodes as null.
	ClientRef *string `json:"client_ref"`
}

// Header returns the envelope itself, so every event type embedding it exposes it.
func (e *Envelope) Header() *Envelope { return e }

// Leg identifies the SIP side of a call.
type Leg struct {
	To        string `json:"to"`
	From      string `json:"from"`
	TrunkID   string `json:"trunk_id"`
	SIPCallID string `json:"sip_call_id"`
}

// Timings are the wall-clock milestones of a call (common.json#/$defs/Timings). Zero
// values encode as null.
type Timings struct {
	CreatedAt  Timestamp `json:"created_at"`
	RingingAt  Timestamp `json:"ringing_at"`
	AnsweredAt Timestamp `json:"answered_at"`
	EndedAt    Timestamp `json:"ended_at"`
}

// Outcome holds the end-of-call fields shared by hangup and inbound-status.
type Outcome struct {
	Status core.Status `json:"status"`
	// Reason is core.ReasonNone (encoded as null) for a plain outcome.
	Reason core.Reason `json:"reason"`
	// SIPStatus is the final non-2xx SIP status; 0 encodes as null.
	SIPStatus int `json:"sip_status"`
	// Q850 is the received Q.850 cause; nil encodes as null.
	Q850             *int         `json:"q850"`
	EndedBy          core.EndedBy `json:"ended_by"`
	Answered         bool         `json:"answered"`
	DurationS        int64        `json:"duration_s"`
	RingMS           int64        `json:"ring_ms"`
	TalkMS           int64        `json:"talk_ms"`
	Timings          Timings      `json:"timings"`
	RecordingPending bool         `json:"recording_pending"`
}

// Payload is anything the encoder can serialise: every callback event, of a call or of the
// edge itself, and the inbound offer.
type Payload interface {
	// Name is the event name.
	Name() EventName
	// normalise fills the fields that are fixed by the event type.
	normalise()
}

// CallPayload is a Payload about one call: it carries the per-call envelope.
type CallPayload interface {
	Payload
	// Header gives access to the envelope.
	Header() *Envelope
}

// Event is a call's callback the Dispatcher delivers with Emit: ringing, answer, hangup,
// recording or inbound-status. The inbound offer is a CallPayload but not an Event; it goes
// through the OfferClient. EdgeStarted belongs to no call; it goes through Announce.
type Event interface {
	CallPayload
	queued()
}

// EdgeStarted tells a consumer that an edge process has started and serves its control API
// (callback-edge-started.json, ADR 0044). It is about the edge, not about a call, so it has
// no call id, sequence, direction or client_ref.
type EdgeStarted struct {
	Event      EventName       `json:"event"`
	EventID    string          `json:"event_id"`
	Consumer   core.ConsumerID `json:"consumer"`
	OccurredAt Timestamp       `json:"occurred_at"`
	BootID     string          `json:"boot_id"`
}

// Ringing is the outbound ringing callback (callback-ringing.json).
type Ringing struct {
	Envelope
	Leg
	// SIPStatus is 180 or 183.
	SIPStatus int `json:"sip_status"`
}

// Answer is the outbound answer callback (callback-answer.json).
type Answer struct {
	Envelope
	Leg
	// Codec is "pcma" or "pcmu".
	Codec      string    `json:"codec"`
	AnsweredAt Timestamp `json:"answered_at"`
	RingMS     int64     `json:"ring_ms"`
}

// Hangup is the outbound end-of-call callback (callback-hangup.json).
type Hangup struct {
	Envelope
	Leg
	Outcome
}

// Recording is the recording callback (callback-recording.json): uploaded, or failed
// when the edge gave up on the recording. Direction must be set by the caller.
type Recording struct {
	Envelope
	Recording RecordingInfo `json:"recording"`
}

// Recording callback statuses.
const (
	RecordingUploaded = "uploaded"
	RecordingFailed   = "failed"
)

// RecordingFailureReason says why a recording was given up (recording.failure_reason).
type RecordingFailureReason string

// Recording failure reasons.
const (
	// RecordingUploadGaveUp: the object store refused every upload until the maximum
	// spool age.
	RecordingUploadGaveUp RecordingFailureReason = "upload_gave_up"
	// RecordingAudioLost: the audio file could not be completed or vanished.
	RecordingAudioLost RecordingFailureReason = "audio_lost"
	// RecordingSpoolError: the recording could not be queued for upload.
	RecordingSpoolError RecordingFailureReason = "spool_error"
)

// RecordingInfo describes a recording. Status (RecordingUploaded), ContentType and Format
// are filled with the v1 values when left empty. A failed recording (Status
// RecordingFailed, with FailureReason) is encoded without duration_ms, size_bytes, sha256
// and ended_at.
type RecordingInfo struct {
	Status string `json:"status"`
	// FailureReason is set only with Status RecordingFailed.
	FailureReason RecordingFailureReason `json:"failure_reason,omitempty"`
	Bucket        string                 `json:"bucket"`
	Key           string                 `json:"key"`
	Region        string                 `json:"region"`
	ContentType   string                 `json:"content_type"`
	Format        RecordingFormat        `json:"format"`
	DurationMS    int64                  `json:"duration_ms"`
	SizeBytes     int64                  `json:"size_bytes"`
	SHA256        string                 `json:"sha256"`
	StartedAt     Timestamp              `json:"started_at"`
	EndedAt       Timestamp              `json:"ended_at"`
	// Truncated is true when the edge stopped writing the audio early because of a spool
	// write error: the object holds only the audio up to that point (status uploaded only).
	Truncated bool `json:"truncated"`
}

// MarshalJSON leaves out the fields of an uploaded object from a failed recording.
func (r RecordingInfo) MarshalJSON() ([]byte, error) {
	type plain RecordingInfo
	if r.Status != RecordingFailed {
		return json.Marshal(plain(r))
	}
	return json.Marshal(struct {
		Status        string                 `json:"status"`
		FailureReason RecordingFailureReason `json:"failure_reason"`
		Bucket        string                 `json:"bucket"`
		Key           string                 `json:"key"`
		Region        string                 `json:"region"`
		ContentType   string                 `json:"content_type"`
		Format        RecordingFormat        `json:"format"`
		StartedAt     Timestamp              `json:"started_at"`
	}{r.Status, r.FailureReason, r.Bucket, r.Key, r.Region, r.ContentType, r.Format, r.StartedAt})
}

// RecordingFormat is common.json#/$defs/RecordingFormat.
type RecordingFormat struct {
	Container  string   `json:"container"`
	Encoding   string   `json:"encoding"`
	SampleRate int      `json:"sample_rate"`
	Channels   int      `json:"channels"`
	ChannelMap []string `json:"channel_map"`
}

// StereoWAV is the v1 recording format: stereo WAV, PCM s16le, 8 kHz, channel 0 the
// trunk and channel 1 the consumer.
func StereoWAV() RecordingFormat {
	return RecordingFormat{
		Container: "wav", Encoding: "pcm_s16le", SampleRate: 8000, Channels: 2,
		ChannelMap: []string{"trunk", "consumer"},
	}
}

// InboundStatus is the inbound end-of-call callback (callback-inbound-status.json).
type InboundStatus struct {
	Envelope
	DID string `json:"did"`
	Leg
	Outcome
	Offer OfferSummary `json:"offer"`
}

// OfferAction is the consumer's answer to an inbound offer.
type OfferAction string

// Offer actions (inbound-offer-response.json).
const (
	ActionStream OfferAction = "stream"
	ActionReject OfferAction = "reject"
)

// OfferSummary is the "offer" object of inbound-status. Nil fields encode as null.
type OfferSummary struct {
	Action     *OfferAction `json:"action"`
	HTTPStatus *int         `json:"http_status"`
	ResponseMS *int64       `json:"response_ms"`
}

// InboundOffer is the request-response inbound offer (callback-inbound-offer.json).
type InboundOffer struct {
	Envelope
	DID string `json:"did"`
	Leg
	OfferDeadlineAt Timestamp `json:"offer_deadline_at"`
}

// Name implements Payload.
func (*Ringing) Name() EventName { return EventRinging }

// Name implements Payload.
func (*Answer) Name() EventName { return EventAnswer }

// Name implements Payload.
func (*Hangup) Name() EventName { return EventHangup }

// Name implements Payload.
func (*Recording) Name() EventName { return EventRecording }

// Name implements Payload.
func (*InboundStatus) Name() EventName { return EventInboundStatus }

// Name implements Payload.
func (*InboundOffer) Name() EventName { return EventInboundOffer }

// Name implements Payload.
func (*EdgeStarted) Name() EventName { return EventEdgeStarted }

func (e *Ringing) normalise() { e.Event, e.Direction = EventRinging, core.DirectionOutbound }
func (e *Answer) normalise()  { e.Event, e.Direction = EventAnswer, core.DirectionOutbound }
func (e *Hangup) normalise()  { e.Event, e.Direction = EventHangup, core.DirectionOutbound }
func (e *InboundStatus) normalise() {
	e.Event, e.Direction = EventInboundStatus, core.DirectionInbound
}
func (e *InboundOffer) normalise() {
	e.Event, e.Direction = EventInboundOffer, core.DirectionInbound
}
func (e *EdgeStarted) normalise() { e.Event = EventEdgeStarted }
func (e *Recording) normalise() {
	e.Event = EventRecording
	r := &e.Recording
	if r.Status == "" {
		r.Status = RecordingUploaded
	}
	if r.ContentType == "" {
		r.ContentType = "audio/wav"
	}
	if r.Format.Container == "" {
		r.Format = StereoWAV()
	}
}

func (*Ringing) queued()       {}
func (*Answer) queued()        {}
func (*Hangup) queued()        {}
func (*Recording) queued()     {}
func (*InboundStatus) queued() {}

// Compile-time checks.
var (
	_ Event       = (*Ringing)(nil)
	_ Event       = (*Answer)(nil)
	_ Event       = (*Hangup)(nil)
	_ Event       = (*Recording)(nil)
	_ Event       = (*InboundStatus)(nil)
	_ CallPayload = (*InboundOffer)(nil)
	_ Payload     = (*EdgeStarted)(nil)
)
