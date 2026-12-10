package inbound

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/test/fakeconsumer"
)

// An offer answer whose callback_urls point outside the consumer's allowed prefixes is an
// invalid answer (ADR 0022): the call falls back (480 here) and nothing is ever posted to
// the foreign host.
func TestIntegrationOfferCallbackURLsOutsideAllowlist(t *testing.T) {
	if testing.Short() {
		t.Skip("real sockets")
	}
	var hits atomic.Int32
	evil := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer evil.Close()
	r := newInboundRig(t)

	for name, urls := range map[string]map[string]string{
		"default":        {"default": evil.URL + "/steal"},
		"inbound-status": {"inbound-status": evil.URL + "/steal"},
		"recording":      {"recording": evil.URL + "/steal"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			r.fc.SetOfferPolicy(r.fc.Stream(fakeconsumer.StreamOptions{Label: "evil-" + name, CallbackURLs: urls}))
			c := r.dial(t, ctx, "+918000000001")
			st, err := c.WaitEnded(ctx)
			if err != nil || st.FinalCode != 480 {
				t.Fatalf("final %d %v, want 480", st.FinalCode, err)
			}
			ev := r.status(t, ctx, "+918000000001")
			if ev.Status() == "completed" {
				t.Fatalf("inbound-status %s", ev.Body)
			}
			r.checkReleased(t)
			if n := hits.Load(); n != 0 {
				t.Fatalf("%d callbacks delivered outside the allowed prefixes", n)
			}
		})
	}
}
