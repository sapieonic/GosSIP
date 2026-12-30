package control

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	"github.com/sapieonic/gossip/internal/core"
)

func TestHealthViews(t *testing.T) {
	h := newHarness(t)
	h.trunks.add(agency, "plivo-backup")

	trunkIDs := func(t *testing.T, r result) []string {
		t.Helper()
		raw, ok := r.json(t)["trunks"]
		if !ok {
			return nil
		}
		var ids []string
		for _, x := range raw.([]any) {
			m := x.(map[string]any)
			ids = append(ids, m["consumer"].(string)+"/"+m["id"].(string))
		}
		return ids
	}

	t.Run("public", func(t *testing.T) {
		r := h.do("", http.MethodGet, healthPath, nil)
		expectStatus(t, r, http.StatusOK)
		want := map[string]any{}
		if err := json.Unmarshal(fixture(t, "health-response-public.json"), &want); err != nil {
			t.Fatal(err)
		}
		if got := r.json(t); !reflect.DeepEqual(got, want) {
			t.Errorf("public health\n got %v\nwant %v", got, want)
		}
	})
	t.Run("consumer", func(t *testing.T) {
		r := h.do(tokAgency, http.MethodGet, healthPath, nil)
		expectStatus(t, r, http.StatusOK)
		if got := trunkIDs(t, r); !reflect.DeepEqual(got, []string{"agency/plivo-backup", "agency/vobiz-mumbai-1"}) {
			t.Errorf("trunks %v", got)
		}
		if got := r.json(t)["consumer"]; got != string(agency) {
			t.Errorf("consumer = %v, want %s", got, agency)
		}
	})
	t.Run("consumer without trunks", func(t *testing.T) {
		h2 := newHarness(t)
		delete(h2.trunks.trunks, core.TrunkKey{Consumer: voiceCore, ID: voiceTrunk})
		r := h2.do(tokVoice, http.MethodGet, healthPath, nil)
		expectStatus(t, r, http.StatusOK)
		if ids, ok := r.json(t)["trunks"].([]any); !ok || len(ids) != 0 {
			t.Errorf("trunks = %v, want []", r.json(t)["trunks"])
		}
		if got := r.json(t)["consumer"]; got != string(voiceCore) {
			t.Errorf("consumer = %v, want %s", got, voiceCore)
		}
	})
	t.Run("admin", func(t *testing.T) {
		r := h.do(tokAdmin, http.MethodGet, healthPath, nil)
		expectStatus(t, r, http.StatusOK)
		want := []string{"agency/plivo-backup", "agency/vobiz-mumbai-1", "voice-core/airtel-pri-1"}
		if got := trunkIDs(t, r); !reflect.DeepEqual(got, want) {
			t.Errorf("trunks %v, want %v", got, want)
		}
		if got, ok := r.json(t)["consumer"]; ok {
			t.Errorf("consumer = %v with the admin token, want none", got)
		}
	})
	t.Run("draining", func(t *testing.T) {
		expectStatus(t, h.do(tokAdmin, http.MethodPost, drainPath, nil), http.StatusAccepted)
		r := h.do("", http.MethodGet, healthPath, nil)
		expectStatus(t, r, http.StatusOK)
		want := map[string]any{}
		if err := json.Unmarshal(fixture(t, "health-response-draining.json"), &want); err != nil {
			t.Fatal(err)
		}
		if got := r.json(t); !reflect.DeepEqual(got, want) {
			t.Errorf("draining health\n got %v\nwant %v", got, want)
		}
	})
}

func TestDrain(t *testing.T) {
	h := newHarness(t)
	// No body: the configured default deadline (600 s) applies.
	r := h.do(tokAdmin, http.MethodPost, drainPath, nil)
	expectStatus(t, r, http.StatusAccepted)
	if got := r.json(t)["deadline_at"]; got != "2026-12-08T10:25:00.000Z" {
		t.Errorf("deadline_at %v", got)
	}
	// Calling again replaces the deadline.
	r = h.do(tokAdmin, http.MethodPost, drainPath, []byte(`{"deadline_s":0}`))
	expectStatus(t, r, http.StatusAccepted)
	if got := r.json(t)["deadline_at"]; got != "2026-12-08T10:15:00.000Z" {
		t.Errorf("deadline_at %v", got)
	}
	// Schema violations.
	r = h.do(tokAdmin, http.MethodPost, drainPath, []byte(`{"deadline_s":-1}`))
	expectError(t, r, http.StatusBadRequest, "invalid_request")
	if f := r.errDetails(t)["field"]; f != "deadline_s" {
		t.Errorf("field %v", f)
	}
	r = h.do(tokAdmin, http.MethodPost, drainPath, []byte(`{"later":true}`))
	expectError(t, r, http.StatusBadRequest, "invalid_request")
}
