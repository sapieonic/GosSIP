// Package otlptest is an in-process OTLP/HTTP receiver for tests: it accepts protobuf
// requests (gzip or not) on /v1/traces, /v1/metrics and /v1/logs under any base path and
// keeps what it decodes, so a test can point the real exporters at it.
package otlptest

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

// maxBody bounds one request body (decompressed).
const maxBody = 64 << 20

// Receiver is an OTLP/HTTP receiver on an httptest.Server. Every request's body and
// headers are kept (Raw, Headers); the decoded signals are kept only for requests it
// answered with 200. Its methods are safe for concurrent use.
type Receiver struct {
	srv  *httptest.Server
	stop chan struct{}

	mu        sync.Mutex
	status    int
	blackhole bool
	raw       [][]byte
	headers   []http.Header
	spans     []*tracepb.ResourceSpans
	logs      []*logspb.ResourceLogs
	metrics   []*metricspb.ResourceMetrics
}

// NewReceiver starts a receiver; t.Cleanup closes it.
func NewReceiver(t testing.TB) *Receiver {
	t.Helper()
	r := &Receiver{stop: make(chan struct{})}
	r.srv = httptest.NewServer(http.HandlerFunc(r.serve))
	var once sync.Once
	t.Cleanup(func() {
		once.Do(func() {
			close(r.stop) // releases blackholed requests so Close does not wait for them
			r.srv.Close()
		})
	})
	return r
}

// URL is the base URL for OTelOptions.Endpoint.
func (r *Receiver) URL() string { return r.srv.URL }

// HTTPClient returns a client that reaches the receiver.
func (r *Receiver) HTTPClient() *http.Client { return r.srv.Client() }

// SetStatus answers every request with code (0: 200). With a code other than 200 the
// body is still kept in Raw but nothing is decoded.
func (r *Receiver) SetStatus(code int) {
	r.mu.Lock()
	r.status = code
	r.mu.Unlock()
}

// SetBlackhole makes the receiver accept requests and never answer them (until the
// receiver is closed or the client gives up).
func (r *Receiver) SetBlackhole(on bool) {
	r.mu.Lock()
	r.blackhole = on
	r.mu.Unlock()
}

func (r *Receiver) serve(w http.ResponseWriter, req *http.Request) {
	body, err := readBody(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	r.raw = append(r.raw, body)
	r.headers = append(r.headers, req.Header.Clone())
	status, blackhole := r.status, r.blackhole
	r.mu.Unlock()

	if blackhole {
		select {
		case <-req.Context().Done():
		case <-r.stop:
		}
		return
	}
	if status != 0 && status != http.StatusOK {
		w.WriteHeader(status)
		return
	}

	var resp proto.Message
	switch {
	case strings.HasSuffix(req.URL.Path, "/v1/traces"):
		var in coltracepb.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.mu.Lock()
		r.spans = append(r.spans, in.GetResourceSpans()...)
		r.mu.Unlock()
		resp = &coltracepb.ExportTraceServiceResponse{}
	case strings.HasSuffix(req.URL.Path, "/v1/logs"):
		var in collogspb.ExportLogsServiceRequest
		if err := proto.Unmarshal(body, &in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.mu.Lock()
		r.logs = append(r.logs, in.GetResourceLogs()...)
		r.mu.Unlock()
		resp = &collogspb.ExportLogsServiceResponse{}
	case strings.HasSuffix(req.URL.Path, "/v1/metrics"):
		var in colmetricspb.ExportMetricsServiceRequest
		if err := proto.Unmarshal(body, &in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.mu.Lock()
		r.metrics = append(r.metrics, in.GetResourceMetrics()...)
		r.mu.Unlock()
		resp = &colmetricspb.ExportMetricsServiceResponse{}
	default:
		http.NotFound(w, req)
		return
	}
	out, err := proto.Marshal(resp)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/x-protobuf")
	_, _ = w.Write(out)
}

func readBody(req *http.Request) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(req.Body, maxBody))
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(req.Header.Get("Content-Encoding"), "gzip") {
		return body, nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer func() { _ = zr.Close() }()
	return io.ReadAll(io.LimitReader(zr, maxBody))
}

// Spans returns every span received, flattened; ResourceSpans has their resources.
func (r *Receiver) Spans() []*tracepb.Span {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*tracepb.Span
	for _, rs := range r.spans {
		for _, ss := range rs.GetScopeSpans() {
			out = append(out, ss.GetSpans()...)
		}
	}
	return out
}

// ResourceSpans returns every ResourceSpans received.
func (r *Receiver) ResourceSpans() []*tracepb.ResourceSpans {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*tracepb.ResourceSpans(nil), r.spans...)
}

// LogRecords returns every log record received, flattened; ResourceLogs has their
// resources.
func (r *Receiver) LogRecords() []*logspb.LogRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*logspb.LogRecord
	for _, rl := range r.logs {
		for _, sl := range rl.GetScopeLogs() {
			out = append(out, sl.GetLogRecords()...)
		}
	}
	return out
}

// ResourceLogs returns every ResourceLogs received.
func (r *Receiver) ResourceLogs() []*logspb.ResourceLogs {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*logspb.ResourceLogs(nil), r.logs...)
}

// Metrics returns every ResourceMetrics received.
func (r *Receiver) Metrics() []*metricspb.ResourceMetrics {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*metricspb.ResourceMetrics(nil), r.metrics...)
}

// Raw returns every request body received (decompressed), for byte searches.
func (r *Receiver) Raw() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]byte(nil), r.raw...)
}

// Headers returns the headers of every request received.
func (r *Receiver) Headers() []http.Header {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]http.Header(nil), r.headers...)
}

// WaitFor polls cond until it is true, and fails t if it is still false after d.
func (r *Receiver) WaitFor(t testing.TB, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("otlptest: condition not met within %v", d)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
