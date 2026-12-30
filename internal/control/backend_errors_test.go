package control

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
)

var errBackend = errors.New("backend: store unavailable")

// failing is every backend failing with a plain (uncoded) error, as a broken store would.
type failing struct{ err error }

func (f failing) Dial(context.Context, core.ConsumerID, api.CallCreateRequest) (api.Call, error) {
	return api.Call{}, f.err
}
func (f failing) Get(context.Context, core.ConsumerID, string) (api.Call, error) {
	return api.Call{}, f.err
}
func (f failing) Hangup(context.Context, core.ConsumerID, string) (api.Call, error) {
	return api.Call{}, f.err
}
func (f failing) EndFailed(context.Context, core.ConsumerID, string) error { return f.err }
func (f failing) StartRecording(context.Context, core.ConsumerID, string) (api.CallRecording, bool, error) {
	return api.CallRecording{}, false, f.err
}
func (f failing) RecordingURL(context.Context, core.ConsumerID, string) (string, error) {
	return "", f.err
}

type failingTrunks struct{ err error }

func (f failingTrunks) Put(context.Context, core.ConsumerID, string, api.TrunkPutRequest) (api.Trunk, bool, error) {
	return api.Trunk{}, false, f.err
}
func (f failingTrunks) Get(context.Context, core.ConsumerID, string) (api.Trunk, error) {
	return api.Trunk{}, f.err
}
func (f failingTrunks) Delete(context.Context, core.ConsumerID, string) error { return f.err }
func (f failingTrunks) List(context.Context, core.ConsumerID, Page) (api.TrunkList, error) {
	return api.TrunkList{}, f.err
}
func (f failingTrunks) Check(context.Context, core.ConsumerID, string) (api.TrunkCheckResult, error) {
	return api.TrunkCheckResult{}, f.err
}
func (failingTrunks) Health(context.Context, core.ConsumerID, bool) []api.TrunkHealth { return nil }

type failingDIDs struct{ err error }

func (f failingDIDs) Put(context.Context, core.ConsumerID, string, api.DidPutRequest) (api.Did, bool, error) {
	return api.Did{}, false, f.err
}
func (f failingDIDs) Get(context.Context, core.ConsumerID, string) (api.Did, error) {
	return api.Did{}, f.err
}
func (f failingDIDs) Delete(context.Context, core.ConsumerID, string) error { return f.err }
func (f failingDIDs) List(context.Context, core.ConsumerID, DIDFilter) (api.DidList, error) {
	return api.DidList{}, f.err
}

type failingDrainer struct {
	err      error
	notDrain bool
}

func (f failingDrainer) Drain(_ context.Context, d time.Time) (api.DrainStatus, error) {
	if f.notDrain {
		return api.DrainStatus{DeadlineAt: d}, nil
	}
	return api.DrainStatus{}, f.err
}
func (failingDrainer) DrainStatus() *api.DrainStatus { return nil }

// TestBackendErrorsOnEveryOperation: a backend error is answered by the operation with
// the right shape: an uncoded error is 500 internal_error, logged with its cause and never
// leaked to the client, for every operation.
func TestBackendErrorsOnEveryOperation(t *testing.T) {
	const callPath = "/v1/calls/call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"
	type op struct {
		tok, method, path string
		body              []byte
	}
	ops := func(t *testing.T) []op {
		return []op{
			{tokAgency, http.MethodPost, callsPath, callBody(t)},
			{tokAgency, http.MethodGet, callPath, nil},
			{tokAgency, http.MethodDelete, callPath, nil},
			{tokAgency, http.MethodPost, callPath + "/recording", nil},
			{tokAgency, http.MethodGet, callPath + "/recording", nil},
			{tokAgency, http.MethodGet, "/v1/trunks", nil},
			{tokAgency, http.MethodPut, trunkPath, fixture(t, "trunk-put-request.json")},
			{tokAgency, http.MethodGet, trunkPath, nil},
			{tokAgency, http.MethodDelete, trunkPath, nil},
			{tokAgency, http.MethodPost, trunkPath + "/check", nil},
			{tokVoice, http.MethodGet, "/v1/dids", nil},
			{tokVoice, http.MethodPut, "/v1/dids/" + didNumber, fixture(t, "did-put-request.json")},
			{tokVoice, http.MethodGet, "/v1/dids/" + didNumber, nil},
			{tokVoice, http.MethodDelete, "/v1/dids/" + didNumber, nil},
		}
	}
	t.Run("uncoded", func(t *testing.T) {
		var logs bytes.Buffer
		h := newHarness(t, func(o *Options) {
			o.Calls, o.Trunks, o.DIDs = failing{errBackend}, failingTrunks{errBackend}, failingDIDs{errBackend}
			o.Drainer = failingDrainer{err: errBackend}
			o.Logger = slog.New(slog.NewTextHandler(&logs, nil))
		})
		for _, op := range append(ops(t), op{tokAdmin, http.MethodPost, drainPath, []byte(`{}`)}) {
			r := h.do(op.tok, op.method, op.path, op.body)
			expectError(t, r, http.StatusInternalServerError, core.ErrInternalError)
			if strings.Contains(string(r.body), "store unavailable") {
				t.Errorf("%s %s leaks the cause: %s", op.method, op.path, r.body)
			}
		}
		if n := strings.Count(logs.String(), "store unavailable"); n < 15 {
			t.Errorf("causes logged %d times, want every one:\n%s", n, logs.String())
		}
	})
	t.Run("drain that does not start", func(t *testing.T) {
		h := newHarness(t, func(o *Options) { o.Drainer = failingDrainer{notDrain: true} })
		expectError(t, h.do(tokAdmin, http.MethodPost, drainPath, []byte(`{}`)), http.StatusInternalServerError, core.ErrInternalError)
	})
}

// TestBodyLimit: a request body above 1 MiB is refused before it is parsed, with
// invalid_request naming the body, and one just under the limit reaches validation.
func TestBodyLimit(t *testing.T) {
	h := newHarness(t)
	big := append([]byte(`{"to":"`), bytes.Repeat([]byte("1"), maxBodyBytes)...)
	r := h.do(tokAgency, http.MethodPost, callsPath, big)
	expectError(t, r, http.StatusBadRequest, core.ErrInvalidRequest)
	if d := r.errDetails(t); d["field"] != "body" || d["problem"] != "too_large_or_unreadable" {
		t.Errorf("details %v", d)
	}
	if h.calls.dialCount() != 0 {
		t.Error("dialled with an oversized body")
	}
	under := append(bytes.Repeat([]byte(" "), maxBodyBytes-len(callBody(t))), callBody(t)...)
	if r := h.do(tokAgency, http.MethodPost, callsPath, under); r.status != http.StatusCreated {
		t.Errorf("body of exactly the limit: %d %s", r.status, r.body)
	}
}

func TestOptionsFromConfig(t *testing.T) {
	cfg := config.Config{
		AdminToken: "admin", DrainDeadline: 42 * time.Second, AllowInsecureURLs: true,
		IdempotencyKeysPerConsumer: 7,
		ControlAddr:                netip.MustParseAddrPort("127.0.0.1:8080"),
		Consumers: map[core.ConsumerID]config.Consumer{
			"voice-core": {Tokens: []core.Secret{"v"}},
			"agency":     {ID: "agency", Tokens: []core.Secret{"a"}},
		},
	}
	o := OptionsFromConfig(cfg)
	if len(o.Consumers) != 2 || o.Consumers[0].ID != "agency" || o.Consumers[1].ID != "voice-core" {
		t.Errorf("consumers %+v (want sorted, ids filled)", o.Consumers)
	}
	if o.AdminToken != "admin" || o.DrainDeadline != 42*time.Second || !o.AllowInsecureURLs || o.IdempotencyMaxKeys != 7 {
		t.Errorf("options %+v", o)
	}
}

// TestErrorDefaultsAndWrappers: an error without a message gets the code's default text,
// keeps its cause for logs, and the response writers unwrap for http.ResponseController.
func TestErrorDefaultsAndWrappers(t *testing.T) {
	cause := errors.New("cause")
	for _, c := range []core.ErrorCode{core.ErrInvalidRequest, core.ErrUnauthorized, core.ErrNotFound,
		core.ErrNotImplemented, core.ErrDraining, core.ErrInternalError, core.ErrConflict} {
		e := &Error{Code: c, Err: cause}
		if !errors.Is(e, cause) || e.ErrorCode() != c {
			t.Errorf("%s: unwrap or code", c)
		}
		r := e.render()
		if r.status != c.HTTPStatus() || !bytes.Contains(r.body, []byte(`"message":"`)) || bytes.Contains(r.body, []byte(`"message":""`)) {
			t.Errorf("%s: %d %s", c, r.status, r.body)
		}
	}
	rec := httptest.NewRecorder()
	sw := &statusWriter{ResponseWriter: rec}
	if _, err := sw.Write([]byte("x")); err != nil || sw.code != http.StatusOK || sw.Unwrap() != rec {
		t.Errorf("statusWriter %d", sw.code)
	}
	tw := &trackingWriter{ResponseWriter: rec}
	if tw.Unwrap() != rec {
		t.Error("trackingWriter unwrap")
	}
	if err := http.NewResponseController(sw).Flush(); err != nil {
		t.Errorf("flush through the wrapper: %v", err)
	}
}
