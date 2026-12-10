package core

import "net/http"

// Status is the final outcome of a call (common.json#/$defs/CallStatus).
type Status string

// Call statuses.
const (
	StatusCompleted Status = "completed"
	StatusBusy      Status = "busy"
	StatusNoAnswer  Status = "no_answer"
	StatusCanceled  Status = "canceled"
	StatusFailed    Status = "failed"
)

// Statuses lists every Status in contract order.
func Statuses() []Status {
	return []Status{StatusCompleted, StatusBusy, StatusNoAnswer, StatusCanceled, StatusFailed}
}

// Valid reports whether s is one of the contract values.
func (s Status) Valid() bool { return contains(Statuses(), s) }

// Reason details a final Status (common.json#/$defs/CallReason). ReasonNone
// (the empty string) is encoded as JSON null.
type Reason string

// Call reasons.
const (
	ReasonNone               Reason = ""
	ReasonRingTimeout        Reason = "ring_timeout"
	ReasonDeclined           Reason = "declined"
	ReasonInvalidNumber      Reason = "invalid_number"
	ReasonCarrierCongestion  Reason = "carrier_congestion"
	ReasonMediaNotAcceptable Reason = "media_not_acceptable"
	ReasonMediaTimeout       Reason = "media_timeout"
	ReasonSessionExpired     Reason = "session_expired"
	ReasonMaxDuration        Reason = "max_duration"
	ReasonSystemShutdown     Reason = "system_shutdown"
	ReasonAuthRejected       Reason = "auth_rejected"
	ReasonRefused            Reason = "refused"
	ReasonRateLimited        Reason = "rate_limited"
	ReasonNotSent            Reason = "not_sent"
	ReasonStreamLost         Reason = "stream_lost"
	ReasonStreamUnavailable  Reason = "stream_unavailable"
	ReasonOfferTimeout       Reason = "offer_timeout"
	ReasonFallbackPlayed     Reason = "fallback_played"
	ReasonTransportError     Reason = "transport_error"
	ReasonInternalError      Reason = "internal_error"
	// ReasonEdgeRestart: the edge process died with the call answered; at its next start
	// it ended the trunk leg from the crash-recovery journal (ADR 0030).
	ReasonEdgeRestart Reason = "edge_restart"
)

// Reasons lists every non-null Reason in contract order.
func Reasons() []Reason {
	return []Reason{
		ReasonRingTimeout, ReasonDeclined, ReasonInvalidNumber, ReasonCarrierCongestion,
		ReasonMediaNotAcceptable, ReasonMediaTimeout, ReasonSessionExpired, ReasonMaxDuration,
		ReasonSystemShutdown, ReasonAuthRejected, ReasonRefused, ReasonRateLimited, ReasonNotSent,
		ReasonStreamLost, ReasonStreamUnavailable, ReasonOfferTimeout, ReasonFallbackPlayed,
		ReasonTransportError, ReasonInternalError, ReasonEdgeRestart,
	}
}

// Valid reports whether r is ReasonNone or one of the contract values.
func (r Reason) Valid() bool { return r == ReasonNone || contains(Reasons(), r) }

// EndedBy says who ended a call (common.json#/$defs/EndedBy).
type EndedBy string

// EndedBy values.
const (
	EndedByLocal  EndedBy = "local"
	EndedByRemote EndedBy = "remote"
	EndedBySystem EndedBy = "system"
)

// EndedBys lists every EndedBy in contract order.
func EndedBys() []EndedBy { return []EndedBy{EndedByLocal, EndedByRemote, EndedBySystem} }

// Valid reports whether e is one of the contract values.
func (e EndedBy) Valid() bool { return contains(EndedBys(), e) }

// Direction of a call (common.json#/$defs/Direction).
type Direction string

// Directions.
const (
	DirectionOutbound Direction = "outbound"
	DirectionInbound  Direction = "inbound"
)

// Directions lists every Direction in contract order.
func Directions() []Direction { return []Direction{DirectionOutbound, DirectionInbound} }

// Valid reports whether d is one of the contract values.
func (d Direction) Valid() bool { return contains(Directions(), d) }

// CallState is the live state of a call (common.json#/$defs/CallState).
type CallState string

// Call states.
const (
	StateDialing  CallState = "dialing" //nolint:misspell // contract value
	StateRinging  CallState = "ringing"
	StateOffering CallState = "offering"
	StateAnswered CallState = "answered"
	StateEnding   CallState = "ending"
	StateEnded    CallState = "ended"
)

// CallStates lists every CallState in contract order.
func CallStates() []CallState {
	return []CallState{StateDialing, StateRinging, StateOffering, StateAnswered, StateEnding, StateEnded}
}

// Valid reports whether s is one of the contract values.
func (s CallState) Valid() bool { return contains(CallStates(), s) }

// ErrorCode is a typed control API error code (common.json#/$defs/ErrorCode).
type ErrorCode string

// Error codes.
const (
	ErrInvalidRequest          ErrorCode = "invalid_request"
	ErrUnauthorized            ErrorCode = "unauthorized" //nolint:misspell // contract value
	ErrDestinationNotAllowed   ErrorCode = "destination_not_allowed"
	ErrNotFound                ErrorCode = "not_found"
	ErrConflict                ErrorCode = "conflict"
	ErrIdempotencyConflict     ErrorCode = "idempotency_conflict"
	ErrDIDOwnedByOtherConsumer ErrorCode = "did_owned_by_other_consumer"
	ErrInvalidTrunkHost        ErrorCode = "invalid_trunk_host"
	ErrURLNotAllowed           ErrorCode = "url_not_allowed"
	ErrQuotaExceeded           ErrorCode = "quota_exceeded"
	ErrRateLimited             ErrorCode = "rate_limited"
	ErrInternalError           ErrorCode = "internal_error"
	ErrNotImplemented          ErrorCode = "not_implemented"
	ErrAuthRejected            ErrorCode = "auth_rejected"
	ErrRefused                 ErrorCode = "refused"
	ErrTrunkDown               ErrorCode = "trunk_down"
	ErrCapacityExceeded        ErrorCode = "capacity_exceeded"
	ErrDraining                ErrorCode = "draining"
	ErrNotSent                 ErrorCode = "not_sent"
)

// errorHTTPStatus is api/failure-mapping.md §5 (error_http_status in
// fixtures/failure-mapping.json).
var errorHTTPStatus = map[ErrorCode]int{
	ErrInvalidRequest:          http.StatusBadRequest,
	ErrUnauthorized:            http.StatusUnauthorized,
	ErrDestinationNotAllowed:   http.StatusForbidden,
	ErrNotFound:                http.StatusNotFound,
	ErrConflict:                http.StatusConflict,
	ErrIdempotencyConflict:     http.StatusConflict,
	ErrDIDOwnedByOtherConsumer: http.StatusConflict,
	ErrInvalidTrunkHost:        http.StatusUnprocessableEntity,
	ErrURLNotAllowed:           http.StatusUnprocessableEntity,
	ErrQuotaExceeded:           http.StatusTooManyRequests,
	ErrRateLimited:             http.StatusTooManyRequests,
	ErrInternalError:           http.StatusInternalServerError,
	ErrNotImplemented:          http.StatusNotImplemented,
	ErrAuthRejected:            http.StatusBadGateway,
	ErrRefused:                 http.StatusBadGateway,
	ErrTrunkDown:               http.StatusServiceUnavailable,
	ErrCapacityExceeded:        http.StatusServiceUnavailable,
	ErrDraining:                http.StatusServiceUnavailable,
	ErrNotSent:                 http.StatusGatewayTimeout,
}

// ErrorCodes lists every ErrorCode in contract order.
func ErrorCodes() []ErrorCode {
	return []ErrorCode{
		ErrInvalidRequest, ErrUnauthorized, ErrDestinationNotAllowed, ErrNotFound, ErrConflict,
		ErrIdempotencyConflict, ErrDIDOwnedByOtherConsumer, ErrInvalidTrunkHost, ErrURLNotAllowed,
		ErrQuotaExceeded, ErrRateLimited, ErrInternalError, ErrNotImplemented, ErrAuthRejected,
		ErrRefused, ErrTrunkDown, ErrCapacityExceeded, ErrDraining, ErrNotSent,
	}
}

// Valid reports whether c is one of the contract values.
func (c ErrorCode) Valid() bool { _, ok := errorHTTPStatus[c]; return ok }

// HTTPStatus returns the HTTP status the contract assigns to c, or 500 for
// an unknown code.
func (c ErrorCode) HTTPStatus() int {
	if s, ok := errorHTTPStatus[c]; ok {
		return s
	}
	return http.StatusInternalServerError
}

func contains[T comparable](list []T, v T) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
