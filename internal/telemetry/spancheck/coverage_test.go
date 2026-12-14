package spancheck

import (
	"context"
	"fmt"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// recordingTB records the failures NoPersonalData reports instead of failing the test.
type recordingTB struct {
	testing.TB
	errs []string
}

func (r *recordingTB) Helper() {}
func (r *recordingTB) Errorf(format string, args ...any) {
	r.errs = append(r.errs, fmt.Sprintf(format, args...))
}

// spansWith records one span changed by f, under a provider with resource res.
func spansWith(res *resource.Resource, f func(trace.Span)) []sdktrace.ReadOnlySpan {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec), sdktrace.WithResource(res))
	_, s := tp.Tracer("t").Start(context.Background(), "call")
	f(s)
	s.End()
	return rec.Ended()
}

// NoPersonalData looks at every place of a span that reaches Tempo: the status
// description, the attributes of links, the resource and the attributes of events, as
// well as names and attributes (ADR 0040).
func TestNoPersonalDataCoversEverySpanPart(t *testing.T) {
	const number, addr = "+447700900123", "198.51.100.7"
	link := trace.Link{SpanContext: trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1}, SpanID: trace.SpanID{1}}), Attributes: []attribute.KeyValue{attribute.String("peer", addr)}}
	cases := map[string][]sdktrace.ReadOnlySpan{
		"status description": spansWith(resource.Empty(), func(s trace.Span) { s.SetStatus(codes.Error, "dial "+number+" failed") }),
		"link attribute":     spansWith(resource.Empty(), func(s trace.Span) { s.AddLink(link) }),
		"resource attribute": spansWith(resource.NewSchemaless(attribute.String("host.ip", addr)), func(trace.Span) {}),
		"event attribute":    spansWith(resource.Empty(), func(s trace.Span) { s.AddEvent("x", trace.WithAttributes(attribute.String("n", number))) }),
	}
	for name, spans := range cases {
		r := &recordingTB{TB: t}
		NoPersonalData(r, spans)
		if len(r.errs) == 0 {
			t.Errorf("%s: personal data not reported", name)
		}
	}
	r := &recordingTB{TB: t}
	NoPersonalData(r, spansWith(resource.Empty(), func(s trace.Span) { s.SetStatus(codes.Error, "timeout") }))
	if len(r.errs) != 0 {
		t.Errorf("clean span reported: %v", r.errs)
	}
}
