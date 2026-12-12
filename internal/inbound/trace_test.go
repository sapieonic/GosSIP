package inbound

import (
	"net/netip"
	"regexp"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
)

// TestRefusalSpans: every INVITE the router refuses gets one short root sip.invite SERVER
// span with the refusal, and the called number only masked; a routed INVITE gets none here
// (its call span is the session's).
func TestRefusalSpans(t *testing.T) {
	tests := []struct {
		name, result, did string
		src               netip.Addr
		to                string
		draining          bool
		code              int
	}{
		{"unknown number", ResultUnknownDID, "+91***99", srcA, "08000000099", false, 404},
		{"wrong trunk", ResultWrongTrunk, "+91***01", srcB, "+918000000001", false, 403},
		{"no trunk", ResultNoTrunk, "+91***01", srcX, "+918000000001", false, 403},
		{"draining", ResultDraining, "***", srcA, "08000000001", true, 503},
		{"routed", "", "", srcA, "08000000001", false, 0},
	}
	digits := regexp.MustCompile(`[0-9]{7,}`)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := tracetest.NewSpanRecorder()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
			calls := &fakeCalls{draining: tt.draining}
			r := newTestRouter(t, calls)
			r.tracer = tp.Tracer("test")
			r.Route(&fakeDialog{info: dialog.IncomingCall{
				Source: netip.AddrPortFrom(tt.src, 5060), ToUser: tt.to, Caller: sip.Identity{User: "09812345678"}, HasCaller: true,
			}})
			spans := rec.Ended()
			if tt.code == 0 {
				if len(spans) != 0 {
					t.Fatalf("%d spans for a routed INVITE", len(spans))
				}
				return
			}
			if len(spans) != 1 {
				t.Fatalf("%d spans, want 1", len(spans))
			}
			s := spans[0]
			if s.Name() != "sip.invite" || s.SpanKind() != trace.SpanKindServer || s.Parent().IsValid() {
				t.Fatalf("span %s kind %s parent %v", s.Name(), s.SpanKind(), s.Parent())
			}
			got := map[attribute.Key]attribute.Value{}
			for _, kv := range s.Attributes() {
				got[kv.Key] = kv.Value
				if digits.MatchString(kv.Value.String()) {
					t.Errorf("attribute %s = %q carries a number", kv.Key, kv.Value.String())
				}
			}
			if got["result"].AsString() != tt.result || got["sip_status"].AsInt64() != int64(tt.code) ||
				got["did_masked"].AsString() != tt.did || got["trunk_id"].AsString() != "none" {
				t.Fatalf("attributes %v", s.Attributes())
			}
		})
	}
}
