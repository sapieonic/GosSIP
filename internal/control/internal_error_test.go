package control

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
)

// panicky is a backend that fails every call with a panic, which the server must answer as
// 500 internal_error.
type panicky struct{}

func (panicky) Dial(context.Context, core.ConsumerID, api.CallCreateRequest) (api.Call, error) {
	panic("boom")
}
func (panicky) Get(context.Context, core.ConsumerID, string) (api.Call, error) { panic("boom") }
func (panicky) Hangup(context.Context, core.ConsumerID, string) (api.Call, error) {
	panic("boom")
}
func (panicky) EndFailed(context.Context, core.ConsumerID, string) error { panic("boom") }
func (panicky) StartRecording(context.Context, core.ConsumerID, string) (api.CallRecording, bool, error) {
	panic("boom")
}
func (panicky) RecordingURL(context.Context, core.ConsumerID, string) (string, error) {
	panic("boom")
}

type panickyTrunks struct{}

func (panickyTrunks) Put(context.Context, core.ConsumerID, string, api.TrunkPutRequest) (api.Trunk, bool, error) {
	panic("boom")
}
func (panickyTrunks) Get(context.Context, core.ConsumerID, string) (api.Trunk, error) { panic("boom") }
func (panickyTrunks) Delete(context.Context, core.ConsumerID, string) error           { panic("boom") }
func (panickyTrunks) List(context.Context, core.ConsumerID, Page) (api.TrunkList, error) {
	panic("boom")
}
func (panickyTrunks) Check(context.Context, core.ConsumerID, string) (api.TrunkCheckResult, error) {
	panic("boom")
}
func (panickyTrunks) Health(context.Context, core.ConsumerID, bool) []api.TrunkHealth { panic("boom") }

type panickyDIDs struct{}

func (panickyDIDs) Put(context.Context, core.ConsumerID, string, api.DidPutRequest) (api.Did, bool, error) {
	panic("boom")
}
func (panickyDIDs) Get(context.Context, core.ConsumerID, string) (api.Did, error) { panic("boom") }
func (panickyDIDs) Delete(context.Context, core.ConsumerID, string) error         { panic("boom") }
func (panickyDIDs) List(context.Context, core.ConsumerID, DIDFilter) (api.DidList, error) {
	panic("boom")
}

type panickyDrainer struct{}

func (panickyDrainer) Drain(context.Context, time.Time) (api.DrainStatus, error) { panic("boom") }
func (panickyDrainer) DrainStatus() *api.DrainStatus                             { panic("boom") }

// TestEveryOperationDeclaresInternalError: any operation can fail unexpectedly, so every
// operation must declare 500 internal_error (the harness validates each answer against the
// contract).
func TestEveryOperationDeclaresInternalError(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		o.Calls, o.Trunks, o.DIDs, o.Drainer = panicky{}, panickyTrunks{}, panickyDIDs{}, panickyDrainer{}
	})
	const callPath = "/v1/calls/call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"
	ops := []struct {
		tok, method, path string
		body              []byte
	}{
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
		{"", http.MethodGet, healthPath, nil},
		{tokAdmin, http.MethodPost, drainPath, []byte(`{}`)},
	}
	for _, op := range ops {
		t.Run(op.method+" "+op.path, func(t *testing.T) {
			expectError(t, h.do(op.tok, op.method, op.path, op.body), http.StatusInternalServerError, core.ErrInternalError)
		})
	}
}
