package edge

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/sapieonic/gossip/internal/testportal/model"
)

func TestControlRequestsCarryTraceparent(t *testing.T) {
	e := newFakeEdge(t)
	var sent []string
	echo := ""
	e.handle("GET /v1/health", func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Header.Get(TraceParentHeader))
		if echo != "" {
			w.Header().Set(TraceIDHeader, echo)
		}
		jsonAnswer(w, http.StatusOK, "boot_A", fixture(t, "health-response-consumer.json"))
	})
	c := newClient(t, e, "")

	// Tracing off at the edge: no header back, the sent trace id is kept.
	_, x, err := c.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 || model.TraceIDFromTraceParent(sent[0]) == "" || !strings.HasSuffix(sent[0], "-01") {
		t.Fatalf("sent traceparent %q, want a valid sampled one", sent)
	}
	if x.TraceID != model.TraceIDFromTraceParent(sent[0]) {
		t.Errorf("TraceID %q, want the sent one %q", x.TraceID, sent[0])
	}

	// Each request starts a fresh trace.
	_, x2, _ := c.Health(context.Background())
	if sent[1] == sent[0] || x2.TraceID == x.TraceID {
		t.Errorf("two requests share a trace: %q %q", sent[0], sent[1])
	}

	// The edge's X-Gossip-Trace-Id wins; an invalid one is ignored.
	echo = "0af7651916cd43dd8448eb211c80319c"
	if _, x, _ = c.Health(context.Background()); x.TraceID != echo {
		t.Errorf("TraceID %q, want the edge's %q", x.TraceID, echo)
	}
	echo = "not-a-trace-id"
	if _, x, _ = c.Health(context.Background()); x.TraceID != model.TraceIDFromTraceParent(sent[3]) {
		t.Errorf("TraceID %q with an invalid edge header, want the sent one", x.TraceID)
	}

	// A page may pass its own traceparent.
	echo = ""
	const tp = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	if _, x, _ = c.Health(WithTraceParent(context.Background(), tp)); sent[4] != tp || x.TraceID != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Errorf("sent %q TraceID %q, want the page's %s", sent[4], x.TraceID, tp)
	}
	if _, _, _ = c.Health(WithTraceParent(context.Background(), "garbage")); sent[5] == "garbage" || model.TraceIDFromTraceParent(sent[5]) == "" {
		t.Errorf("an invalid page traceparent was sent: %q", sent[5])
	}
}

func TestTraceIDOnTransportError(t *testing.T) {
	e := newFakeEdge(t)
	c := newClient(t, e, "")
	e.srv.Close()
	_, x, err := c.Health(context.Background())
	if err == nil || !model.ValidTraceID(x.TraceID) {
		t.Fatalf("closed edge: trace id %q, err %v", x.TraceID, err)
	}
}

func TestNewTraceParent(t *testing.T) {
	seen := map[string]bool{}
	for range 100 {
		tp := NewTraceParent()
		if len(tp) != 55 || !strings.HasPrefix(tp, "00-") || model.TraceIDFromTraceParent(tp) == "" || seen[tp] {
			t.Fatalf("NewTraceParent() = %q", tp)
		}
		seen[tp] = true
	}
}
