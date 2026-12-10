package control

import (
	"net/http"
	"testing"
)

// The request fixtures of api/fixtures go through the real handlers (with fakes behind them)
// and every response is validated against the contract by the harness transport.
func TestRequestFixtures(t *testing.T) {
	h := newHarness(t)

	t.Run("call-create-request", func(t *testing.T) {
		r := h.do(tokAgency, http.MethodPost, callsPath, fixture(t, "call-create-request.json"),
			"Idempotency-Key", "dial-lead-48213-attempt-1")
		expectStatus(t, r, http.StatusCreated)
		id := r.json(t)["id"].(string)
		if loc := r.header.Get("Location"); loc != "/v1/calls/"+id {
			t.Errorf("Location = %q", loc)
		}
		if r.header.Get("Idempotent-Replayed") != "" {
			t.Error("first response marked as replayed")
		}
		if got := r.json(t)["consumer"]; got != string(agency) {
			t.Errorf("consumer = %v", got)
		}
	})

	t.Run("trunk-put-request", func(t *testing.T) {
		r := h.do(tokAgency, http.MethodPut, "/v1/trunks/new-trunk", fixture(t, "trunk-put-request.json"))
		expectStatus(t, r, http.StatusCreated)
		m := r.json(t)
		if m["created_at"] != "2026-12-08T10:14:00.000Z" || m["updated_at"] != "2026-12-08T10:14:00.001Z" {
			t.Errorf("timestamps not normalised: %v %v", m["created_at"], m["updated_at"])
		}
		if _, ok := m["auth"].(map[string]any)["password"]; ok {
			t.Error("password returned")
		}
		r = h.do(tokAgency, http.MethodPut, "/v1/trunks/new-trunk", fixture(t, "trunk-put-request.json"))
		expectStatus(t, r, http.StatusOK)
	})

	t.Run("did-put-request", func(t *testing.T) {
		r := h.do(tokVoice, http.MethodPut, "/v1/dids/"+didNumber, fixture(t, "did-put-request.json"))
		expectStatus(t, r, http.StatusCreated)
		r = h.do(tokVoice, http.MethodPut, "/v1/dids/"+didNumber, fixture(t, "did-put-request.json"))
		expectStatus(t, r, http.StatusOK)
	})

	t.Run("admin-drain-request", func(t *testing.T) {
		r := h.do(tokAdmin, http.MethodPost, drainPath, fixture(t, "admin-drain-request.json"))
		expectStatus(t, r, http.StatusAccepted)
		m := r.json(t)
		if m["deadline_at"] != "2026-12-08T10:25:00.000Z" || m["active_calls"] != float64(37) {
			t.Errorf("drain status %v", m)
		}
	})

	t.Run("call-handoff-request", func(t *testing.T) {
		call := h.calls.newCall(voiceCore, nil)
		r := h.do(tokVoice, http.MethodPost, "/v1/calls/"+call.Id+"/handoff", fixture(t, "call-handoff-request.json"))
		expectError(t, r, http.StatusNotImplemented, "not_implemented")
	})
}
