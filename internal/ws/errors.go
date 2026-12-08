package ws

import "errors"

// Errors returned by Dial and reported by Conn.Err. Conn.Err wraps the underlying cause, so
// match with errors.Is.
var (
	// ErrUnavailable means the socket could not be opened: bad URL, connect error, upgrade
	// refused (for example 401 from the signature check), redirect or timeout. The call ends
	// stream_unavailable.
	ErrUnavailable = errors.New("ws: media socket unavailable")
	// ErrPeerClosed means the consumer closed the socket (any close code) or the connection
	// was reset or ended. The call ends stream_lost.
	ErrPeerClosed = errors.New("ws: media socket closed by peer")
	// ErrPingTimeout means no pong arrived in time after a ping.
	ErrPingTimeout = errors.New("ws: no pong from peer")
	// ErrWriteFailed means a write failed or stayed blocked longer than the write timeout.
	ErrWriteFailed = errors.New("ws: write to media socket failed")
	// ErrControlOverflow means the priority lane for control frames overflowed, so a frame
	// that must never be dropped could not be queued; the socket is treated as failed.
	ErrControlOverflow = errors.New("ws: control frame queue overflow")
	// ErrStopped is reported once Stop has been called: the edge ended the socket.
	ErrStopped = errors.New("ws: media socket stopped")

	// ErrClosed is returned by Send after the socket is done or Stop has been called.
	ErrClosed = errors.New("ws: media socket closed")
	// ErrNotStarted is returned by Send for any frame before the start frame.
	ErrNotStarted = errors.New("ws: start frame not sent yet")
	// ErrAlreadyStarted is returned by Send for a second start frame.
	ErrAlreadyStarted = errors.New("ws: start frame already sent")
)

// InvalidFrameError describes a frame that does not match its schema. Reason is a short,
// stable label suitable for a metric attribute; Detail is human readable.
type InvalidFrameError struct {
	Reason InvalidReason
	Detail string
}

func (e *InvalidFrameError) Error() string {
	if e.Detail == "" {
		return "ws: invalid frame: " + string(e.Reason)
	}
	return "ws: invalid frame: " + string(e.Reason) + ": " + e.Detail
}

// InvalidReason classifies an invalid frame.
type InvalidReason string

// Invalid frame reasons.
const (
	InvalidJSON     InvalidReason = "malformed_json"    // not a single JSON object
	InvalidEvent    InvalidReason = "unknown_event"     // missing, non-string or unexpected event
	InvalidField    InvalidReason = "unknown_field"     // additional or duplicate property
	InvalidMissing  InvalidReason = "missing_field"     // a required property is absent
	InvalidValue    InvalidReason = "invalid_value"     // a property has the wrong type or value
	InvalidBinary   InvalidReason = "binary_frame"      // binary WebSocket message (ignored)
	InvalidTooLarge InvalidReason = "payload_too_large" // media payload over 16000 bytes
)

func invalid(reason InvalidReason, detail string) error {
	return &InvalidFrameError{Reason: reason, Detail: detail}
}
