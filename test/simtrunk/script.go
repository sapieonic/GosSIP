package simtrunk

import (
	"time"

	"github.com/emiago/sipgo/sip"
)

// Script describes how the trunk behaves on one call. For a call the trunk
// receives (it is the UAS), the phases run in this order:
//
//  1. Admission: NoResponse, Challenge, RequireHeaders, Require100rel,
//     SessionTimer.MinSE.
//  2. 100 Trying (unless NoTrying), then each Provisional in order.
//  3. Final: a final response after Final.After, or none when Final.Code is 0.
//  4. After a 2xx: Media, InDialog requests, SessionTimer refreshes, ByeAfter,
//     CloseTCPAfter.
//
// For a call the trunk places (Dial), only Codec, Media, InDialog,
// SessionTimer, ByeAfter and ReinviteResponse apply.
//
// All delays are real time; keep them short in tests.
type Script struct {
	// Name is used in logs only.
	Name string

	// NoResponse drops the INVITE and everything else on the call without
	// any response, not even 100 Trying.
	NoResponse bool

	// Challenge answers INVITEs without valid credentials with 401 or 407.
	Challenge *Challenge

	// RequireHeaders are headers every INVITE must carry (for example
	// P-Asserted-Identity). An INVITE without one of them gets
	// MissingHeader (default 403) after any challenge.
	RequireHeaders []string
	// MissingHeader is the final response for an INVITE that lacks one of
	// RequireHeaders (Code 0: 403).
	MissingHeader Final

	// Require100rel sends every 18x reliably (Require: 100rel, RSeq) and
	// waits for its PRACK before the next response. An INVITE that does not
	// list 100rel in Supported or Require gets 421 Extension Required.
	Require100rel bool
	// ReliableAlways sends every 18x reliably like Require100rel, but
	// without the 421 check: the trunk insists on 100rel even when the
	// INVITE did not offer it (some carriers do).
	ReliableAlways bool
	// PRACKTimeout bounds the wait for each PRACK (default 2 s). Reliable
	// provisionals are retransmitted over UDP while waiting.
	PRACKTimeout time.Duration

	// NoTrying skips the immediate 100 Trying. sipgo still sends one by
	// itself if no other response is sent within 200 ms.
	NoTrying bool

	// Provisionals are sent in order after 100 Trying.
	Provisionals []Provisional

	// Final is the final response to the INVITE.
	Final Final

	// IgnoreCancel drops CANCEL requests silently (no 200, no 487).
	IgnoreCancel bool
	// AnswerOnCancel sends the 2xx just before the CANCEL is processed, so
	// that the 200 OK crosses the CANCEL (no 487 is sent). Use it with a
	// Final.Code of 0 (ring until cancelled).
	AnswerOnCancel bool

	// Codec selects the audio codec in SDP the trunk sends (answers and
	// offers).
	Codec Codec

	// Media is the RTP behaviour once media starts (2xx, or a 183 with SDP).
	Media Media

	// SessionTimer enables RFC 4028 handling.
	SessionTimer *SessionTimer

	// InDialog are requests the trunk sends in the confirmed dialog.
	InDialog []InDialogRequest

	// ByeAfter sends BYE this long after the call is answered (0: never).
	ByeAfter time.Duration
	// ByeQ850 adds "Reason: Q.850;cause=N" to that BYE (0: no Reason).
	ByeQ850 int

	// CloseTCPAfter closes the call's TCP connection this long after the
	// answer (0: never). It has no effect on UDP calls.
	CloseTCPAfter time.Duration

	// ReinviteResponse is the status for re-INVITE and UPDATE requests from
	// the peer (0 means 200 with SDP when the request had an offer).
	ReinviteResponse int

	// AckTimeout bounds the wait for the ACK to our 2xx (default 64*T1).
	// Without an ACK the trunk sends BYE.
	AckTimeout time.Duration
	// Repeat2xx retransmits the 2xx this many extra times even after the ACK
	// arrived (UDP only), to test that the peer ACKs each retransmission.
	Repeat2xx int
}

// Provisional is one provisional response (or a burst of the same one).
type Provisional struct {
	Code   int    // 101..199, typically 180 or 183
	Reason string // reason phrase (default from the code)
	After  time.Duration
	// SDP adds the SDP answer (early media) and starts RTP.
	SDP bool
	// Count sends the response this many times (default 1), Interval apart.
	Count    int
	Interval time.Duration
}

// Final is the final response to the INVITE.
type Final struct {
	// Code is the status code. 0 means never send a final response: the
	// call rings until it is cancelled (or answered by AnswerOnCancel).
	Code int
	// After is the delay after the last provisional.
	After  time.Duration
	Reason string // reason phrase (default from the code)
	// Q850 adds "Reason: Q.850;cause=N;text=..." (0: none).
	Q850 int
	// ReasonHeader is a raw Reason header value; it replaces Q850.
	ReasonHeader string
	// RetryAfter adds "Retry-After: N" (seconds; 0: none).
	RetryAfter int
	// Headers are added verbatim.
	Headers []Header
	// NoSDP sends a 2xx without a body.
	NoSDP bool
}

// Header is a raw SIP header.
type Header struct {
	Name, Value string
}

// Challenge configures digest authentication of INVITEs.
type Challenge struct {
	// Code is 401 (WWW-Authenticate) or 407 (Proxy-Authenticate, default).
	Code  int
	Realm string // default "simtrunk"
	// Username and Password are the credentials the trunk accepts.
	Username, Password string
	// Algorithm is "", "MD5" or "SHA-256".
	Algorithm string
	// QOP advertises qop="auth".
	QOP bool
	// AlwaysReject challenges every attempt, even with valid credentials.
	AlwaysReject bool
	// FailureCode answers wrong credentials (0: challenge again).
	FailureCode int
}

// Refresher chooses who refreshes the session (RFC 4028).
type Refresher int

const (
	// RefresherAsRequested honours the peer's refresher parameter; without
	// one the UAS (for incoming calls, the trunk) refreshes.
	RefresherAsRequested Refresher = iota
	// RefresherTrunk makes the trunk the refresher whatever was asked.
	RefresherTrunk
	// RefresherPeer insists that the peer refreshes whatever was asked.
	RefresherPeer
)

// SessionTimer configures RFC 4028 session timers.
type SessionTimer struct {
	// Expires is the Session-Expires value in seconds in the 2xx. 0 takes
	// the request's value, or 1800.
	Expires int
	// MinSE answers 422 with this Min-SE when the request's Session-Expires
	// is lower (0: never).
	MinSE int
	// Refresher chooses who refreshes.
	Refresher Refresher
	// Method is the refresh request when the trunk refreshes: INVITE
	// (default) or UPDATE.
	Method sip.RequestMethod
	// RefreshEvery overrides the refresh interval (default Expires/2).
	RefreshEvery time.Duration
	// ExpireAfter is how long the trunk waits for a refresh from the peer
	// before it sends BYE, when the peer refreshes. 0 uses Expires; a
	// negative value disables the BYE.
	ExpireAfter time.Duration
}

// InDialogRequest is a request the trunk sends inside a confirmed dialog.
type InDialogRequest struct {
	// After is the delay from the answer.
	After time.Duration
	// Method is INVITE (re-INVITE), UPDATE, INFO or OPTIONS.
	Method sip.RequestMethod
	// Hold puts a=sendonly in the offer.
	Hold bool
	// NoSDP sends the request without a body.
	NoSDP bool
	// Codec overrides the script codec for this offer, for example
	// CodecNoG711 to make the peer answer 488.
	Codec Codec
	// Headers are added verbatim.
	Headers []Header
}

// Codec selects the audio codec in SDP.
type Codec int

const (
	// CodecAuto answers with PCMA when offered, else PCMU, and offers both.
	CodecAuto Codec = iota
	// CodecPCMA uses G.711 A-law only.
	CodecPCMA
	// CodecPCMU uses G.711 μ-law only.
	CodecPCMU
	// CodecNoG711 offers or answers G.729 only (payload type 18).
	CodecNoG711
)

// MediaMode is what the trunk sends as RTP.
type MediaMode int

const (
	// MediaTone sends a sine tone every 20 ms (default).
	MediaTone MediaMode = iota
	// MediaEcho sends every received packet's payload back.
	MediaEcho
	// MediaPattern sends Media.Pattern, cycled, in 160-byte frames.
	MediaPattern
	// MediaSilence sends no RTP at all.
	MediaSilence
)

// Media is the RTP behaviour of a call.
type Media struct {
	Mode MediaMode
	// ToneHz is the tone frequency (default 1000).
	ToneHz float64
	// Pattern is the payload for MediaPattern (encoded G.711 bytes).
	Pattern []byte
	// DTMF digits to send with RFC 4733, timed from the start of media.
	DTMF []DTMF
	// Capture keeps this many received packets for inspection (default
	// 500; negative keeps none).
	Capture int
}

// DTMF is one RFC 4733 digit to send.
type DTMF struct {
	Digit    rune // 0-9, *, #, A-D
	At       time.Duration
	Duration time.Duration // default 100 ms
}

// Answer returns a script that rings (180) and answers after the delay.
func Answer(after time.Duration) Script {
	return Script{
		Name:         "answer",
		Provisionals: []Provisional{{Code: 180}},
		Final:        Final{Code: 200, After: after},
	}
}

// Busy returns a script that rings and rejects with 486 and Q.850 cause 17.
func Busy() Script {
	return Reject(486, 17)
}

// Reject returns a script that rejects with this code after a 180, with an
// optional Q.850 cause (0: none).
func Reject(code, q850 int) Script {
	return Script{
		Name:         "reject",
		Provisionals: []Provisional{{Code: 180}},
		Final:        Final{Code: code, Q850: q850},
	}
}

// RingForever returns a script that sends 180 and never answers.
func RingForever() Script {
	return Script{Name: "ring-forever", Provisionals: []Provisional{{Code: 180}}}
}

// EarlyMedia returns a script that sends 183 with SDP and RTP and never
// answers.
func EarlyMedia() Script {
	return Script{Name: "early-media", Provisionals: []Provisional{{Code: 183, SDP: true}}}
}

// NoResponse returns a script that never responds.
func NoResponse() Script {
	return Script{Name: "no-response", NoResponse: true}
}
