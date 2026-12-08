// Package sdp builds and negotiates the SDP bodies GosSIP exchanges with trunks.
//
// GosSIP speaks G.711 only (PCMA preferred, PCMU accepted), receives RFC 4733
// telephone-event and always sends 20 ms packets. The package offers, answers,
// reads answers to its own offers, detects hold and mirrors the direction of
// re-offers (prior-art PA-3). Parsing is done by pion/sdp; the negotiation
// rules live here.
package sdp

import (
	"errors"
	"net/netip"
)

// Codec is a G.711 codec, identified by its static RTP payload type.
type Codec uint8

// The two codecs GosSIP accepts.
const (
	PCMU Codec = 0
	PCMA Codec = 8
)

// DefaultCodecs is the codec preference used when a caller passes none:
// PCMA first (Indian PSTN is A-law), PCMU accepted.
var DefaultCodecs = []Codec{PCMA, PCMU}

// DefaultDTMFPT is the payload type we use for telephone-event in our offers.
const DefaultDTMFPT uint8 = 101

// PT returns the static RTP payload type of the codec.
func (c Codec) PT() uint8 { return uint8(c) }

// String returns the SDP encoding name ("PCMA" or "PCMU").
func (c Codec) String() string {
	switch c {
	case PCMA:
		return "PCMA"
	case PCMU:
		return "PCMU"
	default:
		return "unknown"
	}
}

// Valid reports whether c is one of the G.711 codecs.
func (c Codec) Valid() bool { return c == PCMA || c == PCMU }

// Direction is an SDP media direction attribute (RFC 3264 section 5.1).
type Direction uint8

// Media directions. SendRecv is the default when an SDP has no attribute.
const (
	SendRecv Direction = iota
	SendOnly
	RecvOnly
	Inactive
)

// String returns the attribute name.
func (d Direction) String() string {
	switch d {
	case SendOnly:
		return "sendonly"
	case RecvOnly:
		return "recvonly"
	case Inactive:
		return "inactive"
	default:
		return "sendrecv"
	}
}

// Mirror returns the direction an answer must carry for an offer with
// direction d (RFC 3264 section 6.1): sendonly gets recvonly, recvonly gets
// sendonly, inactive stays inactive and sendrecv stays sendrecv.
func (d Direction) Mirror() Direction {
	switch d {
	case SendOnly:
		return RecvOnly
	case RecvOnly:
		return SendOnly
	case Inactive:
		return Inactive
	default:
		return SendRecv
	}
}

// Sends reports whether a side with this direction sends media.
func (d Direction) Sends() bool { return d == SendRecv || d == SendOnly }

// Receives reports whether a side with this direction receives media.
func (d Direction) Receives() bool { return d == SendRecv || d == RecvOnly }

func parseDirection(s string) (Direction, bool) {
	switch s {
	case "sendrecv":
		return SendRecv, true
	case "sendonly":
		return SendOnly, true
	case "recvonly":
		return RecvOnly, true
	case "inactive":
		return Inactive, true
	}
	return SendRecv, false
}

// Negotiated is the outcome of an offer/answer exchange, as the RTP layer
// needs it.
type Negotiated struct {
	// Codec is the G.711 codec both sides use.
	Codec Codec
	// PT is the payload type for Codec (always the static one, 0 or 8).
	PT uint8
	// DTMFPT is the peer's telephone-event/8000 payload type, 0 when the peer
	// offered none (PT 0 is PCMU, so it can never be telephone-event).
	DTMFPT uint8
	// OfferedDTMFPT is the telephone-event payload type of our own offer
	// when the peer's answer (ApplyAnswer) named another one, 0 otherwise.
	// RFC 3264 §6.1 lets the answer renumber it; the peer should then send
	// DTMF with ours, but some send with theirs: receive both.
	OfferedDTMFPT uint8
	// Remote is the peer's RTP address from c= and m=. On an old-style hold
	// (c=0.0.0.0) the address is unspecified: keep the previous RTP target.
	Remote netip.AddrPort
	// Direction is our side's direction, as written in our SDP.
	Direction Direction
	// RemoteDirection is the peer's effective direction. c=0.0.0.0 removes
	// the receive half (sendrecv becomes sendonly, recvonly becomes inactive).
	RemoteDirection Direction
	// Hold is true when the peer put the call on hold: sendonly, inactive or
	// c=0.0.0.0 (PA-3).
	Hold bool
	// Ptime is the peer's a=ptime in milliseconds, 0 when absent.
	Ptime int
}

// SendAllowed reports whether we should send RTP to the peer: the peer
// receives and is not holding the call.
func (n Negotiated) SendAllowed() bool {
	return n.RemoteDirection.Receives() && n.Direction.Sends() && !n.Hold
}

// Errors returned by the negotiation functions.
var (
	// ErrNoG711 means the SDP has no usable audio stream: no audio m-line
	// over plain RTP/AVP carrying PCMA or PCMU. Answer 488 (or fail the
	// call as media_not_acceptable).
	ErrNoG711 = errors.New("sdp: no G.711 audio stream")
	// ErrMalformed means the body could not be parsed as SDP, or a required
	// field (connection address, port) is missing or unusable.
	ErrMalformed = errors.New("sdp: malformed")
)

// MaxSize is the largest SDP body accepted. Real offers are well under 2 KiB.
const MaxSize = 16 << 10
