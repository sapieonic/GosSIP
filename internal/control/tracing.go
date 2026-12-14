package control

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/telemetry"
)

// spanUnmatched names the span of a request that matched no operation.
const spanUnmatched = "unmatched"

// tracingMiddleware makes one SERVER span per request (ADR 0034 §6) and puts the trace id
// in X-Gossip-Trace-Id before any handler writes. For a request whose bearer token
// authenticated (identifyMiddleware runs first), the span is parented on the traceparent
// and tracestate the propagator extracts (none when prop is nil). Any other request cannot
// choose its trace or force sampling (ADR 0041): its span is a new root, sampled by the
// operator's ratio alone, and a valid incoming traceparent is kept only as a span link. The span is renamed to the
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
			remote := ctx
			if prop != nil {
				remote = prop.Extract(ctx, boundedCarrier{propagation.HeaderCarrier(r.Header)})
			}
			if r.Method == http.MethodGet && isHealthPath(r.URL.Path) {
				// No span: the client only gets its own trace id back.
				setTraceIDHeader(w, trace.SpanContextFromContext(remote))
				next.ServeHTTP(w, r.WithContext(remote))
				return
			}
			opts := []trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindServer)}
			if authResultFrom(ctx).authenticated() {
				ctx = remote
			} else {
				// An unauthenticated traceparent is a link, never the parent (ADR 0041).
				opts = append(opts, trace.WithNewRoot())
				if sc := trace.SpanContextFromContext(remote); sc.IsValid() {
					opts = append(opts, trace.WithLinks(trace.Link{SpanContext: sc.WithTraceState(trace.TraceState{})}))
				}
			}
			ctx, span := tracer.Start(ctx, spanUnmatched, opts...)
			defer span.End()
			if span.IsRecording() { // the request id of an unrecorded span is not worked out
				span.SetAttributes(
					attribute.String("http.request.method", spanMethod(r.Method)),
					attribute.String("request_id", spanRequestID(ctx)),
				)
			}
			setTraceIDHeader(w, span.SpanContext())
			ri, w, r := withReqInfo(w, r.WithContext(ctx))
			next.ServeHTTP(w, r)
			finishServerSpan(span, ri)
		})
	}
}

// maxTraceState bounds the incoming tracestate (all its header lines joined, in bytes). A
// longer one is dropped before extraction: the traceparent still applies, but no vendor
// state is parsed, kept on the spans or passed to the consumer (ADR 0035).
const maxTraceState = 512

// boundedCarrier is the request's headers as the propagator reads them, without a
// tracestate longer than maxTraceState.
type boundedCarrier struct{ propagation.HeaderCarrier }

func (c boundedCarrier) Get(key string) string {
	if isTraceState(key) {
		return strings.Join(c.Values(key), ",")
	}
	return c.HeaderCarrier.Get(key)
}

func (c boundedCarrier) Values(key string) []string {
	v := c.HeaderCarrier.Values(key)
	if !isTraceState(key) {
		return v
	}
	n := 0
	for _, s := range v {
		n += len(s) + 1
	}
	if n-1 > maxTraceState {
		return nil
	}
	return v
}

func isTraceState(key string) bool { return strings.EqualFold(key, "tracestate") }

// maxSpanRequestID bounds a client's X-Request-Id on the span.
const maxSpanRequestID = 64

// spanRequestID is the request_id span attribute: the request id when the server made it or
// when it has the shape of an id (hex, a UUID or a ULID, at most 64 characters); any other
// client value (up to 128 printable characters are accepted for logs and the response) is
// replaced on the span by a fresh server id, so a client cannot put free text in Tempo.
// Lines logged in the request still carry the trace id.
func spanRequestID(ctx context.Context) string {
	id := RequestIDFrom(ctx)
	if requestIDGenerated(ctx) || strictRequestID(id) {
		return id
	}
	return newRequestID()
}

// strictRequestID reports whether s is hex, a UUID (hex and hyphens) or a ULID (Crockford
// base32), at most 64 characters.
func strictRequestID(s string) bool {
	if s == "" || len(s) > maxSpanRequestID {
		return false
	}
	return isHexOrUUID(s) || isULID(s)
}

func isHexOrUUID(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') && c != '-' {
			return false
		}
	}
	return s[0] != '-' && s[len(s)-1] != '-'
}

// isULID: 26 characters of Crockford base32 (no I, L, O or U).
func isULID(s string) bool {
	if len(s) != 26 {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch c := s[i] | 0x20; { // lower-case letters; digits unchanged
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'z' && c != 'i' && c != 'l' && c != 'o' && c != 'u':
		default:
			return false
		}
	}
	return true
}

// finishServerSpan names the span after the matched route and records the outcome.
func finishServerSpan(span trace.Span, ri *reqInfo) {
	if !span.IsRecording() {
		return
	}
	sw := ri.sw
	code := sw.status()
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

// setTraceIDHeader puts sc's trace id (32 lower-case hex digits) in X-Gossip-Trace-Id,
// next to X-Request-Id, when sc is valid (ADR 0034 §6).
func setTraceIDHeader(w http.ResponseWriter, sc trace.SpanContext) {
	if sc.IsValid() {
		w.Header().Set(telemetry.HeaderTraceID, sc.TraceID().String())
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
