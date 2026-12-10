package control

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

const trunkPath = "/v1/trunks/" + agencyTrunk

func TestTrunks(t *testing.T) {
	h := newHarness(t)

	r := h.do(tokAgency, http.MethodGet, trunkPath, nil)
	expectStatus(t, r, http.StatusOK)
	if r.json(t)["consumer"] != string(agency) {
		t.Errorf("trunk %s", r.body)
	}

	r = h.do(tokAgency, http.MethodPost, trunkPath+"/check", nil)
	expectStatus(t, r, http.StatusOK)
	if r.json(t)["trunk_id"] != agencyTrunk {
		t.Errorf("check %s", r.body)
	}

	// guard M5: a private trunk host is refused.
	body := strings.Replace(string(fixture(t, "trunk-put-request.json")), "sip.trunk-provider.example\",\n  \"port", "10.1.2.3\",\n  \"port", 1)
	r = h.do(tokAgency, http.MethodPut, "/v1/trunks/private", []byte(body))
	expectError(t, r, http.StatusUnprocessableEntity, core.ErrInvalidTrunkHost)
	if d := r.errDetails(t); d["host"] != "10.1.2.3" || d["problem"] != "private_address" {
		t.Errorf("details %v", d)
	}
	expectError(t, h.do(tokAgency, http.MethodGet, "/v1/trunks/private", nil), http.StatusNotFound, core.ErrNotFound)

	r = h.do(tokAgency, http.MethodPut, "/v1/trunks/bad%20id", fixture(t, "trunk-put-request.json"))
	expectError(t, r, http.StatusBadRequest, core.ErrInvalidRequest)
	if r.errDetails(t)["field"] != "trunk_id" {
		t.Errorf("details %v", r.errDetails(t))
	}
	r = h.do(tokAgency, http.MethodPut, "/v1/trunks/x", []byte(`{"host":"a.example"}`))
	expectError(t, r, http.StatusBadRequest, core.ErrInvalidRequest)

	// Listing with paging.
	for _, id := range []string{"a1", "a2", "a3"} {
		expectStatus(t, h.do(tokAgency, http.MethodPut, "/v1/trunks/"+id, fixture(t, "trunk-put-request.json")), http.StatusCreated)
	}
	r = h.do(tokAgency, http.MethodGet, "/v1/trunks?limit=2", nil)
	expectStatus(t, r, http.StatusOK)
	m := r.json(t)
	if len(m["items"].([]any)) != 2 || m["next_cursor"] != "a2" {
		t.Fatalf("page 1 %s", r.body)
	}
	r = h.do(tokAgency, http.MethodGet, "/v1/trunks?limit=2&cursor=a2", nil)
	expectStatus(t, r, http.StatusOK)
	if m := r.json(t); len(m["items"].([]any)) != 2 || m["next_cursor"] != nil {
		t.Fatalf("page 2 %s", r.body)
	}
	expectError(t, h.do(tokAgency, http.MethodGet, "/v1/trunks?limit=0", nil), http.StatusBadRequest, core.ErrInvalidRequest)
	expectError(t, h.do(tokAgency, http.MethodGet, "/v1/trunks?limit=501", nil), http.StatusBadRequest, core.ErrInvalidRequest)
	expectError(t, h.do(tokAgency, http.MethodGet, "/v1/trunks?cursor=zzz", nil), http.StatusBadRequest, core.ErrInvalidRequest)
	r = h.do(tokVoice, http.MethodGet, "/v1/trunks", nil)
	expectStatus(t, r, http.StatusOK)
	if items := r.json(t)["items"].([]any); len(items) != 1 {
		t.Errorf("voice-core sees %d trunks", len(items))
	}

	// Delete: refused while a DID uses the trunk.
	expectStatus(t, h.do(tokAgency, http.MethodPut, "/v1/dids/+918040000001", []byte(`{"trunk_id":"a1"}`)), http.StatusCreated)
	r = h.do(tokAgency, http.MethodDelete, "/v1/trunks/a1", nil)
	expectError(t, r, http.StatusConflict, core.ErrConflict)
	if r.errDetails(t)["did_count"] != float64(1) {
		t.Errorf("details %v", r.errDetails(t))
	}
	expectStatus(t, h.do(tokAgency, http.MethodDelete, "/v1/dids/+918040000001", nil), http.StatusNoContent)
	r = h.do(tokAgency, http.MethodDelete, "/v1/trunks/a1", nil)
	expectStatus(t, r, http.StatusNoContent)
	if len(r.body) != 0 {
		t.Errorf("204 with body %q", r.body)
	}
	expectError(t, h.do(tokAgency, http.MethodDelete, "/v1/trunks/a1", nil), http.StatusNotFound, core.ErrNotFound)
	expectError(t, h.do(tokAgency, http.MethodPost, "/v1/trunks/a1/check", nil), http.StatusNotFound, core.ErrNotFound)
}

func TestDIDs(t *testing.T) {
	h := newHarness(t)
	put := fixture(t, "did-put-request.json")
	numPath := "/v1/dids/" + didNumber

	expectStatus(t, h.do(tokVoice, http.MethodPut, numPath, put), http.StatusCreated)
	// '+' may be sent percent-encoded.
	r := h.do(tokVoice, http.MethodGet, "/v1/dids/%2B918047112233", nil)
	expectStatus(t, r, http.StatusOK)
	if r.json(t)["number"] != didNumber {
		t.Errorf("did %s", r.body)
	}

	r = h.do(tokVoice, http.MethodGet, "/v1/dids?trunk_id="+voiceTrunk+"&limit=10", nil)
	expectStatus(t, r, http.StatusOK)
	if items := r.json(t)["items"].([]any); len(items) != 1 {
		t.Errorf("list %s", r.body)
	}
	r = h.do(tokVoice, http.MethodGet, "/v1/dids?trunk_id=other", nil)
	expectStatus(t, r, http.StatusOK)
	if items := r.json(t)["items"].([]any); len(items) != 0 {
		t.Errorf("filtered list %s", r.body)
	}

	tests := []struct {
		name   string
		path   string
		body   string
		status int
		code   core.ErrorCode
		check  func(t *testing.T, d map[string]any)
	}{
		{"trunk of another consumer", "/v1/dids/+918040000002", `{"trunk_id":"` + agencyTrunk + `"}`, 404, core.ErrNotFound,
			func(t *testing.T, d map[string]any) {
				if d["resource"] != "trunk" {
					t.Errorf("details %v", d)
				}
			}},
		{"offer url not allowed", "/v1/dids/+918040000002", `{"trunk_id":"` + voiceTrunk + `","offer_url":"https://agency.internal.example/api/v1/gossip/x"}`, 422, core.ErrURLNotAllowed,
			func(t *testing.T, d map[string]any) {
				if d["field"] != "offer_url" {
					t.Errorf("details %v", d)
				}
			}},
		{"unknown clip", "/v1/dids/+918040000002", `{"trunk_id":"` + voiceTrunk + `","fallback_clip_id":"no-such-clip"}`, 400, core.ErrInvalidRequest, nil},
		{"bad number", "/v1/dids/12345", `{"trunk_id":"` + voiceTrunk + `"}`, 400, core.ErrInvalidRequest,
			func(t *testing.T, d map[string]any) {
				if d["field"] != "number" {
					t.Errorf("details %v", d)
				}
			}},
		{"unknown field", "/v1/dids/+918040000002", `{"trunk_id":"` + voiceTrunk + `","x":1}`, 400, core.ErrInvalidRequest, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := h.do(tokVoice, http.MethodPut, tc.path, []byte(tc.body))
			expectError(t, r, tc.status, tc.code)
			if tc.check != nil {
				tc.check(t, r.errDetails(t))
			}
		})
	}
	expectError(t, h.do(tokVoice, http.MethodGet, "/v1/dids/12345", nil), http.StatusNotFound, core.ErrNotFound)

	expectStatus(t, h.do(tokVoice, http.MethodDelete, numPath, nil), http.StatusNoContent)
	expectError(t, h.do(tokVoice, http.MethodGet, numPath, nil), http.StatusNotFound, core.ErrNotFound)
	expectError(t, h.do(tokVoice, http.MethodDelete, numPath, nil), http.StatusNotFound, core.ErrNotFound)
}

// TestNewRequiresDIDs: the DID paths have no "not wired" answer (501 is declared only for
// handoff), so a server without a DID backend is refused at construction.
func TestNewRequiresDIDs(t *testing.T) {
	_, err := New(Options{BootID: testBootID, Calls: newFakeCalls(t, newFakeTrunks(t)), Trunks: newFakeTrunks(t),
		Drainer: &fakeDrainer{now: time.Now}})
	if err == nil {
		t.Fatal("New without DIDs succeeded")
	}
}

// TestIsolation: consumer B cannot see or change consumer A's calls, trunks or DIDs; it
// gets 404 exactly as for an unknown id. DID PUT on A's number is the one documented 409.
func TestIsolation(t *testing.T) {
	h := newHarness(t)
	r := h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t))
	expectStatus(t, r, http.StatusCreated)
	callID := r.json(t)["id"].(string)
	expectStatus(t, h.do(tokAgency, http.MethodPut, "/v1/dids/"+didNumber, []byte(`{"trunk_id":"`+agencyTrunk+`"}`)), http.StatusCreated)

	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/calls/" + callID},
		{http.MethodDelete, "/v1/calls/" + callID},
		{http.MethodPost, "/v1/calls/" + callID + "/recording"},
		{http.MethodGet, "/v1/calls/" + callID + "/recording"},
		{http.MethodGet, trunkPath},
		{http.MethodDelete, trunkPath},
		{http.MethodPost, trunkPath + "/check"},
		{http.MethodGet, "/v1/dids/" + didNumber},
		{http.MethodDelete, "/v1/dids/" + didNumber},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			r := h.do(tokVoice, tc.method, tc.path, nil)
			expectError(t, r, http.StatusNotFound, core.ErrNotFound)
		})
	}
	// A's resources are untouched.
	r = h.do(tokAgency, http.MethodGet, "/v1/calls/"+callID, nil)
	expectStatus(t, r, http.StatusOK)
	if r.json(t)["state"] != string(core.StateDialing) {
		t.Errorf("call changed by another consumer: %s", r.body)
	}
	expectStatus(t, h.do(tokAgency, http.MethodGet, trunkPath, nil), http.StatusOK)
	expectStatus(t, h.do(tokAgency, http.MethodGet, "/v1/dids/"+didNumber, nil), http.StatusOK)

	// B cannot claim A's number, and is not told who owns it.
	r = h.do(tokVoice, http.MethodPut, "/v1/dids/"+didNumber, fixture(t, "did-put-request.json"))
	expectError(t, r, http.StatusConflict, core.ErrDIDOwnedByOtherConsumer)
	if d := r.errDetails(t); d["number"] != didNumber || len(d) != 1 || strings.Contains(string(r.body), string(agency)) {
		t.Errorf("conflict leaks more than the number: %s", r.body)
	}
	// Trunk ids are scoped: B may have its own trunk with A's id.
	expectStatus(t, h.do(tokVoice, http.MethodPut, trunkPath, fixture(t, "trunk-put-request.json")), http.StatusCreated)
	r = h.do(tokAgency, http.MethodGet, trunkPath, nil)
	if r.json(t)["consumer"] != string(agency) {
		t.Errorf("A's trunk replaced by B's: %s", r.body)
	}
}

func TestUnknownRoute(t *testing.T) {
	h := newHarness(t)
	r := h.do(tokAgency, http.MethodGet, "/v1/nope", nil, noValidation, "1")
	expectError(t, r, http.StatusNotFound, core.ErrNotFound)
	r = h.do(tokAgency, http.MethodPatch, trunkPath, nil, noValidation, "1")
	expectError(t, r, http.StatusNotFound, core.ErrNotFound)
	// A known path with a method it does not have is not_found too (documented; no 405).
	r = h.do("", http.MethodDelete, healthPath, nil, noValidation, "1")
	expectError(t, r, http.StatusNotFound, core.ErrNotFound)
	if got := r.errDetails(t)["resource"]; got != "route" {
		t.Errorf("details.resource = %v, want route", got)
	}
}

// TestParameterErrorsNameTheParameter: a query or header parameter that fails its schema is
// reported with details.field set to the parameter's name, never "body".
func TestParameterErrorsNameTheParameter(t *testing.T) {
	h := newHarness(t)
	for _, tc := range []struct {
		name, method, path, field string
		body                      []byte
		hdr                       []string
	}{
		{"limit minimum", http.MethodGet, "/v1/trunks?limit=0", "limit", nil, nil},
		{"limit type", http.MethodGet, "/v1/trunks?limit=abc", "limit", nil, nil},
		{"cursor length", http.MethodGet, "/v1/trunks?cursor=" + strings.Repeat("a", 600), "cursor", nil, nil},
		{"trunk_id pattern", http.MethodGet, "/v1/dids?trunk_id=-bad", "trunk_id", nil, nil},
		{"idempotency key", http.MethodPost, callsPath, "Idempotency-Key", callBody(t), []string{"Idempotency-Key", "has space"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tok := tokAgency
			if strings.HasPrefix(tc.path, "/v1/dids") {
				tok = tokVoice
			}
			r := h.do(tok, tc.method, tc.path, tc.body, tc.hdr...)
			expectError(t, r, http.StatusBadRequest, core.ErrInvalidRequest)
			if got := r.errDetails(t)["field"]; got != tc.field {
				t.Errorf("details.field = %v, want %q; body %s", got, tc.field, r.body)
			}
		})
	}
}

// TestCheckTrunkIgnoresBody: POST …/check takes no body; one that is sent is ignored (as
// documented), not rejected.
func TestCheckTrunkIgnoresBody(t *testing.T) {
	h := newHarness(t)
	expectStatus(t, h.do(tokAgency, http.MethodPost, trunkPath+"/check", []byte(`{"x":1}`)), http.StatusOK)
}
