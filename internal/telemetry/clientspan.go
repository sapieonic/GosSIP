package telemetry

import (
	"context"
	"net/netip"
	"net/url"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// Client spans of outgoing HTTP and WebSocket requests (ADR 0034 §5, §7).

// ServerAddressAttr is the server.address attribute of a request to raw: its host name,
// lower-cased. ok is false when raw does not parse or its host is empty or an IP literal
// (ADR 0034 §5: never an address). Nothing else of the URL (path, query, user
// information) is ever recorded.
func ServerAddressAttr(raw string) (kv attribute.KeyValue, ok bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return kv, false
	}
	h := strings.ToLower(u.Hostname())
	if h == "" {
		return kv, false
	}
	if _, err := netip.ParseAddr(h); err == nil {
		return kv, false
	}
	return attribute.String("server.address", h), true
}

// StartClientSpan starts a CLIENT span named name under parent's span, or under sc when
// parent has none and sc is valid. With a nil tracer it returns parent and a no-op span
// (no work). Attributes are left to the caller, set only when the span records.
func StartClientSpan(tr trace.Tracer, parent context.Context, sc trace.SpanContext, name string) (context.Context, trace.Span) {
	if tr == nil {
		return parent, trace.SpanFromContext(context.Background())
	}
	if sc.IsValid() && !trace.SpanContextFromContext(parent).IsValid() {
		parent = trace.ContextWithSpanContext(parent, sc)
	}
	return tr.Start(parent, name, trace.WithSpanKind(trace.SpanKindClient))
}

// EndClientSpan records the outcome of a request (outcome, and reason and
// http.response.status_code when not empty or zero) and ends the span. A span whose
// request failed (!ok) has status Error with the outcome as its description.
func EndClientSpan(span trace.Span, outcome, reason string, status int, ok bool) {
	if span.IsRecording() {
		attrs := make([]attribute.KeyValue, 1, 3)
		attrs[0] = attribute.String("outcome", outcome)
		if reason != "" {
			attrs = append(attrs, attribute.String("reason", reason))
		}
		if status != 0 {
			attrs = append(attrs, attribute.Int("http.response.status_code", status))
		}
		span.SetAttributes(attrs...)
		if !ok {
			span.SetStatus(codes.Error, outcome)
		}
	}
	span.End()
}
