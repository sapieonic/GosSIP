package control

import (
	"context"
	"net/http"
	"strings"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
)

// consumerOf returns the authenticated consumer of a consumer path. The auth middleware has
// already refused other roles; this is defence in depth.
func consumerOf(ctx context.Context) (core.ConsumerID, error) {
	p, ok := PrincipalFrom(ctx)
	if !ok || p.Role != RoleConsumer || p.Consumer == "" {
		return "", errUnauthorised("this path needs a consumer token")
	}
	return p.Consumer, nil
}

// scopeNotFound fills details.resource and details.id of a not_found error that has none.
func scopeNotFound(err error, resource, id string) error {
	e := toError(err)
	if e.Code == core.ErrNotFound && len(e.Details) == 0 {
		nf := NotFound(resource, id)
		nf.Err = err
		return nf
	}
	return err
}

// checkCallURLs applies the consumer URL allowlist to a dial request.
func (s *Server) checkCallURLs(c core.ConsumerID, req *api.CallCreateRequest) error {
	if err := s.urls.check(c, "stream_url", req.StreamUrl, kindWebSocket); err != nil {
		return err
	}
	if cb := req.CallbackUrls; cb != nil {
		for _, f := range []struct {
			name string
			url  *string
		}{
			{"callback_urls.default", cb.Default},
			{"callback_urls.ringing", cb.Ringing},
			{"callback_urls.answer", cb.Answer},
			{"callback_urls.hangup", cb.Hangup},
			{"callback_urls.recording", cb.Recording},
			{"callback_urls.inbound-status", cb.InboundStatus},
		} {
			if f.url == nil {
				continue
			}
			if err := s.urls.check(c, f.name, *f.url, kindHTTP); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkExpectedBoot refuses a dial meant for another process of the edge (ADR 0046). The
// idempotency keys of an earlier process are gone, so a request repeated after a restart
// would otherwise be a new dial. It comes before the key is looked up, so a refusal leaves
// the key unused.
func (s *Server) checkExpectedBoot(c core.ConsumerID, want *string) error {
	if want == nil {
		return nil
	}
	if *want == "" { // the validator lets an empty header pass, like an empty Idempotency-Key
		return &Error{Code: core.ErrInvalidRequest, Message: ExpectedBootIDHeader + " is empty",
			Details: map[string]any{"field": ExpectedBootIDHeader, "problem": "pattern"}}
	}
	if *want != s.opts.BootID { // guard:M68 a dial repeated after a restart is not dialled again
		s.opts.Metrics.IdempotencyHit(string(c), "boot_id_mismatch")
		return &Error{Code: core.ErrIdempotencyConflict,
			Message: ExpectedBootIDHeader + " is not the boot id of this process",
			Details: map[string]any{"reason": "boot_id_mismatch"}}
	}
	return nil
}

func (h *strict) CreateCall(ctx context.Context, req api.CreateCallRequestObject) (api.CreateCallResponseObject, error) {
	s := h.s
	c, err := consumerOf(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, &Error{Code: core.ErrInvalidRequest, Details: map[string]any{"field": "body", "problem": "required"}}
	}
	if err := s.checkExpectedBoot(c, req.Params.XGossipExpectedBootId); err != nil {
		return nil, err
	}
	if req.Params.IdempotencyKey == nil {
		return s.dial(ctx, c, req.Body), nil
	}
	// A header that is present but empty (or only white space, which the server trims) is
	// not "no key": the contract's pattern is 1–255 characters, and treating it as absent
	// would silently drop the client's retry protection (ADR 0041).
	key := *req.Params.IdempotencyKey
	if key == "" {
		return nil, &Error{Code: core.ErrInvalidRequest, Message: "Idempotency-Key is empty",
			Details: map[string]any{"field": "Idempotency-Key", "problem": "pattern"}}
	}
	res, stored := s.idem.begin(c, key, bodyHash(rawBodyFrom(ctx)))
	switch res {
	case idemReplay:
		s.opts.Metrics.IdempotencyHit(string(c), "replayed")
		stored.header.Set("Idempotent-Replayed", "true")
		return stored, nil
	case idemBodyMismatch:
		s.opts.Metrics.IdempotencyHit(string(c), "body_mismatch")
		return nil, &Error{Code: core.ErrIdempotencyConflict, Message: "Idempotency-Key was used with a different body",
			Details: map[string]any{"reason": "body_mismatch"}}
	case idemInProgress:
		s.opts.Metrics.IdempotencyHit(string(c), "in_progress")
		return nil, &Error{Code: core.ErrIdempotencyConflict, Message: "the first request with this Idempotency-Key is still in progress",
			RetryAfterS: 1, Details: map[string]any{"reason": "in_progress"}}
	}
	// abort is a no-op after finish; the deferred call also releases the marker if the
	// handler panics before the dial, so the key never stays "in progress" forever.
	defer s.idem.abort(c, key)
	resp := s.dial(ctx, c, req.Body)
	if resp.storable {
		s.idem.finish(c, key, resp.response)
	}
	return resp, nil
}

// dialResponse is a rendered POST /v1/calls outcome and whether it is stored under an
// Idempotency-Key: a 201, or an error after which an INVITE cannot be ruled out. A repeat
// then replays it instead of calling the same person again (ADR 0046).
type dialResponse struct {
	*response
	storable bool
}

func (s *Server) dial(ctx context.Context, c core.ConsumerID, body *api.CallCreateRequest) (out dialResponse) {
	if err := s.checkCallURLs(c, body); err != nil {
		return dialResponse{response: s.errorResponse(ctx, err)}
	}
	callID := "" // the call Dial returned
	defer func() {
		// From here on nobody can tell whether an INVITE left before the panic.
		if v := recover(); v != nil {
			pe := core.NewPanicError("control", v)
			pe.Log(s.log, "control: panic in a dial", "request_id", RequestIDFrom(ctx), "call_id", callID)
			out = s.failedDial(ctx, c, inviteMaybeSent(callID, pe))
		}
	}()
	// The dial outcome must be known even if the client goes away: once the INVITE is out,
	// the result is stored for the Idempotency-Key. The manager bounds its own wait.
	call, err := s.opts.Calls.Dial(context.WithoutCancel(ctx), c, *body)
	if err != nil {
		return s.failedDial(ctx, c, toError(scopeNotFound(err, "trunk", body.TrunkId)))
	}
	callID = call.Id
	resp, err := jsonResponse(http.StatusCreated, call)
	if err != nil {
		return s.failedDial(ctx, c, inviteMaybeSent(callID, err))
	}
	resp.header.Set("Location", "/v1/calls/"+call.Id)
	return dialResponse{response: resp, storable: true}
}

// inviteMaybeSent is the internal_error of a dial that failed when an INVITE could no longer
// be ruled out. callID is "" when no call is known.
func inviteMaybeSent(callID string, err error) *Error {
	e := &Error{Code: core.ErrInternalError, Message: "internal error", InviteMaybeSent: true, Err: err}
	if callID != "" {
		e.Details = map[string]any{"call_id": callID}
	}
	return e
}

// failedDial renders the error of a dial, with what is known about its INVITE when the edge
// itself failed, and decides whether the key keeps it. The consumer
// takes a 500 for a failure and will not hang up, so a call that may be left behind it is
// ended here; its hangup callback follows as for any call.
func (s *Server) failedDial(ctx context.Context, c core.ConsumerID, e *Error) dialResponse {
	switch {
	case e.Code != core.ErrInternalError:
	case e.InviteMaybeSent:
		d := map[string]any{"reason": "invite_maybe_sent"}
		if id, ok := e.Details["call_id"].(string); ok && id != "" {
			d["call_id"] = id
			go s.endCall(context.WithoutCancel(ctx), c, id)
		}
		e.Details = d
	case e.InviteNotSent:
		e.Details = map[string]any{"reason": "invite_not_sent"}
	}
	// guard:M69 an outcome after which an INVITE cannot be ruled out keeps the key
	return dialResponse{response: s.errorResponse(ctx, e), storable: postSendCodes[e.Code] || e.InviteMaybeSent}
}

// endCall ends a call with internal_error, whatever is wrong with it. A call that has already
// ended is not found, which is as good.
func (s *Server) endCall(ctx context.Context, c core.ConsumerID, id string) {
	defer func() {
		if v := recover(); v != nil {
			core.NewPanicError("control", v).Log(s.log, "control: panic ending a call after a failed dial", "call_id", id)
		}
	}()
	if err := s.opts.Calls.EndFailed(ctx, c, id); err != nil && toError(err).Code != core.ErrNotFound {
		s.log.ErrorContext(ctx, "control: ending a call after a failed dial", "call_id", id, "error", err)
	}
}

// errorResponse renders err like writeError, for handlers that must keep the rendered bytes.
func (s *Server) errorResponse(ctx context.Context, err error) *response {
	e := toError(err)
	if e.Code == core.ErrInternalError {
		s.log.ErrorContext(ctx, "control: request failed", "request_id", RequestIDFrom(ctx), "error", err)
	}
	return e.render()
}

func (h *strict) GetCall(ctx context.Context, req api.GetCallRequestObject) (api.GetCallResponseObject, error) {
	c, err := consumerOf(ctx)
	if err != nil {
		return nil, err
	}
	call, err := h.s.opts.Calls.Get(ctx, c, req.CallId)
	if err != nil {
		return nil, scopeNotFound(err, "call", req.CallId)
	}
	return jsonResponse(http.StatusOK, call)
}

func (h *strict) HangUpCall(ctx context.Context, req api.HangUpCallRequestObject) (api.HangUpCallResponseObject, error) {
	c, err := consumerOf(ctx)
	if err != nil {
		return nil, err
	}
	call, err := h.s.opts.Calls.Hangup(ctx, c, req.CallId)
	if err != nil {
		return nil, scopeNotFound(err, "call", req.CallId)
	}
	return jsonResponse(http.StatusAccepted, call)
}

func (h *strict) StartRecording(ctx context.Context, req api.StartRecordingRequestObject) (api.StartRecordingResponseObject, error) {
	c, err := consumerOf(ctx)
	if err != nil {
		return nil, err
	}
	rec, started, err := h.s.opts.Calls.StartRecording(ctx, c, req.CallId)
	if err != nil {
		return nil, scopeNotFound(err, "call", req.CallId)
	}
	status := http.StatusOK
	if started {
		status = http.StatusAccepted
	}
	return jsonResponse(status, rec)
}

func (h *strict) GetRecording(ctx context.Context, req api.GetRecordingRequestObject) (api.GetRecordingResponseObject, error) {
	c, err := consumerOf(ctx)
	if err != nil {
		return nil, err
	}
	u, err := h.s.opts.Calls.RecordingURL(ctx, c, req.CallId)
	if err != nil {
		return nil, scopeNotFound(err, "recording", req.CallId)
	}
	if u == "" {
		return nil, &Error{Code: core.ErrInternalError, Message: "empty recording URL"}
	}
	resp := &response{status: http.StatusFound, header: http.Header{}}
	resp.header.Set("Location", u)
	return resp, nil
}

// HandoffCall is reserved (ADR 0014). Requests are answered by handoffMiddleware before
// body validation; this method gives the same answer if one ever gets here.
func (h *strict) HandoffCall(ctx context.Context, req api.HandoffCallRequestObject) (api.HandoffCallResponseObject, error) {
	return nil, h.s.handoff(ctx, req.CallId)
}

// handoff checks that the caller owns the call (404 otherwise), then refuses with 501
// not_implemented. It always returns an error.
func (s *Server) handoff(ctx context.Context, callID string) error {
	c, err := consumerOf(ctx)
	if err != nil {
		return err
	}
	if _, err := s.opts.Calls.Get(ctx, c, callID); err != nil {
		return scopeNotFound(err, "call", callID)
	}
	return &Error{Code: core.ErrNotImplemented, Message: "call handoff is reserved and not implemented yet"}
}

// handoffMiddleware answers POST /v1/calls/{call_id}/handoff after authentication and the
// path check but before body validation: the reserved operation declares only 401, 404 and
// 501, so the body is not looked at.
func (s *Server) handoffMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(r.URL.Path, "/") // "", "v1", "calls", id, "handoff"
		if r.Method != http.MethodPost || len(parts) != 5 || parts[1] != "v1" || parts[2] != "calls" || parts[4] != "handoff" {
			next.ServeHTTP(w, r)
			return
		}
		s.writeError(w, r, s.handoff(r.Context(), parts[3]))
	})
}
