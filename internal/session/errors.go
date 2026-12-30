package session

import (
	"errors"
	"syscall"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/limits"
	"github.com/sapieonic/gossip/internal/rtp"
)

// Error is a typed failure of a Manager method, carrying a contract error code. It
// implements the control package's Coded contract (ErrorCode, ErrorDetails,
// RetryAfterSeconds), so the control API renders it without translation. Error() is the
// client-visible message; the cause in Err is for logs only.
type Error struct {
	Code        core.ErrorCode
	Message     string
	RetryAfterS int
	Details     map[string]any
	Err         error
	// MaybeSent marks an error of Dial after which an INVITE cannot be ruled out; Details
	// then holds the call_id.
	MaybeSent bool
}

func (e *Error) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return string(e.Code)
}

// Unwrap returns the cause.
func (e *Error) Unwrap() error { return e.Err }

// ErrorCode returns the contract error code.
func (e *Error) ErrorCode() core.ErrorCode { return e.Code }

// ErrorDetails returns error.details.
func (e *Error) ErrorDetails() map[string]any { return e.Details }

// RetryAfterSeconds returns error.retry_after_s (0 for none).
func (e *Error) RetryAfterSeconds() int { return e.RetryAfterS }

// InviteMaybeSent reports MaybeSent to the control API, which then keeps the outcome under the
// request's Idempotency-Key (ADR 0046). False is a promise that no INVITE was sent: the client is
// told so and may dial again.
func (e *Error) InviteMaybeSent() bool { return e.MaybeSent }

// Pre1xxFailure is the error of Dial for an attempt that ended before any 1xx: a final
// response, a transport failure or no response in time (api/failure-mapping.md §4). The
// call exists (GET returns it for 24 h) but no callback is sent for it. The control
// adapter turns it into the typed error with control.Pre1xxError(CallID, Pre1xx).
type Pre1xxFailure struct {
	CallID string
	Pre1xx Pre1xx
}

func (e *Pre1xxFailure) Error() string {
	return "call " + e.CallID + " failed before any 1xx: " + string(Pre1xxError(e.Pre1xx).Code)
}

// ErrorCode returns the contract error code (auth_rejected, refused, rate_limited or
// not_sent).
func (e *Pre1xxFailure) ErrorCode() core.ErrorCode { return Pre1xxError(e.Pre1xx).Code }

func notFound(resource, id string) *Error {
	return &Error{
		Code:    core.ErrNotFound,
		Message: resource + " not found",
		Details: map[string]any{"resource": resource, "id": id},
	}
}

func internalError(msg string, err error) *Error {
	return &Error{Code: core.ErrInternalError, Message: "internal error", Details: map[string]any{}, Err: wrapMsg(msg, err)}
}

// resourceLimit classifies an RTP allocation failure that means the edge is out of
// capacity for now: the port pool is empty (rtp_ports) or the process is out of file
// descriptors or socket buffers (system_resources). ok is false for any other failure.
func resourceLimit(err error) (l limits.Limit, ok bool) {
	switch {
	case errors.Is(err, rtp.ErrPoolExhausted):
		return limits.LimitRTPPorts, true
	case errors.Is(err, syscall.EMFILE), errors.Is(err, syscall.ENFILE), errors.Is(err, syscall.ENOBUFS):
		return limits.LimitSystemResources, true
	}
	return "", false
}

// capacityError is the 503 capacity_exceeded for a resource limit, with err as its cause.
func capacityError(l limits.Limit, err error) *Error {
	return &Error{Code: core.ErrCapacityExceeded, Message: "capacity exceeded: " + string(l), RetryAfterS: 1,
		Details: map[string]any{"limit": string(l)}, Err: err}
}

type msgError struct {
	msg string
	err error
}

func (e *msgError) Error() string {
	if e.err == nil {
		return e.msg
	}
	return e.msg + ": " + e.err.Error()
}

func (e *msgError) Unwrap() error { return e.err }

func wrapMsg(msg string, err error) error { return &msgError{msg: msg, err: err} }
