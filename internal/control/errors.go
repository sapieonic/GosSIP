package control

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/limits"
	"github.com/sapieonic/gossip/internal/netguard"
	"github.com/sapieonic/gossip/internal/session"
)

// Error is a typed control API error. It is rendered as the contract's error body
// {"error":{"code","message","sip_status","retry_after_s","details"}} with the HTTP status of
// Code (core.ErrorCode.HTTPStatus). Backends may return an *Error (directly or wrapped) from
// any interface method in this package.
type Error struct {
	// Code is the contract error code.
	Code core.ErrorCode
	// Message is human-readable English for logs. "" uses a default text for Code.
	Message string
	// SIPStatus is error.sip_status; 0 renders as null.
	SIPStatus int
	// RetryAfterS is error.retry_after_s and the Retry-After header; 0 renders as null. It is
	// clamped to 1–3600 when rendered.
	RetryAfterS int
	// Details is error.details. nil renders as {}.
	Details map[string]any
	// InviteMaybeSent marks a failure of POST /v1/calls after which an INVITE cannot be ruled
	// out. The outcome is then kept under the Idempotency-Key whatever its code (ADR 0046).
	// Details should hold the call_id if a call exists.
	InviteMaybeSent bool
	// InviteNotSent marks an internal_error of POST /v1/calls before which certainly no INVITE
	// left. Without either mark the client is told nothing, which means unknown.
	InviteNotSent bool
	// Err is the underlying cause, for logs only. It is never sent to the client.
	Err error
}

func (e *Error) Error() string {
	msg := e.Message
	if msg == "" {
		msg = defaultMessage(e.Code)
	}
	if e.Err != nil {
		return string(e.Code) + ": " + msg + ": " + e.Err.Error()
	}
	return string(e.Code) + ": " + msg
}

// Unwrap returns the cause.
func (e *Error) Unwrap() error { return e.Err }

// ErrorCode returns Code, so *Error satisfies Coded.
func (e *Error) ErrorCode() core.ErrorCode { return e.Code }

// Coded is the minimal contract for a backend error that is not an *Error: its code selects
// the error body and HTTP status. A Coded error may also implement any of
//
//	ErrorDetails() map[string]any // error.details
//	ErrorSIPStatus() int          // error.sip_status (0 = null)
//	RetryAfterSeconds() int       // error.retry_after_s and Retry-After (0 = null)
//	InviteMaybeSent() bool        // POST /v1/calls only: an INVITE cannot be ruled out; false: certainly none left
//
// The error's Error() text becomes the message. Errors are matched with errors.As, so they
// may be wrapped. *limits.QuotaError, *limits.CapacityError and *netguard.HostError are
// recognised directly. Any other error becomes 500 internal_error (its text is logged, never
// sent).
type Coded interface {
	error
	ErrorCode() core.ErrorCode
}

type detailer interface{ ErrorDetails() map[string]any }
type sipStatuser interface{ ErrorSIPStatus() int }
type retryAfterer interface{ RetryAfterSeconds() int }
type maybeSender interface{ InviteMaybeSent() bool }

// NotFound returns a not_found error with details.resource and details.id.
func NotFound(resource, id string) *Error {
	return &Error{
		Code:    core.ErrNotFound,
		Message: resource + " not found",
		Details: map[string]any{"resource": resource, "id": id},
	}
}

// Conflict returns a conflict error. retryAfterS is 0 when retrying makes no sense.
func Conflict(message string, retryAfterS int, details map[string]any) *Error {
	return &Error{Code: core.ErrConflict, Message: message, RetryAfterS: retryAfterS, Details: details}
}

// Pre1xxError builds the typed error of POST /v1/calls for an attempt that ended before any
// 1xx (api/failure-mapping.md §4): code, sip_status and retry_after_s from
// session.Pre1xxError, and details call_id, q850, call_status, call_reason.
func Pre1xxError(callID string, in session.Pre1xx) *Error {
	r := session.Pre1xxError(in)
	var q850 any
	if in.HasQ850 && in.Transport == session.TransportResponse {
		q850 = in.Q850
	}
	var reason any
	if r.Call.Reason != core.ReasonNone {
		reason = string(r.Call.Reason)
	}
	msg := "trunk refused the call before any 1xx"
	switch r.Code {
	case core.ErrNotSent:
		msg = "no SIP response in time or transport failure; the attempt was abandoned"
	case core.ErrAuthRejected:
		msg = "trunk rejected our credentials before any 1xx"
	case core.ErrRateLimited:
		msg = "trunk rate-limited the call before any 1xx"
	}
	return &Error{
		Code:        r.Code,
		Message:     msg,
		SIPStatus:   r.SIPStatus,
		RetryAfterS: r.RetryAfterS,
		Details: map[string]any{
			"call_id":     callID,
			"q850":        q850,
			"call_status": string(r.Call.Status),
			"call_reason": reason,
		},
	}
}

// postSendCodes are the error codes that always mean an INVITE was sent. They, a 201 and any
// error with InviteMaybeSent are stored under an Idempotency-Key. internal_error is not one of
// them: most are failures before the INVITE, and those must stay retryable with the same key.
var postSendCodes = map[core.ErrorCode]bool{
	core.ErrAuthRejected: true,
	core.ErrRefused:      true,
	core.ErrRateLimited:  true,
	core.ErrNotSent:      true,
}

// toError maps any error to an *Error. This and Error.render are the single place where Go
// errors become HTTP error responses.
func toError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	var qe *limits.QuotaError
	if errors.As(err, &qe) {
		return &Error{Code: qe.Code(), Message: qe.Error(), RetryAfterS: 1,
			Details: map[string]any{"limit": string(qe.Limit)}, Err: err}
	}
	var ce *limits.CapacityError
	if errors.As(err, &ce) {
		return &Error{Code: ce.Code(), Message: ce.Error(), RetryAfterS: 1,
			Details: map[string]any{"limit": string(ce.Limit)}, Err: err}
	}
	var he *netguard.HostError
	if errors.As(err, &he) {
		return &Error{Code: core.ErrInvalidTrunkHost, Message: "trunk host must resolve to public addresses only",
			Details: map[string]any{"host": he.Host, "problem": he.Problem}, Err: err}
	}
	var c Coded
	if errors.As(err, &c) && c.ErrorCode().Valid() {
		out := &Error{Code: c.ErrorCode(), Message: c.Error(), Err: err}
		if d, ok := c.(detailer); ok {
			out.Details = d.ErrorDetails()
		}
		if s, ok := c.(sipStatuser); ok {
			out.SIPStatus = s.ErrorSIPStatus()
		}
		if r, ok := c.(retryAfterer); ok {
			out.RetryAfterS = r.RetryAfterSeconds()
		}
		if m, ok := c.(maybeSender); ok {
			out.InviteMaybeSent = m.InviteMaybeSent()
			out.InviteNotSent = !out.InviteMaybeSent
		}
		return out
	}
	return &Error{Code: core.ErrInternalError, Message: "internal error", Err: err}
}

// errorBody is the wire form of schemas/error.json, in contract field order.
type errorBody struct {
	Error errorObject `json:"error"`
}

type errorObject struct {
	Code        core.ErrorCode `json:"code"`
	Message     string         `json:"message"`
	SIPStatus   *int           `json:"sip_status"`
	RetryAfterS *int           `json:"retry_after_s"`
	Details     map[string]any `json:"details"`
}

const maxMessageLen = 1024

// render turns e into a complete HTTP response.
func (e *Error) render() *response {
	code := e.Code
	if !code.Valid() {
		code = core.ErrInternalError
	}
	msg := e.Message
	if msg == "" || code != e.Code {
		msg = defaultMessage(code)
	}
	if len(msg) > maxMessageLen {
		msg = msg[:maxMessageLen]
	}
	obj := errorObject{Code: code, Message: msg, Details: e.Details}
	if obj.Details == nil {
		obj.Details = map[string]any{}
	}
	if e.SIPStatus > 0 {
		s := e.SIPStatus
		obj.SIPStatus = &s
	}
	h := http.Header{}
	if e.RetryAfterS > 0 {
		ra := min(max(e.RetryAfterS, 1), 3600)
		obj.RetryAfterS = &ra
		h.Set("Retry-After", strconv.Itoa(ra))
	}
	if code == core.ErrUnauthorized {
		h.Set("WWW-Authenticate", "Bearer")
		// guard:M64 an unauthenticated client does not keep the connection (ADR 0042).
		h.Set("Connection", "close")
	}
	body, err := encodeJSON(errorBody{Error: obj})
	if err != nil { // cannot happen for these types; keep a valid body anyway
		body = []byte(`{"error":{"code":"internal_error","message":"internal error","sip_status":null,"retry_after_s":null,"details":{}}}`)
		code = core.ErrInternalError
	}
	return &response{status: code.HTTPStatus(), header: h, body: body, errCode: string(code)}
}

func defaultMessage(c core.ErrorCode) string {
	switch c {
	case core.ErrInvalidRequest:
		return "request does not match the schema"
	case core.ErrUnauthorized:
		return "missing or invalid bearer token"
	case core.ErrNotFound:
		return "not found"
	case core.ErrNotImplemented:
		return "not implemented"
	case core.ErrDraining:
		return "the edge is draining and refuses new calls"
	case core.ErrInternalError:
		return "internal error"
	}
	return string(c)
}
