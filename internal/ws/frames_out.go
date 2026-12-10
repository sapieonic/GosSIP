package ws

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"unicode/utf8"

	"github.com/sapieonic/gossip/internal/core"
)

// Media format constants (api/schemas/common.json#/$defs/MediaFormat).
const (
	// FrameBytes is the size of one 20 ms A-law frame sent by the edge.
	FrameBytes = 160
	// FrameMS is the media time covered by one frame.
	FrameMS = 20
	// MaxConsumerPayload is the largest decoded payload of a consumer media frame (2 s).
	MaxConsumerPayload = 16000
	// MaxMarkName is the longest mark name, in characters.
	MaxMarkName = 256
	// MaxDTMFDuration is the largest dtmf duration_ms.
	MaxDTMFDuration = 8191
)

// OutFrame is a frame the edge sends to the consumer: *Start, *Media, *DTMF, *MarkEcho or
// *Stop (values are accepted too). The Conn assigns sequence and timestamp.
type OutFrame interface{ outFrame() }

// Codec is the codec agreed with the trunk, reported in the start frame.
type Codec string

// Codecs.
const (
	CodecPCMA Codec = "pcma"
	CodecPCMU Codec = "pcmu"
)

// Start is the first frame on every socket (ws-start.json). Its sequence is always 1. Its
// timestamp is 0 on the first socket of a call; on a resumed socket (Resumed set, after the
// previous socket dropped and the edge reconnected) it is MediaTimeMS, the call's media time
// at the moment the new socket starts, and the socket's media clock continues from there.
type Start struct {
	StreamID     string            // str_<ULID>
	CallID       string            // call_<ULID>
	Consumer     string            // consumer id
	Direction    core.Direction    // outbound or inbound
	From, To     string            // party numbers
	DID          *string           // inbound DID; nil for outbound (sent as null)
	TrunkID      string            // consumer-chosen trunk id
	ClientRef    *string           // nil is sent as null
	Codec        Codec             // pcma or pcmu
	StreamParams map[string]string // nil is sent as {}
	Record       bool
	// Resumed marks the start of a socket that replaces one that dropped mid-call (same
	// call_id, new stream_id). PreviousStreamID is then the stream_id of the socket that
	// dropped, and MediaTimeMS the media time the new socket starts at. All three are zero
	// on the first socket of a call (and resumed/previous_stream_id are left out of the
	// frame).
	Resumed          bool
	PreviousStreamID string
	MediaTimeMS      int64
}

// Media is 20 ms of A-law audio from the trunk (ws-media.json#/$defs/from_edge). Payload
// must be exactly FrameBytes long. Each media frame advances the media clock by 20 ms.
type Media struct {
	Payload []byte
}

// DTMF is one digit received from the trunk (ws-dtmf.json).
type DTMF struct {
	Digit      string // 0-9, *, #, A-D
	DurationMS int    // 0..8191
	// BeganAt is the media time (ms since start) at which the digit began. If nil, it is the
	// current media time minus DurationMS (the frame is sent when the event ends).
	BeganAt *int64
}

// MarkEcho echoes a consumer mark (ws-mark.json#/$defs/from_edge).
type MarkEcho struct {
	Name    string
	Cleared bool
	// At is the media time (ms since start) when the audio before the mark was played or the
	// clear was processed. If nil, the current media time of the socket is used.
	At *int64
}

// StopReason is the reason in a stop frame (ws-stop.json).
type StopReason string

// Stop reasons.
const (
	StopRemoteHangup   StopReason = "remote_hangup"
	StopConsumerHangup StopReason = "consumer_hangup"
	StopMaxDuration    StopReason = "max_duration"
	StopMediaTimeout   StopReason = "media_timeout"
	StopSystemShutdown StopReason = "system_shutdown"
	StopHandoff        StopReason = "handoff"
	// The call's own ending, matching the hangup or inbound-status reason.
	StopRingTimeout        StopReason = "ring_timeout"
	StopSessionExpired     StopReason = "session_expired"
	StopStreamLost         StopReason = "stream_lost"
	StopStreamUnavailable  StopReason = "stream_unavailable"
	StopTransportError     StopReason = "transport_error"
	StopMediaNotAcceptable StopReason = "media_not_acceptable"
	StopFallbackPlayed     StopReason = "fallback_played"
	StopInternalError      StopReason = "internal_error"
)

// stopReasons are the contract values (ws-stop.json).
var stopReasons = []StopReason{
	StopRemoteHangup, StopConsumerHangup, StopMaxDuration, StopMediaTimeout, StopSystemShutdown, StopHandoff,
	StopRingTimeout, StopSessionExpired, StopStreamLost, StopStreamUnavailable, StopTransportError,
	StopMediaNotAcceptable, StopFallbackPlayed, StopInternalError,
}

// Valid reports whether r is a contract value.
func (r StopReason) Valid() bool { return slices.Contains(stopReasons, r) }

// Stop is the last frame on the socket (ws-stop.json). Send it with Conn.Stop.
type Stop struct {
	Reason StopReason
}

func (Start) outFrame()    {}
func (Media) outFrame()    {}
func (DTMF) outFrame()     {}
func (MarkEcho) outFrame() {}
func (Stop) outFrame()     {}

// Wire forms. Field order follows the schemas; it is cosmetic.
type (
	mediaFormatWire struct {
		Encoding   string `json:"encoding"`
		SampleRate int    `json:"sample_rate"`
		Channels   int    `json:"channels"`
		FrameMS    int    `json:"frame_ms"`
	}
	startWire struct {
		Event        string            `json:"event"`
		Sequence     int64             `json:"sequence"`
		Timestamp    int64             `json:"timestamp"`
		StreamID     string            `json:"stream_id"`
		CallID       string            `json:"call_id"`
		Consumer     string            `json:"consumer"`
		Direction    core.Direction    `json:"direction"`
		From         string            `json:"from"`
		To           string            `json:"to"`
		DID          *string           `json:"did"`
		TrunkID      string            `json:"trunk_id"`
		ClientRef    *string           `json:"client_ref"`
		Codec        Codec             `json:"codec"`
		MediaFormat  mediaFormatWire   `json:"media_format"`
		StreamParams map[string]string `json:"stream_params"`
		Record       bool              `json:"record"`
		Resumed      bool              `json:"resumed,omitempty"`
		PreviousID   string            `json:"previous_stream_id,omitempty"`
	}
	mediaOutWire struct {
		Event     string `json:"event"`
		Sequence  int64  `json:"sequence"`
		Timestamp int64  `json:"timestamp"`
		Payload   string `json:"payload"`
	}
	dtmfWire struct {
		Event      string `json:"event"`
		Sequence   int64  `json:"sequence"`
		Timestamp  int64  `json:"timestamp"`
		Digit      string `json:"digit"`
		DurationMS int    `json:"duration_ms"`
	}
	markOutWire struct {
		Event     string `json:"event"`
		Sequence  int64  `json:"sequence"`
		Timestamp int64  `json:"timestamp"`
		Name      string `json:"name"`
		Cleared   bool   `json:"cleared"`
	}
	stopWire struct {
		Event     string     `json:"event"`
		Sequence  int64      `json:"sequence"`
		Timestamp int64      `json:"timestamp"`
		Reason    StopReason `json:"reason"`
	}
)

var alawFormat = mediaFormatWire{Encoding: "audio/x-alaw", SampleRate: 8000, Channels: 1, FrameMS: FrameMS}

// deref turns value frames into pointer frames so callers may pass either.
func deref(f OutFrame) OutFrame {
	switch v := f.(type) {
	case Start:
		return &v
	case Media:
		return &v
	case DTMF:
		return &v
	case MarkEcho:
		return &v
	case Stop:
		return &v
	}
	return f
}

// CheckOutFrame reports whether f can be encoded: the fields the edge controls are within
// their contract ranges. Identifier formats in Start are the caller's responsibility.
func CheckOutFrame(f OutFrame) error {
	switch v := deref(f).(type) {
	case *Start:
		if v == nil {
			return errors.New("ws: nil start frame")
		}
		if !v.Direction.Valid() {
			return fmt.Errorf("ws: start: invalid direction %q", v.Direction)
		}
		if v.Codec != CodecPCMA && v.Codec != CodecPCMU {
			return fmt.Errorf("ws: start: invalid codec %q", v.Codec)
		}
		if v.Resumed != (v.PreviousStreamID != "") {
			return errors.New("ws: start: previous_stream_id is required exactly when resumed")
		}
		if v.MediaTimeMS < 0 || (!v.Resumed && v.MediaTimeMS != 0) {
			return errors.New("ws: start: media time must be 0, or >= 0 when resumed")
		}
	case *Media:
		if v == nil || len(v.Payload) != FrameBytes {
			return fmt.Errorf("ws: media payload must be %d bytes", FrameBytes)
		}
	case *DTMF:
		if v == nil || !validDigit(v.Digit) {
			return errors.New("ws: dtmf: invalid digit")
		}
		if v.DurationMS < 0 || v.DurationMS > MaxDTMFDuration {
			return fmt.Errorf("ws: dtmf: duration_ms %d out of range", v.DurationMS)
		}
		if v.BeganAt != nil && *v.BeganAt < 0 {
			return errors.New("ws: dtmf: negative timestamp")
		}
	case *MarkEcho:
		if v == nil || !validMarkName(v.Name) {
			return errors.New("ws: mark: name must be 1 to 256 characters")
		}
		if v.At != nil && *v.At < 0 {
			return errors.New("ws: mark: negative timestamp")
		}
	case *Stop:
		if v == nil || !v.Reason.Valid() {
			return errors.New("ws: stop: invalid reason")
		}
	default:
		return fmt.Errorf("ws: unknown frame type %T", f)
	}
	return nil
}

func validDigit(d string) bool {
	if len(d) != 1 {
		return false
	}
	c := d[0]
	return (c >= '0' && c <= '9') || c == '*' || c == '#' || (c >= 'A' && c <= 'D')
}

func validMarkName(n string) bool {
	l := utf8.RuneCountInString(n)
	return l >= 1 && l <= MaxMarkName
}

// EncodeEdgeFrame encodes an edge → consumer frame with the given sequence and timestamp.
// A start frame is always encoded with sequence 1 and timestamp MediaTimeMS (0 unless
// resumed), whatever is passed.
func EncodeEdgeFrame(f OutFrame, seq, ts int64) ([]byte, error) {
	if err := CheckOutFrame(f); err != nil {
		return nil, err
	}
	switch v := deref(f).(type) {
	case *Start:
		params := v.StreamParams
		if params == nil {
			params = map[string]string{}
		}
		return json.Marshal(startWire{
			Event: "start", Sequence: 1, Timestamp: v.MediaTimeMS,
			StreamID: v.StreamID, CallID: v.CallID, Consumer: v.Consumer, Direction: v.Direction,
			From: v.From, To: v.To, DID: v.DID, TrunkID: v.TrunkID, ClientRef: v.ClientRef,
			Codec: v.Codec, MediaFormat: alawFormat, StreamParams: params, Record: v.Record,
			Resumed: v.Resumed, PreviousID: v.PreviousStreamID,
		})
	case *Media:
		return json.Marshal(mediaOutWire{Event: "media", Sequence: seq, Timestamp: ts,
			Payload: base64.StdEncoding.EncodeToString(v.Payload)})
	case *DTMF:
		return json.Marshal(dtmfWire{Event: "dtmf", Sequence: seq, Timestamp: ts, Digit: v.Digit, DurationMS: v.DurationMS})
	case *MarkEcho:
		return json.Marshal(markOutWire{Event: "mark", Sequence: seq, Timestamp: ts, Name: v.Name, Cleared: v.Cleared})
	case *Stop:
		return json.Marshal(stopWire{Event: "stop", Sequence: seq, Timestamp: ts, Reason: v.Reason})
	}
	return nil, fmt.Errorf("ws: unknown frame type %T", f) // unreachable: CheckOutFrame rejects it
}

// EdgeFrame is a decoded edge → consumer frame, as a consumer (or a test) sees it.
type EdgeFrame struct {
	Sequence  int64
	Timestamp int64
	Frame     OutFrame // *Start, *Media, *DTMF (BeganAt set), *MarkEcho or *Stop
}

// DecodeEdgeFrame decodes an edge → consumer frame the way a consumer should: unknown fields
// are ignored (the edge's frames are an open schema). An unknown event is an error. It is
// meant for the fake consumer, the conformance suite and tests.
func DecodeEdgeFrame(data []byte) (EdgeFrame, error) {
	var head struct {
		Event     string `json:"event"`
		Sequence  int64  `json:"sequence"`
		Timestamp int64  `json:"timestamp"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return EdgeFrame{}, invalid(InvalidJSON, err.Error())
	}
	out := EdgeFrame{Sequence: head.Sequence, Timestamp: head.Timestamp}
	var err error
	switch head.Event {
	case "start":
		var w startWire
		err = json.Unmarshal(data, &w)
		st := &Start{StreamID: w.StreamID, CallID: w.CallID, Consumer: w.Consumer, Direction: w.Direction,
			From: w.From, To: w.To, DID: w.DID, TrunkID: w.TrunkID, ClientRef: w.ClientRef, Codec: w.Codec,
			StreamParams: w.StreamParams, Record: w.Record,
			Resumed: w.Resumed, PreviousStreamID: w.PreviousID}
		if w.Resumed {
			st.MediaTimeMS = head.Timestamp
		}
		out.Frame = st
	case "media":
		var w mediaOutWire
		if err = json.Unmarshal(data, &w); err == nil {
			var p []byte
			p, err = base64.StdEncoding.DecodeString(w.Payload)
			out.Frame = &Media{Payload: p}
		}
	case "dtmf":
		var w dtmfWire
		err = json.Unmarshal(data, &w)
		ts := head.Timestamp
		out.Frame = &DTMF{Digit: w.Digit, DurationMS: w.DurationMS, BeganAt: &ts}
	case "mark":
		var w markOutWire
		err = json.Unmarshal(data, &w)
		ts := head.Timestamp
		out.Frame = &MarkEcho{Name: w.Name, Cleared: w.Cleared, At: &ts}
	case "stop":
		var w stopWire
		err = json.Unmarshal(data, &w)
		out.Frame = &Stop{Reason: w.Reason}
	default:
		return EdgeFrame{}, invalid(InvalidEvent, fmt.Sprintf("%q", head.Event))
	}
	if err != nil {
		return EdgeFrame{}, invalid(InvalidValue, err.Error())
	}
	return out, nil
}
