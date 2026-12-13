package dialog

import (
	"errors"
	"log/slog"
	"net/netip"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip"
)

// Target is the trunk an outbound call goes to, with its addresses already
// resolved and pinned (netguard.ResolvePublic at trunk PUT time). SIP is only
// ever sent to Addrs.
type Target struct {
	// Host is the trunk host as configured (a domain or an IP literal). It
	// becomes the host of the Request-URI and To. Empty means Addrs[0].
	Host string
	// Port is the trunk's SIP port; 0 means 5060.
	Port int
	// Addrs are the pinned trunk addresses. The INVITE goes to Addrs[0];
	// in-dialog requests follow the trunk's Contact or Record-Route only
	// when it names one of these addresses, and otherwise go to Addrs[0]
	// too (PA-1: never send SIP anywhere else).
	Addrs []netip.Addr
	// Transport is UDP or TCP.
	Transport sip.Transport
	// Auth answers 401/407 challenges; nil means IP authentication.
	Auth *Digest
	// NumberFormat and CountryCode turn the E.164 numbers into the trunk's
	// format (Request-URI, To, From and the caller-ID header).
	NumberFormat sip.NumberFormat
	CountryCode  string
	// CallerIDHeader is where the caller ID goes.
	CallerIDHeader sip.CallerIDHeader
	// FromHost is the host of From and of the caller-ID header. Empty means
	// the external IP.
	FromHost string
}

// Digest are the credentials for a digest-authenticated trunk.
type Digest struct {
	Username string
	Password core.Secret
	// Realm, when set, is the only realm whose challenges are answered
	// (sip.CheckRealm); a challenge for another realm fails the call as
	// auth_rejected without offering the credentials.
	Realm string
}

// InviteParams describe one outbound call.
type InviteParams struct {
	// To is the called number in E.164 ("+919812345678").
	To string
	// From is the caller ID in E.164.
	From string
	// Media is the call's SDP session (our RTP address in o= and c=). The
	// dialog owns it from Invite on: it makes the offer, reads the answer
	// and answers re-offers with it. Required.
	Media *sdp.Session
	// Codecs is our codec preference; nil means sdp.DefaultCodecs.
	Codecs []sdp.Codec
	// CallID is the Call-ID to use; empty means a random one.
	CallID string
	// OnChallenge, if set, is called from the layer's goroutine with the status code
	// (401 or 407) of each challenge answered with credentials. It must not block.
	OnChallenge func(code int)
}

// Count event names passed to Config.Count.
const (
	CountForkedAnswer   = "forked_answer"    // a 2xx from a second fork got ACK+BYE (PA-13)
	CountCancelRace     = "cancel_race"      // a 2xx crossed our CANCEL or Abandon (PA-14)
	CountSessionExpired = "session_expired"  // no refresh arrived, or our refresh failed
	CountReInviteNoACK  = "reinvite_no_ack"  // our 2xx to a re-INVITE was never ACKed
	CountInviteNoACK    = "invite_no_ack"    // our 200 to an inbound INVITE was never ACKed
	CountCodecRejected  = "codec_rejected"   // a re-offer without G.711 got 488
	CountGlare          = "glare"            // 491 sent or received
	CountLateResponse   = "late_response"    // a response for an abandoned INVITE
	CountUnknownDialog  = "unknown_dialog"   // an in-dialog request matched no dialog (481)
	CountReliable1xx    = "reliable_1xx"     // a 18x required 100rel and was PRACKed (PA-15)
	CountAuthChallenge  = "auth_challenge"   // a 401/407 was answered with credentials
	CountIntervalRetry  = "session_interval" // a 422 was retried with a larger Min-SE
)

// Config configures a Layer. The zero value is usable.
type Config struct {
	// Logger receives the layer's logs. Default slog.Default().
	Logger *slog.Logger
	// Clock drives every timer of the layer (session timers, refresh,
	// back-off, 2xx retransmission, CANCEL guard, linger, TCP check). It
	// never drives sipgo's transaction timers. Default SystemClock().
	Clock Clock
	// ContactUser is the user part of our Contact. Default "gossip".
	ContactUser string

	// SessionExpires is the interval we ask for (RFC 4028), with
	// refresher=uas. Default 1800 s.
	SessionExpires int
	// MinSE is the Min-SE we send and the smallest interval we accept from
	// the trunk (422 below it). Default 90 s.
	MinSE int
	// MaxMinSE caps the Min-SE of a 422 we are willing to retry with.
	// Default 7200 s (ADR 0024).
	MaxMinSE int

	// T1 and T2 are the RFC 3261 timers used for the 2xx retransmission of
	// re-INVITE answers and the 64*T1 guards. Default sipgo's sip.T1 and
	// sip.T2 at New time.
	T1, T2 time.Duration
	// CancelTimeout is how long we wait for the INVITE's final response
	// after sending CANCEL. Default 64*T1.
	CancelTimeout time.Duration
	// Linger keeps an ended dialog in the routing table so that late
	// responses (2xx retransmissions, a 1xx or 2xx after Abandon) are still
	// ACKed, CANCELled or BYEd. Default 64*T1.
	Linger time.Duration
	// RequestTimeout bounds opening the connection for a request the layer
	// sends on its own (TCP connect). Default 4 s.
	RequestTimeout time.Duration
	// TCPCheckInterval is how often an outbound TCP dialog checks that its
	// connection to the trunk is still open; a closed connection ends the
	// call as a TransportError. Default 1 s; negative disables the check
	// (for a trunk that closes idle connections during long calls). Inbound
	// TCP calls are not checked: the caller may close its connection after
	// the INVITE, and our requests then open a new one.
	TCPCheckInterval time.Duration
	// InboundAnswerTimeout is how long a new INVITE may wait for Accept or
	// Reject before the layer answers 480 itself (a safety net: the inbound
	// package has its own, shorter budget). Default 2 min.
	InboundAnswerTimeout time.Duration

	// Count, if set, is told about notable protocol events (Count*
	// constants), for metrics. It must not block.
	Count func(event string)
}

func (c *Config) withDefaults() {
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	if c.Clock == nil {
		c.Clock = SystemClock()
	}
	if c.ContactUser == "" {
		c.ContactUser = "gossip"
	}
	if c.SessionExpires <= 0 {
		c.SessionExpires = 1800
	}
	if c.MinSE <= 0 {
		c.MinSE = 90
	}
	if c.MaxMinSE <= 0 {
		c.MaxMinSE = 7200
	}
	if c.SessionExpires < c.MinSE {
		c.SessionExpires = c.MinSE
	}
	if c.T1 <= 0 {
		c.T1 = siplib.T1
	}
	if c.T2 <= 0 {
		c.T2 = siplib.T2
	}
	if c.CancelTimeout <= 0 {
		c.CancelTimeout = 64 * c.T1
	}
	if c.Linger <= 0 {
		c.Linger = 64 * c.T1
	}
	if c.RequestTimeout <= 0 {
		c.RequestTimeout = 4 * time.Second
	}
	if c.TCPCheckInterval == 0 {
		c.TCPCheckInterval = time.Second
	}
	if c.InboundAnswerTimeout <= 0 {
		c.InboundAnswerTimeout = 2 * time.Minute
	}
	if c.Count == nil {
		c.Count = func(string) {}
	}
}

// Errors reported by Invite, Bye and in event Err fields.
var (
	// ErrAuthRejected: a 401/407 arrived after we had answered a challenge
	// once, or we could not answer it (no credentials, realm mismatch,
	// unsupported algorithm). The session maps it to auth_rejected.
	ErrAuthRejected = errors.New("dialog: authentication rejected")
	// ErrSessionInterval: a 422 asked for a Min-SE above MaxMinSE, or came
	// twice.
	ErrSessionInterval = errors.New("dialog: session interval too small")
	// ErrAnswerSDP (in AnswerUnusable): the 2xx, or the ACK of an inbound
	// call, carried no usable SDP answer (none, malformed,
	// or no G.711). The layer ACKed and BYEd it.
	ErrAnswerSDP = errors.New("dialog: unusable SDP answer")
	// ErrTimeout: no final response in time (Timer B, CANCEL guard,
	// refresh guard) or no ACK for our 2xx to a re-INVITE.
	ErrTimeout = errors.New("dialog: timeout")
	// ErrConnectionLost: the TCP connection to the trunk closed.
	ErrConnectionLost = errors.New("dialog: connection to trunk lost")
	// ErrNotAnswered: Bye was called before the call was answered; use
	// Cancel.
	ErrNotAnswered = errors.New("dialog: not answered")
	// ErrTerminated: the dialog already ended (its terminal event is
	// queued or delivered), or Bye was already called.
	ErrTerminated = errors.New("dialog: terminated")
	// ErrClosed: the layer is closed.
	ErrClosed = errors.New("dialog: layer closed")
	// ErrInvalidTarget: the Target or InviteParams cannot be used.
	ErrInvalidTarget = errors.New("dialog: invalid target")

	// errMerged: a new INVITE matches one we already have (482).
	errMerged = errors.New("dialog: merged request")
)
