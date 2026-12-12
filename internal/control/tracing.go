package control

import (
	"net/http"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/telemetry"
)

// TraceIDHeader carries the request's trace id (32 lower-case hex digits) on the response,
// next to X-Request-Id, while tracing is on (ADR 0034 §6).
const TraceIDHeader = telemetry.HeaderTraceID

// spanUnmatched names the span of a request that matched no operation.
const spanUnmatched = "unmatched"

// tracingMiddleware makes one SERVER span per request (ADR 0034 §6), parented on the
// traceparent and tracestate the propagator extracts (none when prop is nil), and puts the
// trace id in X-Gossip-Trace-Id before any handler writes. The span is renamed to the
// matched route pattern ("POST /v1/calls"), or "unmatched", once the request is served, and
// gets the method, route, status, request id, authenticated consumer and, for 4xx and 5xx,
// the API error code as error.type. It never records the raw path, the query, the client
// address or any header. GET /v1/health (polled by monitors) gets no span, but its response
// still echoes an incoming trace id. With a nil tp the middleware does nothing.
func tracingMiddleware(tp trace.TracerProvider, prop propagation.TextMapPropagator) func(http.Handler) http.Handler {
	if tp == nil {
		return func(next http.Handler) http.Handler { return next }
	}
	tracer := telemetry.Tracer(tp)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			if prop != nil {
				ctx = prop.Extract(ctx, propagation.HeaderCarrier(r.Header))
			}
			if r.Method == http.MethodGet && isHealthPath(r.URL.Path) {
				setTraceIDHeader(w, trace.SpanContextFromContext(ctx))
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
			ctx, span := tracer.Start(ctx, spanUnmatched, trace.WithSpanKind(trace.SpanKindServer),
				trace.WithAttributes(
					attribute.String("http.request.method", spanMethod(r.Method)),
					attribute.String("request_id", RequestIDFrom(ctx)),
				))
			defer span.End()
			setTraceIDHeader(w, span.SpanContext())
			ri, r := withReqInfo(r.WithContext(ctx))
			sw := &statusWriter{ResponseWriter: w}
			next.ServeHTTP(sw, r)
			finishServerSpan(span, ri, sw)
		})
	}
}

// finishServerSpan names the span after the matched route and records the outcome.
func finishServerSpan(span trace.Span, ri *reqInfo, sw *statusWriter) {
	if !span.IsRecording() {
		return
	}
	code := sw.code
	if code == 0 {
		code = http.StatusOK
	}
	attrs := make([]attribute.KeyValue, 0, 4)
	if ri.route != "" {
		span.SetName(ri.route)
		if _, tmpl, ok := strings.Cut(ri.route, " "); ok {
			attrs = append(attrs, attribute.String("http.route", tmpl))
		}
	}
	attrs = append(attrs, attribute.Int("http.response.status_code", code))
	if ri.consumer != "" {
		attrs = append(attrs, attribute.String("consumer", ri.consumer))
	}
	if code >= http.StatusBadRequest {
		et := sw.errCode
		if et == "" {
			et = strconv.Itoa(code)
		}
		attrs = append(attrs, attribute.String("error.type", et))
	}
	span.SetAttributes(attrs...)
	if code >= http.StatusInternalServerError {
		span.SetStatus(codes.Error, sw.errCode)
	}
}

// setTraceIDHeader puts sc's trace id in X-Gossip-Trace-Id when sc is valid.
func setTraceIDHeader(w http.ResponseWriter, sc trace.SpanContext) {
	if sc.IsValid() {
		w.Header().Set(TraceIDHeader, sc.TraceID().String())
	}
}

// spanMethod is the http.request.method attribute: a standard method, else "_OTHER"
// (semantic conventions), so a client cannot put arbitrary text in a span.
func spanMethod(m string) string {
	if l := methodLabel(m); l != "other" {
		return l
	}
	return "_OTHER"
}
