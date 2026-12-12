package callbacks

import (
	"context"
	"net/netip"
	"net/url"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/telemetry"
)

// Span names and outcomes (ADR 0034 §7, docs/telemetry-design.md §2.1).
const (
	SpanCallbackDeliver = "callback.deliver"
	SpanInboundOffer    = "inbound.offer"

	OutcomeDelivered = "delivered"
	OutcomeRetry     = "retry"
	OutcomeDropped   = "dropped"

	OfferOutcomeAnswered = "answered"
	OfferOutcomeInvalid  = "invalid"
	OfferOutcomeRefused  = "refused"
	OfferOutcomeTimeout  = "timeout"
	OfferOutcomeError    = "error"
)

// tracerOf returns tp's tracer, or nil when tp is nil (no spans, no work).
func tracerOf(tp trace.TracerProvider) trace.Tracer {
	if tp == nil {
		return nil
	}
	return telemetry.Tracer(tp)
}

// startClientSpan starts a CLIENT span under parent's span (or under sc when parent has
// none and sc is valid). With a nil tracer it returns parent and a no-op span.
func startClientSpan(tr trace.Tracer, parent context.Context, sc trace.SpanContext, name string,
	attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	if tr == nil {
		return parent, trace.SpanFromContext(context.Background())
	}
	if !trace.SpanContextFromContext(parent).IsValid() && sc.IsValid() {
		parent = trace.ContextWithSpanContext(parent, sc)
	}
	return tr.Start(parent, name, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attrs...))
}

// endClientSpan records the outcome of an HTTP attempt and ends the span. A span whose
// attempt got no 2xx has status Error.
func endClientSpan(span trace.Span, outcome, reason string, status int, ok bool) {
	if span.IsRecording() {
		attrs := []attribute.KeyValue{attribute.String("outcome", outcome)}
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

// serverAddress is the server.address attribute of a request to raw: its host name, or ""
// when raw does not parse or its host is an IP literal (ADR 0034 §5: never an address).
// Nothing else of the URL (path, query, user information) is ever recorded.
func serverAddress(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	h := strings.ToLower(u.Hostname())
	if h == "" {
		return ""
	}
	if _, err := netip.ParseAddr(h); err == nil {
		return ""
	}
	return h
}

// serverAddressAttr returns the server.address attribute of raw, if it has one.
func serverAddressAttr(raw string) []attribute.KeyValue {
	if h := serverAddress(raw); h != "" {
		return []attribute.KeyValue{attribute.String("server.address", h)}
	}
	return nil
}
