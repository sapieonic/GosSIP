package hooks

import (
	"net/http"
	"testing"

	"github.com/sapieonic/gossip/internal/testportal/model"
)

// TestOfferKeepsTraceID: the trace id of a verified offer's traceparent is the inbound
// call's trace id (shown on the call page); an invalid one is ignored.
func TestOfferKeepsTraceID(t *testing.T) {
	for tp, want := range map[string]string{
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01": "4bf92f3577b34da6a3ce929d0e0e4736",
		"garbage": "",
		"":        "",
	} {
		f := newFixture(t)
		f.store.SetDIDPolicy(offerDID, model.DIDPolicy{Action: model.PolicyStream, Mode: model.ModeTone})
		r := f.offer(t)
		if tp != "" {
			r.Header.Set("traceparent", tp) // not signed, like the edge's
		}
		if w := serve(f.h.Offers, r); w.Code != http.StatusOK {
			t.Fatalf("status %d", w.Code)
		}
		if v, _, _ := f.store.Call(offerCall); v.TraceID != want {
			t.Errorf("traceparent %q: TraceID %q, want %q", tp, v.TraceID, want)
		}
	}
}
