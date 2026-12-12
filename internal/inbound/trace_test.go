package inbound

import (
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/telemetry/spancheck"
	"github.com/sapieonic/gossip/internal/trunks"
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
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := tracetest.NewSpanRecorder()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
			calls := &fakeCalls{draining: tt.draining}
			r := newTestRouter(t, calls)
			r.tracer, r.tracing = tp.Tracer("test"), true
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
			spancheck.NoPersonalData(t, spans) // ADR 0036
			s := spans[0]
			if s.Name() != "sip.invite" || s.SpanKind() != trace.SpanKindServer || s.Parent().IsValid() {
				t.Fatalf("span %s kind %s parent %v", s.Name(), s.SpanKind(), s.Parent())
			}
			got := map[attribute.Key]attribute.Value{}
			for _, kv := range s.Attributes() {
				got[kv.Key] = kv.Value
			}
			if got["result"].AsString() != tt.result || got["sip_status"].AsInt64() != int64(tt.code) ||
				got["did_masked"].AsString() != tt.did || got["trunk_id"].AsString() != "none" {
				t.Fatalf("attributes %v", s.Attributes())
			}
		})
	}
}

// TestRefusalSpansRateLimited: refusal root spans are limited to 5 a second with bursts of
// 20, so a scanner's flood cannot push call spans out of the export queue; every refusal is
// still answered and counted.
func TestRefusalSpansRateLimited(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	r := newTestRouter(t, &fakeCalls{})
	r.tracer, r.tracing = tp.Tracer("test"), true
	now := time.Unix(1_700_000_000, 0)
	r.spans.now = func() time.Time { return now }
	flood := func(n int) {
		for range n {
			d := &fakeDialog{info: dialog.IncomingCall{Source: netip.AddrPortFrom(srcX, 5060), ToUser: "+918000000001"}}
			r.Route(d)
			if len(d.rejects) != 1 || d.rejects[0] != 403 {
				t.Fatalf("rejects %v", d.rejects)
			}
		}
	}
	flood(100)
	if n := len(rec.Ended()); n != refusalSpanBurst {
		t.Fatalf("%d spans for a burst of 100, want %d", n, refusalSpanBurst)
	}
	now = now.Add(time.Second)
	flood(100)
	if n := len(rec.Ended()); n != refusalSpanBurst+refusalSpanRate {
		t.Fatalf("%d spans after one more second, want %d", n, refusalSpanBurst+refusalSpanRate)
	}
	now = now.Add(time.Hour) // refills to the burst, not beyond
	flood(100)
	if n := len(rec.Ended()); n != 2*refusalSpanBurst+refusalSpanRate {
		t.Fatalf("%d spans after an idle hour, want %d", n, 2*refusalSpanBurst+refusalSpanRate)
	}
}

// countingTrunks counts Target lookups.
type countingTrunks struct {
	TrunkIndex
	targets atomic.Int64
}

func (c *countingTrunks) Target(k core.TrunkKey) (trunks.Target, bool) {
	c.targets.Add(1)
	return c.TrunkIndex.Target(k)
}

// TestRefusalCalledNumberOnlyWhenRecording: the called number of a refusal span (a parse
// per candidate trunk) is worked out only when the span records.
func TestRefusalCalledNumberOnlyWhenRecording(t *testing.T) {
	for _, sampled := range []bool{false, true} {
		sampler := sdktrace.NeverSample()
		if sampled {
			sampler = sdktrace.AlwaysSample()
		}
		rec := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sampler), sdktrace.WithSpanProcessor(rec))
		r := newTestRouter(t, &fakeCalls{})
		ct := &countingTrunks{TrunkIndex: r.cfg.Trunks}
		r.cfg.Trunks = ct
		r.tracer, r.tracing = tp.Tracer("test"), true
		r.Route(&fakeDialog{info: dialog.IncomingCall{Source: netip.AddrPortFrom(srcA, 5060), ToUser: "08000000099"}})
		// match looks the candidate trunk up once; calledNumber once more.
		want := int64(1)
		if sampled {
			want = 2
		}
		if got := ct.targets.Load(); got != want {
			t.Errorf("sampled %v: %d trunk lookups, want %d", sampled, got, want)
		}
		if sampled && len(rec.Ended()) != 1 {
			t.Errorf("%d spans", len(rec.Ended()))
		}
	}
}
