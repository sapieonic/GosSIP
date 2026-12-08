package control

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/limits"
	"github.com/sapieonic/gossip/internal/session"
)

const failedCallID = "call_01KBZ3Y2A1B2C3D4E5F6G7H8J9"

// TestCreateCallErrors covers every error code POST /v1/calls can return from the call
// manager, with its HTTP status, Retry-After and details.
func TestCreateCallErrors(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		panics  bool
		status  int
		code    core.ErrorCode
		retry   string
		sip     float64
		details map[string]any
	}{
		{name: "trunk not found", err: &codedErr{code: core.ErrNotFound}, status: 404, code: core.ErrNotFound,
			details: map[string]any{"resource": "trunk", "id": agencyTrunk}},
		{name: "destination not allowed", err: &codedErr{code: core.ErrDestinationNotAllowed,
			details: map[string]any{"number": "+919812345678", "allowed_prefixes": []any{"+1"}}}, status: 403, code: core.ErrDestinationNotAllowed},
		{name: "draining", err: &codedErr{code: core.ErrDraining, retry: 120}, status: 503, code: core.ErrDraining, retry: "120"},
		{name: "trunk down", err: &Error{Code: core.ErrTrunkDown, RetryAfterS: 30}, status: 503, code: core.ErrTrunkDown, retry: "30"},
		{name: "quota channels", err: fmt.Errorf("dial: %w", &limits.QuotaError{Limit: limits.LimitConsumerChannels}),
			status: 429, code: core.ErrQuotaExceeded, retry: "1", details: map[string]any{"limit": "consumer_channels"}},
		{name: "capacity trunk cps", err: &limits.CapacityError{Limit: limits.LimitTrunkCPS},
			status: 503, code: core.ErrCapacityExceeded, retry: "1", details: map[string]any{"limit": "trunk_cps"}},
		{name: "auth rejected", err: Pre1xxError(failedCallID, session.Pre1xx{Transport: session.TransportResponse, SIPStatus: 407}),
			status: 502, code: core.ErrAuthRejected, sip: 407},
		{name: "refused busy", err: Pre1xxError(failedCallID, session.Pre1xx{Transport: session.TransportResponse, SIPStatus: 486, Q850: 17, HasQ850: true}),
			status: 502, code: core.ErrRefused, sip: 486,
			details: map[string]any{"call_id": failedCallID, "q850": float64(17), "call_status": "busy", "call_reason": nil}},
		{name: "rate limited", err: Pre1xxError(failedCallID, session.Pre1xx{Transport: session.TransportResponse, SIPStatus: 503, RetryAfter: 9000, HasRetryAfter: true}),
			status: 429, code: core.ErrRateLimited, sip: 503, retry: "3600"},
		{name: "not sent", err: Pre1xxError(failedCallID, session.Pre1xx{Transport: session.TransportNoResponse}),
			status: 504, code: core.ErrNotSent,
			details: map[string]any{"call_id": failedCallID, "q850": nil, "call_status": "failed", "call_reason": "not_sent"}},
		{name: "unexpected error", err: errors.New("boom"), status: 500, code: core.ErrInternalError},
		{name: "invalid code from backend", err: &codedErr{code: "made_up"}, status: 500, code: core.ErrInternalError},
		{name: "panic", panics: true, status: 500, code: core.ErrInternalError},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.calls.dialHook = func(context.Context, core.ConsumerID, api.CallCreateRequest) (api.Call, bool, error) {
				if tc.panics {
					panic("handler bug")
				}
				return api.Call{}, true, tc.err
			}
			r := h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t))
			expectError(t, r, tc.status, tc.code)
			if got := r.header.Get("Retry-After"); got != tc.retry {
				t.Errorf("Retry-After %q, want %q", got, tc.retry)
			}
			e := r.json(t)["error"].(map[string]any)
			if tc.retry != "" && fmt.Sprint(e["retry_after_s"]) != tc.retry {
				t.Errorf("retry_after_s %v, want %s", e["retry_after_s"], tc.retry)
			}
			if tc.sip != 0 && e["sip_status"] != tc.sip {
				t.Errorf("sip_status %v, want %v", e["sip_status"], tc.sip)
			}
			if tc.sip == 0 && e["sip_status"] != nil {
				t.Errorf("sip_status %v, want null", e["sip_status"])
			}
			for k, want := range tc.details {
				if got := r.errDetails(t)[k]; fmt.Sprint(got) != fmt.Sprint(want) {
					t.Errorf("details.%s = %v, want %v", k, got, want)
				}
			}
			if tc.code == core.ErrInternalError && e["message"] != "internal error" {
				t.Errorf("internal error leaks its cause: %v", e["message"])
			}
		})
	}
}

func TestCreateCallUnknownTrunk(t *testing.T) {
	h := newHarness(t)
	r := h.do(tokAgency, http.MethodPost, callsPath, callBody(t, agencyTrunk, "no-such-trunk"))
	expectError(t, r, http.StatusNotFound, core.ErrNotFound)
	if d := r.errDetails(t); d["resource"] != "trunk" || d["id"] != "no-such-trunk" {
		t.Errorf("details %v", d)
	}
	// Another consumer's trunk is just as unknown.
	r = h.do(tokAgency, http.MethodPost, callsPath, callBody(t, agencyTrunk, voiceTrunk))
	expectError(t, r, http.StatusNotFound, core.ErrNotFound)
}

func TestCreateCallValidation(t *testing.T) {
	h := newHarness(t)
	tests := []struct {
		name  string
		body  []byte
		hdr   []string
		field string
	}{
		{"unknown field", callBody(t, `"record": true`, `"record": true, "extra": 1`), nil, ""},
		{"ring timeout too large", callBody(t, `"ring_timeout_s": 45`, `"ring_timeout_s": 999`), nil, "ring_timeout_s"},
		{"bad number", callBody(t, `"to": "+919812345678"`, `"to": "09812345678"`), nil, "to"},
		{"plain http stream url", callBody(t, "wss://agency", "https://agency"), nil, "stream_url"},
		{"not json", []byte(`{"to":`), nil, ""},
		{"empty body", []byte{}, nil, ""},
		{"idempotency key too long", callBodyFor(t), []string{"Idempotency-Key", longKey()}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := h.do(tokAgency, http.MethodPost, callsPath, tc.body, tc.hdr...)
			expectError(t, r, http.StatusBadRequest, core.ErrInvalidRequest)
			d := r.errDetails(t)
			if d["field"] == nil || d["problem"] == nil {
				t.Errorf("details %v lack field/problem", d)
			}
			if tc.field != "" && d["field"] != tc.field {
				t.Errorf("field %v, want %s", d["field"], tc.field)
			}
		})
	}
	if n := h.calls.dialCount(); n != 0 {
		t.Errorf("invalid requests reached Dial %d times", n)
	}
}

func longKey() string {
	b := make([]byte, 256)
	for i := range b {
		b[i] = 'k'
	}
	return string(b)
}

func TestCallLifecycle(t *testing.T) {
	h := newHarness(t)
	r := h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t))
	expectStatus(t, r, http.StatusCreated)
	id := r.json(t)["id"].(string)
	path := "/v1/calls/" + id

	r = h.do(tokAgency, http.MethodGet, path, nil)
	expectStatus(t, r, http.StatusOK)
	if r.json(t)["state"] != string(core.StateDialing) {
		t.Errorf("state %v", r.json(t)["state"])
	}

	r = h.do(tokAgency, http.MethodDelete, path, nil)
	expectStatus(t, r, http.StatusAccepted)
	if r.json(t)["state"] != "ending" {
		t.Errorf("state after DELETE %v", r.json(t)["state"])
	}
	// Repeating while ending is 202 again.
	expectStatus(t, h.do(tokAgency, http.MethodDelete, path, nil), http.StatusAccepted)

	ended := h.calls.newCall(agency, func(c *api.Call) { c.State = api.CommonCallState(core.StateEnded) })
	r = h.do(tokAgency, http.MethodDelete, "/v1/calls/"+ended.Id, nil)
	expectError(t, r, http.StatusNotFound, core.ErrNotFound)
	if d := r.errDetails(t); d["resource"] != "call" || d["id"] != ended.Id {
		t.Errorf("details %v", d)
	}
	expectStatus(t, h.do(tokAgency, http.MethodGet, "/v1/calls/"+ended.Id, nil), http.StatusOK)

	r = h.do(tokAgency, http.MethodGet, "/v1/calls/call_01KBZ3XXQ6W2M5N7P9R1T3X5Y7", nil)
	expectError(t, r, http.StatusNotFound, core.ErrNotFound)
	// A malformed id names nothing that can exist: 404 (GET declares no 400).
	r = h.do(tokAgency, http.MethodGet, "/v1/calls/not-a-call-id", nil)
	expectError(t, r, http.StatusNotFound, core.ErrNotFound)
	if d := r.errDetails(t); d["resource"] != "call" || d["id"] != "not-a-call-id" {
		t.Errorf("details %v", d)
	}
}

func TestRecording(t *testing.T) {
	h := newHarness(t)
	live := h.calls.newCall(agency, nil)
	base := "/v1/calls/" + live.Id + "/recording"

	r := h.do(tokAgency, http.MethodGet, base, nil)
	expectError(t, r, http.StatusNotFound, core.ErrNotFound)

	r = h.do(tokAgency, http.MethodPost, base, nil)
	expectStatus(t, r, http.StatusAccepted)
	if r.json(t)["call_id"] != live.Id {
		t.Errorf("recording %v", r.json(t))
	}
	expectStatus(t, h.do(tokAgency, http.MethodPost, base, nil), http.StatusOK)

	r = h.do(tokAgency, http.MethodGet, base, nil)
	expectError(t, r, http.StatusConflict, core.ErrConflict)
	if r.header.Get("Retry-After") != "10" || r.errDetails(t)["recording_status"] != "recording" {
		t.Errorf("conflict %v %s", r.header, r.body)
	}

	ended := h.calls.newCall(agency, func(c *api.Call) { c.State = api.CommonCallState(core.StateEnded) })
	r = h.do(tokAgency, http.MethodPost, "/v1/calls/"+ended.Id+"/recording", nil)
	expectError(t, r, http.StatusConflict, core.ErrConflict)

	rec := decodeFixture[api.CallRecording](t, "call-recording-start-response.json")
	rec.Status = api.CommonRecordingStatusUploaded
	up := h.calls.newCall(agency, func(c *api.Call) { c.Record, c.Recording = true, &rec })
	const presigned = "https://agency-call-recordings.s3.ap-south-1.amazonaws.com/gossip/x.wav?X-Amz-Signature=abc"
	h.calls.recURL[up.Id] = presigned
	r = h.do(tokAgency, http.MethodGet, "/v1/calls/"+up.Id+"/recording", nil)
	expectStatus(t, r, http.StatusFound)
	if r.header.Get("Location") != presigned || len(r.body) != 0 {
		t.Errorf("redirect Location %q body %q", r.header.Get("Location"), r.body)
	}

	// Other consumers cannot see it.
	r = h.do(tokVoice, http.MethodGet, "/v1/calls/"+up.Id+"/recording", nil)
	expectError(t, r, http.StatusNotFound, core.ErrNotFound)
	r = h.do(tokVoice, http.MethodPost, base, nil)
	expectError(t, r, http.StatusNotFound, core.ErrNotFound)
}

func TestHandoff(t *testing.T) {
	h := newHarness(t)
	own := h.calls.newCall(agency, nil)
	body := []byte(`{"target_consumer":"voice-core","stream_url":"wss://voice.internal.example/media/x"}`)

	r := h.do(tokAgency, http.MethodPost, "/v1/calls/"+own.Id+"/handoff", body)
	expectError(t, r, http.StatusNotImplemented, core.ErrNotImplemented)
	r = h.do(tokVoice, http.MethodPost, "/v1/calls/"+own.Id+"/handoff", body)
	expectError(t, r, http.StatusNotFound, core.ErrNotFound)
	r = h.do(tokAgency, http.MethodPost, "/v1/calls/call_01KBZ3XXQ6W2M5N7P9R1T3X5Y7/handoff", body)
	expectError(t, r, http.StatusNotFound, core.ErrNotFound)
	r = h.do("", http.MethodPost, "/v1/calls/"+own.Id+"/handoff", body)
	expectError(t, r, http.StatusUnauthorized, core.ErrUnauthorized)
	// The reserved operation does not look at the body (it declares no 400).
	r = h.do(tokAgency, http.MethodPost, "/v1/calls/"+own.Id+"/handoff", []byte(`{"nope":1}`))
	expectError(t, r, http.StatusNotImplemented, core.ErrNotImplemented)
	r = h.do(tokAgency, http.MethodPost, "/v1/calls/bad-id/handoff", body)
	expectError(t, r, http.StatusNotFound, core.ErrNotFound)
}
