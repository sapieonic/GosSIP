package recording

import (
	"errors"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/telemetry/spancheck"
)

// attemptObserver is a recObserver that also records each upload attempt.
type attemptObserver struct {
	*recObserver
	mu       sync.Mutex
	attempts []bool
}

func (o *attemptObserver) UploadAttempt(_ SpoolItem, ok bool, d time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if d < 0 {
		panic("negative duration")
	}
	o.attempts = append(o.attempts, ok)
}

func (o *attemptObserver) list() []bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]bool(nil), o.attempts...)
}

const testTraceParent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

func spanAttrs(s sdktrace.ReadOnlySpan) map[attribute.Key]attribute.Value {
	out := map[attribute.Key]attribute.Value{}
	for _, kv := range s.Attributes() {
		out[kv.Key] = kv.Value
	}
	return out
}

// TestUploadSpansContinueTheCallAfterRestart: the call's traceparent is stored in the spool
// item at recorder start; a later process's uploader makes one recording.upload span per
// attempt as a child of the call's span, reports each attempt to an UploadAttemptObserver,
// and parents the recording callback on the successful attempt.
func TestUploadSpansContinueTheCallAfterRestart(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	spool := newTestSpool(t, dir, clk)
	m := testMeta(testCallA)
	m.TraceParent = testTraceParent
	closed := recordCall(t, spool, clk, m, 20)
	if closed.TraceParent != testTraceParent || readMeta(t, dir, testCallA).TraceParent != testTraceParent {
		t.Fatalf("traceparent not stored: %q / %q", closed.TraceParent, readMeta(t, dir, testCallA).TraceParent)
	}

	// The next process: the item comes from the spool scan.
	rec := tracetest.NewSpanRecorder()
	obs := &attemptObserver{recObserver: newRecObserver()}
	e := newUploaderEnv(t, dir, clk, func(o *UploaderOptions) {
		o.TracerProvider = sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
		o.Observer = obs
	})
	e.store.FailNext(1, errors.New("s3 down"))
	e.run(t)
	e.sink.wait(t)

	spans := rec.Ended()
	spancheck.NoPersonalData(t, spans, "call_id") // ADR 0036
	if len(spans) != 2 {
		t.Fatalf("%d spans, want 2 (one per attempt)", len(spans))
	}
	for i, s := range spans {
		a := spanAttrs(s)
		if s.Name() != "recording.upload" || s.SpanKind() != trace.SpanKindClient {
			t.Errorf("span %d: %s %s", i, s.Name(), s.SpanKind())
		}
		if s.Parent().TraceID().String() != "4bf92f3577b34da6a3ce929d0e0e4736" || s.Parent().SpanID().String() != "00f067aa0ba902b7" {
			t.Errorf("span %d parent %v, want the call's span", i, s.Parent())
		}
		if a["call_id"].AsString() != testCallA || a["consumer"].AsString() != string(m.Consumer) ||
			a["attempt"].AsInt64() != int64(i+1) || a["bytes"].AsInt64() != closed.SizeBytes {
			t.Errorf("span %d attributes %v", i, s.Attributes())
		}
	}
	if a := spanAttrs(spans[0]); a["outcome"].AsString() != "failed" || spans[0].Status().Code != codes.Error {
		t.Errorf("first attempt %v %v", spans[0].Attributes(), spans[0].Status())
	}
	if a := spanAttrs(spans[1]); a["outcome"].AsString() != "ok" || spans[1].Status().Code == codes.Error {
		t.Errorf("second attempt %v %v", spans[1].Attributes(), spans[1].Status())
	}
	if got := e.sink.trace(testCallA); got.SpanID() != spans[1].SpanContext().SpanID() || got.TraceID() != spans[1].SpanContext().TraceID() {
		t.Errorf("recording callback parent %v, want the successful upload span", got)
	}
	if got := obs.list(); len(got) != 2 || got[0] || !got[1] {
		t.Errorf("observed attempts %v, want [false true]", got)
	}
}

// TestUploadSpanRootWithoutTraceParent: an item without a stored traceparent (an older
// spool file) uploads under a root span.
func TestUploadSpanRootWithoutTraceParent(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), func(o *UploaderOptions) {
		o.TracerProvider = sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	})
	it := recordCall(t, e.spool, e.clk, testMeta(testCallA), 5)
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	e.sink.wait(t)
	spans := rec.Ended()
	if len(spans) != 1 || spans[0].Parent().IsValid() {
		t.Fatalf("spans %d, parent %v", len(spans), spans)
	}
}
