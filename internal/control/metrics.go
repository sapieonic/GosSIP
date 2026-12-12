package control

import (
	"context"
	"net/http"
	"time"

	"github.com/sapieonic/gossip/internal/telemetry"
)

// reqInfo collects what the tracing and metrics middlewares need from inner middlewares:
// the authenticated consumer (auth) and the matched route pattern (route). Inner handlers
// get a copy of the request, so they write into this shared holder instead. The outermost
// of the two middlewares creates it and the other reuses it.
type reqInfo struct {
	consumer string
	route    string
}

// withReqInfo returns r's holder, creating one (and a request carrying it) when r has none.
func withReqInfo(r *http.Request) (*reqInfo, *http.Request) {
	if ri := reqInfoFrom(r.Context()); ri != nil {
		return ri, r
	}
	ri := &reqInfo{}
	return ri, r.WithContext(context.WithValue(r.Context(), reqInfoKey{}, ri))
}

type reqInfoKey struct{}

func reqInfoFrom(ctx context.Context) *reqInfo {
	ri, _ := ctx.Value(reqInfoKey{}).(*reqInfo)
	return ri
}

// statusWriter remembers the status code written and the API error code of an error
// response (noteErrorCode).
type statusWriter struct {
	http.ResponseWriter
	code    int
	errCode string
}

// noteErrorCode tells every statusWriter in w's wrapping chain the API error code of the
// response being written.
func noteErrorCode(w http.ResponseWriter, code string) {
	for w != nil {
		if sw, ok := w.(*statusWriter); ok {
			sw.errCode = code
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = u.Unwrap()
	}
}

func (w *statusWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// metricsMiddleware records sip_control_requests_total and sip_control_request_seconds with
// the route pattern (never the raw path) and the authenticated consumer.
func metricsMiddleware(m *telemetry.Metrics, now func() time.Time) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := now()
			ri, r := withReqInfo(r)
			sw := &statusWriter{ResponseWriter: w}
			next.ServeHTTP(sw, r)
			route := ri.route
			if route == "" {
				route = "unmatched"
			}
			consumer := ri.consumer
			if consumer == "" {
				consumer = telemetry.ConsumerNone
			}
			code := sw.code
			if code == 0 {
				code = http.StatusOK
			}
			m.ControlRequest(consumer, route, methodLabel(r.Method), code, now().Sub(start).Seconds())
		})
	}
}

// methodLabel bounds the method label: a client may send any token as the method, so only
// the standard methods are kept and every other value is "other".
func methodLabel(m string) string {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodOptions, http.MethodConnect, http.MethodTrace:
		return m
	}
	return "other"
}
