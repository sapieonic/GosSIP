package session

import (
	"github.com/sapieonic/gossip/internal/core"
)

// Ending says how a call ended, in the terms of api/failure-mapping.md §2
// and §3. The values equal the `context` strings of
// api/fixtures/failure-mapping.json.
type Ending string

// Endings. Rule 1 (the edge or the consumer ended the call) unless noted.
const (
	// EndFinalResponse: a final non-2xx response to our INVITE that we did
	// not provoke (rule 3).
	EndFinalResponse Ending = "final_response"
	// EndRemoteBye: the trunk sent BYE after answer (rule 2).
	EndRemoteBye Ending = "remote_bye"

	EndConsumerDeleteBeforeAnswer Ending = "consumer_delete_before_answer"
	EndConsumerDeleteCrossed200   Ending = "consumer_delete_crossed_200"
	EndConsumerDeleteAfterAnswer  Ending = "consumer_delete_after_answer"
	EndRingTimeout                Ending = "ring_timeout"
	EndRingTimeoutNoFinal         Ending = "ring_timeout_no_final"
	EndRingTimeoutCrossed200      Ending = "ring_timeout_crossed_200"
	EndMaxDuration                Ending = "max_duration"
	EndMediaTimeout               Ending = "media_timeout"
	EndSessionExpired             Ending = "session_expired"
	EndStreamLost                 Ending = "stream_lost"
	EndStreamUnavailable          Ending = "stream_unavailable"
	EndDrainAnswered              Ending = "drain_deadline_answered"
	EndDrainUnanswered            Ending = "drain_deadline_unanswered"
	EndTransportErrorBeforeAnswer Ending = "transport_error_before_answer"
	EndTransportErrorAfterAnswer  Ending = "transport_error_after_answer"
	EndInternalErrorBeforeAnswer  Ending = "internal_error_before_answer"
	EndInternalErrorAfterAnswer   Ending = "internal_error_after_answer"
	// EndAnswerUnusable: the call was answered without an SDP answer the
	// edge can use (the trunk's 2xx, or the caller's ACK to our offerless
	// 200); the edge ACKed it and sent BYE (cause 88). No final non-2xx
	// response exists, the call never connected.
	EndAnswerUnusable Ending = "answer_unusable"
	// EndEdgeRestart: the edge process died with the call answered; its next start ended
	// the trunk leg from the crash-recovery journal (Manager.RecoverDialogs, ADR 0030).
	EndEdgeRestart Ending = "edge_restart"

	// Inbound only (§3).
	EndInboundConsumerReject     Ending = "inbound_consumer_reject"
	EndInboundOfferTimeout       Ending = "inbound_offer_timeout"
	EndInboundOfferInvalidAnswer Ending = "inbound_offer_invalid_answer"
	EndInboundOfferFallback      Ending = "inbound_offer_timeout_fallback"
	EndInboundFallbackRemoteBye  Ending = "inbound_fallback_remote_bye"
	EndInboundCallerCancel       Ending = "inbound_caller_cancel"
	// EndInboundCodecReject: the caller's offer had no G.711 (or was malformed); the edge
	// answered 488 (400). Fixture row in_codec_reject.
	EndInboundCodecReject Ending = "inbound_codec_reject"
	// EndInboundFallbackConsumerDelete: the consumer deleted the call while the fallback
	// clip played. Fixture row in_fallback_consumer_delete.
	EndInboundFallbackConsumerDelete Ending = "inbound_fallback_consumer_delete"
)

// Outcome describes how a call ended, as input to Classify.
type Outcome struct {
	Direction core.Direction
	Ending    Ending
	// SIPStatus is the final non-2xx status of the INVITE, 0 when none.
	// Only EndFinalResponse reads it.
	SIPStatus int
	// Q850 is the cause received from the trunk; valid when HasQ850. Only
	// EndFinalResponse reads it; for other endings it is reported, not used.
	Q850    int
	HasQ850 bool
}

// Result is the classified outcome of a call.
type Result struct {
	Status   core.Status
	Reason   core.Reason
	EndedBy  core.EndedBy
	Answered bool
}

// fixed holds the rule 1, rule 2 and inbound rows, which ignore SIP status
// and Q.850 cause.
var fixed = map[Ending]Result{
	EndRemoteBye:                  {core.StatusCompleted, core.ReasonNone, core.EndedByRemote, true},
	EndConsumerDeleteBeforeAnswer: {core.StatusCanceled, core.ReasonNone, core.EndedByLocal, false},
	EndConsumerDeleteCrossed200:   {core.StatusCanceled, core.ReasonNone, core.EndedByLocal, false},
	EndConsumerDeleteAfterAnswer:  {core.StatusCompleted, core.ReasonNone, core.EndedByLocal, true},
	EndRingTimeout:                {core.StatusNoAnswer, core.ReasonRingTimeout, core.EndedBySystem, false},
	EndRingTimeoutNoFinal:         {core.StatusNoAnswer, core.ReasonRingTimeout, core.EndedBySystem, false},
	EndRingTimeoutCrossed200:      {core.StatusNoAnswer, core.ReasonRingTimeout, core.EndedBySystem, false},
	EndMaxDuration:                {core.StatusCompleted, core.ReasonMaxDuration, core.EndedBySystem, true},
	EndMediaTimeout:               {core.StatusCompleted, core.ReasonMediaTimeout, core.EndedBySystem, true},
	EndSessionExpired:             {core.StatusCompleted, core.ReasonSessionExpired, core.EndedBySystem, true},
	EndStreamLost:                 {core.StatusCompleted, core.ReasonStreamLost, core.EndedBySystem, true},
	EndStreamUnavailable:          {core.StatusCompleted, core.ReasonStreamUnavailable, core.EndedBySystem, true},
	EndDrainAnswered:              {core.StatusCompleted, core.ReasonSystemShutdown, core.EndedBySystem, true},
	EndDrainUnanswered:            {core.StatusCanceled, core.ReasonSystemShutdown, core.EndedBySystem, false},
	EndTransportErrorBeforeAnswer: {core.StatusFailed, core.ReasonTransportError, core.EndedBySystem, false},
	EndTransportErrorAfterAnswer:  {core.StatusCompleted, core.ReasonTransportError, core.EndedBySystem, true},
	EndInternalErrorBeforeAnswer:  {core.StatusFailed, core.ReasonInternalError, core.EndedBySystem, false},
	EndInternalErrorAfterAnswer:   {core.StatusCompleted, core.ReasonInternalError, core.EndedBySystem, true},
	EndAnswerUnusable:             {core.StatusFailed, core.ReasonMediaNotAcceptable, core.EndedBySystem, false},
	EndEdgeRestart:                {core.StatusCompleted, core.ReasonEdgeRestart, core.EndedBySystem, true},
	EndInboundConsumerReject:      {core.StatusCanceled, core.ReasonDeclined, core.EndedByLocal, false},
	EndInboundOfferTimeout:        {core.StatusNoAnswer, core.ReasonOfferTimeout, core.EndedBySystem, false},
	EndInboundOfferInvalidAnswer:  {core.StatusNoAnswer, core.ReasonOfferTimeout, core.EndedBySystem, false},
	EndInboundOfferFallback:       {core.StatusCompleted, core.ReasonFallbackPlayed, core.EndedBySystem, true},
	EndInboundFallbackRemoteBye:   {core.StatusCompleted, core.ReasonFallbackPlayed, core.EndedByRemote, true},
	EndInboundCallerCancel:        {core.StatusCanceled, core.ReasonNone, core.EndedByRemote, false},
	EndInboundCodecReject:         {core.StatusFailed, core.ReasonMediaNotAcceptable, core.EndedBySystem, false},

	EndInboundFallbackConsumerDelete: {core.StatusCompleted, core.ReasonFallbackPlayed, core.EndedByLocal, true},
}

// Classify maps how a call ended to its status, reason, ended_by and
// answered fields (api/failure-mapping.md §2 and §3). It is pure. An
// unknown Ending is classified as an internal error before answer.
func Classify(in Outcome) Result {
	if in.Ending == EndFinalResponse {
		st, r := classifyFinal(in.SIPStatus, in.Q850, in.HasQ850)
		return Result{Status: st, Reason: r, EndedBy: core.EndedByRemote}
	}
	if res, ok := fixed[in.Ending]; ok {
		return res
	}
	return fixed[EndInternalErrorBeforeAnswer]
}

type statusReason struct {
	status core.Status
	reason core.Reason
}

// q850Informative is table A: causes that decide the outcome over the SIP
// code. Generic causes (16, 31, 127) and unknown ones are absent.
var q850Informative = map[int]statusReason{
	17: {core.StatusBusy, core.ReasonNone},
	18: {core.StatusNoAnswer, core.ReasonNone},
	19: {core.StatusNoAnswer, core.ReasonNone},
	20: {core.StatusNoAnswer, core.ReasonNone},
	21: {core.StatusCanceled, core.ReasonDeclined},
	1:  {core.StatusFailed, core.ReasonInvalidNumber},
	2:  {core.StatusFailed, core.ReasonInvalidNumber},
	3:  {core.StatusFailed, core.ReasonInvalidNumber},
	22: {core.StatusFailed, core.ReasonInvalidNumber},
	28: {core.StatusFailed, core.ReasonInvalidNumber},
	34: {core.StatusFailed, core.ReasonCarrierCongestion},
	38: {core.StatusFailed, core.ReasonCarrierCongestion},
	41: {core.StatusFailed, core.ReasonCarrierCongestion},
	42: {core.StatusFailed, core.ReasonCarrierCongestion},
	44: {core.StatusFailed, core.ReasonCarrierCongestion},
	47: {core.StatusFailed, core.ReasonCarrierCongestion},
	58: {core.StatusFailed, core.ReasonMediaNotAcceptable},
	65: {core.StatusFailed, core.ReasonMediaNotAcceptable},
	88: {core.StatusFailed, core.ReasonMediaNotAcceptable},
}

// sipCodes is table B.
var sipCodes = map[int]statusReason{
	486: {core.StatusBusy, core.ReasonNone},
	600: {core.StatusBusy, core.ReasonNone},
	480: {core.StatusNoAnswer, core.ReasonNone},
	408: {core.StatusNoAnswer, core.ReasonNone},
	487: {core.StatusCanceled, core.ReasonNone},
	603: {core.StatusCanceled, core.ReasonDeclined},
	404: {core.StatusFailed, core.ReasonInvalidNumber},
	410: {core.StatusFailed, core.ReasonInvalidNumber},
	484: {core.StatusFailed, core.ReasonInvalidNumber},
	485: {core.StatusFailed, core.ReasonInvalidNumber},
	604: {core.StatusFailed, core.ReasonInvalidNumber},
	488: {core.StatusFailed, core.ReasonMediaNotAcceptable},
	415: {core.StatusFailed, core.ReasonMediaNotAcceptable},
	606: {core.StatusFailed, core.ReasonMediaNotAcceptable},
	429: {core.StatusFailed, core.ReasonRateLimited},
}

// classifyFinal is rule 3 for a final non-2xx response to our INVITE.
func classifyFinal(code, q850 int, hasQ850 bool) (core.Status, core.Reason) {
	// 1. Authentication rejected; the cause is ignored.
	if code == 401 || code == 407 {
		return core.StatusFailed, core.ReasonAuthRejected
	}
	// 2. An informative Q.850 cause wins over the SIP code.
	if hasQ850 {
		if sr, ok := q850Informative[q850]; ok {
			return sr.status, sr.reason
		}
	}
	// 3. Table B.
	if sr, ok := sipCodes[code]; ok {
		return sr.status, sr.reason
	}
	// 4. Table C: class defaults.
	switch {
	case code >= 300 && code < 500:
		return core.StatusFailed, core.ReasonRefused
	case code >= 500 && code < 600:
		return core.StatusFailed, core.ReasonCarrierCongestion
	case code >= 600 && code < 700:
		return core.StatusFailed, core.ReasonRefused
	}
	// Not a final failure response: a caller bug.
	return core.StatusFailed, core.ReasonInternalError
}

// TransportResult is what happened to an INVITE before any 1xx.
type TransportResult string

// Transport results (the `transport_result` values of failure-mapping.json).
const (
	// TransportNoResponse: nothing within the dial response timeout.
	TransportNoResponse TransportResult = "no_response"
	// TransportDNSFailure: the trunk host did not resolve.
	TransportDNSFailure TransportResult = "dns_failure"
	// TransportConnectFailure: TCP connect failed.
	TransportConnectFailure TransportResult = "connect_failure"
	// TransportError: TCP reset, ICMP unreachable or a send error.
	TransportError TransportResult = "transport_error"
	// TransportResponse: a final non-2xx response arrived first.
	TransportResponse TransportResult = "response"
)

// Pre1xx describes an outbound attempt that ended before any 1xx.
type Pre1xx struct {
	Transport TransportResult
	// SIPStatus is the final response code when Transport is TransportResponse.
	SIPStatus int
	Q850      int
	HasQ850   bool
	// RetryAfter is the Retry-After header in seconds; valid when HasRetryAfter.
	RetryAfter    int
	HasRetryAfter bool
}

// Pre1xxResult is the typed control API error for a pre-1xx failure plus
// the status the call keeps for GET (api/failure-mapping.md §4).
type Pre1xxResult struct {
	Code       core.ErrorCode
	HTTPStatus int
	// SIPStatus is error.sip_status, 0 for null.
	SIPStatus int
	// RetryAfterS is retry_after_s, 0 for null.
	RetryAfterS int
	// Call is the call's classification (details.call_status / call_reason).
	Call Result
}

// Retry-After clamp (api/failure-mapping.md §4).
const (
	minRetryAfter = 1
	maxRetryAfter = 3600
)

// Pre1xxError maps a failure before any 1xx to the typed error of
// POST /v1/calls (api/failure-mapping.md §4). It is pure.
func Pre1xxError(in Pre1xx) Pre1xxResult {
	if in.Transport != TransportResponse {
		return Pre1xxResult{
			Code:       core.ErrNotSent,
			HTTPStatus: core.ErrNotSent.HTTPStatus(),
			Call:       Result{Status: core.StatusFailed, Reason: core.ReasonNotSent, EndedBy: core.EndedBySystem},
		}
	}
	res := Pre1xxResult{
		Code:      core.ErrRefused,
		SIPStatus: in.SIPStatus,
		Call:      Classify(Outcome{Direction: core.DirectionOutbound, Ending: EndFinalResponse, SIPStatus: in.SIPStatus, Q850: in.Q850, HasQ850: in.HasQ850}),
	}
	switch {
	case in.SIPStatus == 401 || in.SIPStatus == 407:
		res.Code = core.ErrAuthRejected
	case in.SIPStatus == 429:
		res.Code = core.ErrRateLimited
		res.RetryAfterS = minRetryAfter
		if in.HasRetryAfter {
			res.RetryAfterS = clampRetryAfter(in.RetryAfter)
		}
	case in.SIPStatus == 503 && in.HasRetryAfter:
		res.Code = core.ErrRateLimited
		res.RetryAfterS = clampRetryAfter(in.RetryAfter)
	}
	res.HTTPStatus = res.Code.HTTPStatus()
	return res
}

func clampRetryAfter(s int) int {
	return min(max(s, minRetryAfter), maxRetryAfter)
}
