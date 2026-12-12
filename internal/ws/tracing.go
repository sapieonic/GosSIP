package ws

import (
	"context"
	"errors"
	"net/netip"
	"net/url"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/telemetry"
)

// SpanConnect is the span of one media socket upgrade (ADR 0034 §7).
const SpanConnect = "media_ws.connect"

// Outcomes of a media_ws.connect span.
const (
	OutcomeOpen    = "open"
	OutcomeRefused = "refused" // the consumer answered the upgrade with a status other than 101
	OutcomeTimeout = "timeout"
	OutcomeError   = "error"
)

// startConnectSpan starts the media_ws.connect CLIENT span under ctx's span. With no
// TracerProvider it returns ctx and a no-op span.
func startConnectSpan(ctx context.Context, streamURL string, opts Options) (context.Context, trace.Span) {
	if opts.TracerProvider == nil {
		return ctx, trace.SpanFromContext(context.Background())
	}
	attrs := []attribute.KeyValue{attribute.Bool("reconnect", opts.Reconnect)}
	if opts.CallID != "" {
		attrs = append(attrs, attribute.String("call_id", opts.CallID))
	}
	if h := serverAddress(streamURL); h != "" {
		attrs = append(attrs, attribute.String("server.address", h))
	}
	return telemetry.Tracer(opts.TracerProvider).Start(ctx, SpanConnect,
		trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attrs...))
}

// endConnectSpan records the upgrade's outcome (and the status of a refused upgrade) and
// ends the span. Every outcome but open has status Error. The error text is not recorded:
// it may name the URL.
func endConnectSpan(span trace.Span, err error) {
	if span.IsRecording() {
		outcome := OutcomeOpen
		var ue *UpgradeError
		switch {
		case err == nil:
		case errors.As(err, &ue):
			outcome = OutcomeRefused
			span.SetAttributes(attribute.Int("http.response.status_code", ue.StatusCode))
		case errors.Is(err, context.DeadlineExceeded):
			outcome = OutcomeTimeout
		default:
			outcome = OutcomeError
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		if err != nil {
			span.SetStatus(codes.Error, outcome)
		}
	}
	span.End()
}

// serverAddress is the host name of raw, or "" when raw does not parse or its host is an
// IP literal (ADR 0034 §5). Nothing else of the URL is recorded.
func serverAddress(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	h := strings.ToLower(u.Hostname())
	if _, err := netip.ParseAddr(h); h == "" || err == nil {
		return ""
	}
	return h
}
