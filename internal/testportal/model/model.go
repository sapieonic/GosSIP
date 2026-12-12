// Package model holds the types and interfaces shared by the test portal's packages (the
// seams of docs/test-portal-design.md §5). It has no logic beyond redaction and copying.
package model

import (
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
)

// MediaMode is what the portal does with the media WebSocket of a call.
type MediaMode string

// Media modes (§4.7).
const (
	ModeEcho    MediaMode = "echo"
	ModeTone    MediaMode = "tone"
	ModeSilence MediaMode = "silence"
	ModeClip    MediaMode = "clip"
	ModeBrowser MediaMode = "browser"
)

// Modes lists every media mode in display order.
var Modes = []MediaMode{ModeEcho, ModeTone, ModeSilence, ModeClip, ModeBrowser}

// Valid reports whether m is one of the known modes.
func (m MediaMode) Valid() bool { return slices.Contains(Modes, m) }

// EventKind says where an event came from.
type EventKind string

// Event kinds.
const (
	EventControl  EventKind = "control"  // a control API exchange (request and response)
	EventCallback EventKind = "callback" // a signed callback from the edge
	EventOffer    EventKind = "offer"    // an inbound offer and the portal's answer
	EventWS       EventKind = "ws"       // a media WebSocket frame or socket event
	EventAction   EventKind = "action"   // a tester action in the UI
	EventSync     EventKind = "sync"     // the boot-id loop and re-push
	EventNote     EventKind = "note"     // anything else worth showing in a timeline
)

// SigResult is the verdict on a signed delivery, shown on every event (§4.5).
type SigResult string

// Signature results. SigNone is for events that are not signed deliveries.
const (
	SigNone     SigResult = ""
	SigValid    SigResult = "valid"
	SigInvalid  SigResult = "invalid"
	SigStale    SigResult = "stale"
	SigReplayed SigResult = "replayed"
)

// Event is one timeline entry.
type Event struct {
	Seq        uint64 // store-assigned, global
	At         time.Time
	CallID     string // "" for events without a call (sync)
	Kind       EventKind
	Name       string // e.g. "POST /v1/calls", "hangup", "start", "mark", "media.mode"
	Summary    string // one line for the timeline
	Sig        SigResult
	SigDetail  string // signing.Kind when not valid
	HTTPStatus int
	Trusted    bool            // false for unverified deliveries
	Violations []string        // contract violations, if any
	Raw        json.RawMessage // redacted, ≤ 64 KiB
}

// Final holds the end-of-call fields of a hangup or inbound-status callback.
type Final struct {
	Status, EndedBy, StopReason string
	Reason                      *string
	SIPStatus, Q850             *int
	Answered                    bool
	RingMS, TalkMS, DurationS   int
	EndedAt                     time.Time
}

// WSSummary sums up the media WebSocket(s) of one call.
type WSSummary struct {
	Sockets, Resumed            int
	Counts                      map[string]int // per event, in and out ("in:media", "out:mark")
	FirstAt, LastAt             time.Time
	MediaBytesIn, MediaBytesOut int64
	SeqGaps, TSRegressions      int64
	Invalid, Violations, Drops  int
	CloseCode                   int
	CloseReason                 string
	PreviousStreamID            string // from a resumed start (ADR 0027)
	StopReason                  string // stop.reason
}

// RecordingInfo comes from the recording callback.
type RecordingInfo struct {
	Status, FailureReason string
	DurationMS, SizeBytes int64
	Truncated             bool
	At                    time.Time
}

// Call directions as the edge writes them.
const (
	DirectionOutbound = "outbound"
	DirectionInbound  = "inbound"
)

// CallView is what the portal knows about one call.
type CallView struct {
	ID, Direction, To, From, TrunkID, DID, ClientRef string
	EdgeState                                        string // from GET /v1/calls/{id}; never invented
	EdgeStateAt                                      time.Time
	Mode                                             MediaMode
	ClipID                                           string
	CreatedAt                                        time.Time
	Final                                            *Final // from hangup / inbound-status, else nil
	WS                                               WSSummary
	Recording                                        *RecordingInfo
	CheckRunID                                       string
	DroppedEvents                                    int
	// TraceID is the call's trace id (32 hex digits), for the trace link: the dial's
	// X-Gossip-Trace-Id (or the traceparent the portal sent), or the trace id of the
	// inbound offer's traceparent. "" when unknown.
	TraceID string
	// EdgeGone: GET /v1/calls/{id} answered 404 not_found, so the edge no longer knows the
	// call (it restarted). The call is no longer live and is not polled again, but no Final
	// is invented: a late callback still fills it.
	EdgeGone bool
	// EdgeStateFinal: EdgeState was asked for once more after the final event, so it shows
	// the edge's ended state rather than the last one seen while the call was live.
	EdgeStateFinal bool
}

// Live reports whether the call has no final event yet and the edge still knows it.
func (c CallView) Live() bool { return c.Final == nil && !c.EdgeGone }

// Clone returns a deep copy of c, so a copy handed out by a store shares no memory with it.
func (c CallView) Clone() CallView {
	if c.Final != nil {
		f := *c.Final
		f.Reason = clonePtr(f.Reason)
		f.SIPStatus = clonePtr(f.SIPStatus)
		f.Q850 = clonePtr(f.Q850)
		c.Final = &f
	}
	if c.Recording != nil {
		r := *c.Recording
		c.Recording = &r
	}
	c.WS.Counts = maps.Clone(c.WS.Counts)
	return c
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// Clone returns a copy of e that shares no memory with it.
func (e Event) Clone() Event {
	e.Violations = slices.Clone(e.Violations)
	e.Raw = slices.Clone(e.Raw)
	return e
}

// DID policy actions (§4.6).
const (
	PolicyStream   = "stream"
	PolicyReject   = "reject"
	PolicyNoAnswer = "no_answer"
	PolicyInvalid  = "invalid"
)

// DIDPolicy is how the portal answers offers for one DID.
type DIDPolicy struct {
	Action       string // stream, reject, no_answer, invalid
	Mode         MediaMode
	ClipID       string
	RejectStatus int
	Record       bool
	MaxDurationS int
}

// OfferDecision is the portal's answer to one inbound offer.
type OfferDecision struct {
	Status int    // HTTP status to answer; 0 with Hold
	Body   []byte // exact JSON answered
	Hold   bool
	Note   string
}

// Store is implemented by store.Memory (WP4) and by FakeStore. Safe for concurrent use.
// Values returned share no memory with the store.
type Store interface {
	AppendEvent(e Event) Event // assigns Seq, redacts nothing (callers pass redacted data)
	AppendUnverified(e Event) Event
	UpdateCall(id string, f func(*CallView)) // creates when absent
	Call(id string) (CallView, []Event, bool)
	Calls(liveOnly bool, limit int) []CallView // newest first; limit ≤ 0 means all
	Unverified(callID string) []Event          // "" for all
	DesiredTrunks() []DesiredTrunk
	PutDesiredTrunk(t DesiredTrunk) error
	DeleteDesiredTrunk(id string)
	DesiredDIDs() []DesiredDID
	PutDesiredDID(d DesiredDID) error
	DeleteDesiredDID(number string)
	DIDPolicy(number string) (DIDPolicy, bool)
	SetDIDPolicy(number string, p DIDPolicy)
	// Record writes one record of kind ("audit", "check_run") to the JSONL sink, if any
	// (§4.10). data must already be redacted.
	Record(kind string, data any)
}

// DesiredTrunk is a trunk the portal pushes to the edge (and re-pushes on a new boot id).
type DesiredTrunk struct {
	ID   string
	Body api.TrunkPutRequest // password held here, in memory only (never restored, so always at hand)
}

// DesiredDID is a DID the portal pushes to the edge.
type DesiredDID struct {
	Number string
	Body   api.DidPutRequest
}
