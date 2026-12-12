package callbacks

import (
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
)

// tracerOf returns tp's tracer, or nil when tp is nil (no spans, no work).
func tracerOf(tp trace.TracerProvider) trace.Tracer {
	if tp == nil {
		return nil
	}
	return telemetry.Tracer(tp)
}
