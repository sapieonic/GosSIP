// Package sessionapi adapts the call manager (session.Manager) to the control API's
// backend interfaces (control.Calls and control.Drainer). It lives apart from session
// because control imports session (for the failure classifier): the adapter needs both.
package sessionapi

import (
	"context"
	"errors"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/control"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/session"
)

// Calls implements control.Calls on a session.Manager.
type Calls struct{ M *session.Manager }

var _ control.Calls = Calls{}

// Dial implements control.Calls.
func (a Calls) Dial(ctx context.Context, c core.ConsumerID, req api.CallCreateRequest) (api.Call, error) {
	v, err := a.M.Dial(ctx, c, DialRequest(req))
	if err != nil {
		return api.Call{}, dialError(err)
	}
	return dialled(v, CallToAPI)
}

// dialled converts the call Dial returned. The call is live: a panic in the conversion must
// not lose its id, or nobody could end it.
func dialled(v session.CallView, convert func(session.CallView) api.Call) (call api.Call, err error) {
	defer func() {
		if p := recover(); p != nil {
			call, err = api.Call{}, &control.Error{Code: core.ErrInternalError, InviteMaybeSent: true,
				Details: map[string]any{"call_id": v.ID}, Err: core.NewPanicError(core.ComponentSession, p)}
		}
	}()
	return convert(v), nil
}

// dialError turns a *session.Pre1xxFailure into the typed control error (with details
// call_id, q850, call_status, call_reason); other errors are already coded.
func dialError(err error) error {
	var pf *session.Pre1xxFailure
	if errors.As(err, &pf) {
		e := control.Pre1xxError(pf.CallID, pf.Pre1xx)
		e.Err = err
		return e
	}
	return err
}

// Get implements control.Calls.
func (a Calls) Get(_ context.Context, c core.ConsumerID, id string) (api.Call, error) {
	v, ok := a.M.Get(c, id)
	if !ok {
		return api.Call{}, control.NotFound("call", id)
	}
	return CallToAPI(v), nil
}

// Hangup implements control.Calls.
func (a Calls) Hangup(_ context.Context, c core.ConsumerID, id string) (api.Call, error) {
	v, err := a.M.Hangup(c, id)
	if err != nil {
		return api.Call{}, err
	}
	return CallToAPI(v), nil
}

// EndFailed implements control.Calls.
func (a Calls) EndFailed(_ context.Context, c core.ConsumerID, id string) error {
	return a.M.EndFailed(c, id)
}

// StartRecording implements control.Calls.
func (a Calls) StartRecording(_ context.Context, c core.ConsumerID, id string) (api.CallRecording, bool, error) {
	r, started, err := a.M.StartRecording(c, id)
	if err != nil {
		return api.CallRecording{}, false, err
	}
	return RecordingToAPI(r), started, nil
}

// RecordingURL implements control.Calls.
func (a Calls) RecordingURL(ctx context.Context, c core.ConsumerID, id string) (string, error) {
	return a.M.RecordingURL(ctx, c, id)
}

// Drainer implements control.Drainer on a session.Manager. The app wiring adds whatever
// else drain must do (inbound 503, exit after the deadline) around it.
type Drainer struct{ M *session.Manager }

var _ control.Drainer = Drainer{}

// Drain implements control.Drainer.
func (d Drainer) Drain(_ context.Context, deadline time.Time) (api.DrainStatus, error) {
	return DrainToAPI(d.M.Drain(deadline)), nil
}

// DrainStatus implements control.Drainer.
func (d Drainer) DrainStatus() *api.DrainStatus {
	st, ok := d.M.DrainStatus()
	if !ok {
		return nil
	}
	out := DrainToAPI(st)
	return &out
}

// DrainToAPI converts a drain status.
func DrainToAPI(st session.DrainStatus) api.DrainStatus {
	return api.DrainStatus{Draining: true, StartedAt: st.StartedAt, DeadlineAt: st.DeadlineAt, ActiveCalls: st.ActiveCalls}
}

// DialRequest converts a validated CallCreateRequest.
func DialRequest(r api.CallCreateRequest) session.DialRequest {
	out := session.DialRequest{
		To: r.To, From: r.From, TrunkID: r.TrunkId, StreamURL: r.StreamUrl, ClientRef: r.ClientRef,
	}
	if r.StreamParams != nil {
		out.StreamParams = map[string]string(*r.StreamParams)
	}
	if u := r.CallbackUrls; u != nil {
		out.CallbackURLs = callbacks.CallbackURLs{
			Default: deref(u.Default), Ringing: deref(u.Ringing), Answer: deref(u.Answer),
			Hangup: deref(u.Hangup), Recording: deref(u.Recording), InboundStatus: deref(u.InboundStatus),
		}
	}
	if r.RingTimeoutS != nil {
		out.RingTimeout = time.Duration(*r.RingTimeoutS) * time.Second
	}
	if r.MaxDurationS != nil {
		out.MaxDuration = time.Duration(*r.MaxDurationS) * time.Second
	}
	if r.Record != nil {
		out.Record = *r.Record
	}
	return out
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func ptr[T any](v T) *T { return &v }

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func int64Ptr(n int64, ok bool) *int {
	if !ok {
		return nil
	}
	return ptr(int(n))
}

// CallToAPI converts a call view to the Call schema.
func CallToAPI(v session.CallView) api.Call {
	out := api.Call{
		Id: v.ID, Consumer: string(v.Consumer), Direction: api.CommonDirection(v.Direction),
		State: api.CommonCallState(v.State), To: v.To, From: v.From, TrunkId: v.TrunkID,
		SipCallId: v.SIPCallID, Answered: v.Answered, ClientRef: v.ClientRef, Record: v.Record,
		Timings: api.CommonTimings{
			CreatedAt: v.CreatedAt, RingingAt: timePtr(v.RingingAt), AnsweredAt: timePtr(v.AnsweredAt),
			EndedAt: timePtr(v.EndedAt),
		},
	}
	if v.DID != "" {
		out.Did = ptr(v.DID)
	}
	if v.Codec != "" {
		out.Codec = ptr(api.Codec(v.Codec))
	}
	if v.SIPStatus != 0 {
		out.SipStatus = ptr(v.SIPStatus)
	}
	if v.HasQ850 {
		out.Q850 = ptr(v.Q850)
	}
	if v.Ended() {
		out.Status = ptr(api.CommonCallStatus(v.Status))
		out.EndedBy = ptr(api.CommonEndedBy(v.EndedBy))
		if v.Reason != core.ReasonNone {
			out.Reason = ptr(api.CommonCallReason(v.Reason))
		}
	} else {
		out.Timings.EndedAt = nil
	}
	if v.Recording != nil {
		out.Recording = ptr(RecordingToAPI(*v.Recording))
	}
	out.RingMs = int64Ptr(v.RingMS())
	out.TalkMs = int64Ptr(v.TalkMS())
	out.DurationS = int64Ptr(v.DurationS())
	return out
}

// RecordingToAPI converts a recording view to the CallRecording schema.
func RecordingToAPI(r session.RecordingView) api.CallRecording {
	out := api.CallRecording{
		CallId: r.CallID, Status: api.CommonRecordingStatus(r.Status), RequestedAt: r.RequestedAt,
		StartedAt: timePtr(r.StartedAt), EndedAt: timePtr(r.EndedAt),
	}
	if r.HasDuration {
		out.DurationMs = ptr(int(r.DurationMS))
	}
	if r.Bucket != "" {
		out.Bucket = ptr(r.Bucket)
	}
	if r.Key != "" {
		out.Key = ptr(r.Key)
	}
	return out
}
