package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// The "export failing" line names the endpoint by scheme and host only, keeps at most
// 200 bytes of the collector's answer, and scrubs the credential of a Basic header in
// every form: encoded, decoded, and the instance id and token on their own.
func TestExportFailureLogRedactsEndpointBodyAndBasicParts(t *testing.T) {
	const id, token = "test-instance", "test-token-secret" // testAuth decoded
	var logBuf syncWriter
	o := &OTel{signals: map[string]*signalState{}, secrets: headerSecrets(map[string]string{"Authorization": testAuth})}
	st := &signalState{signal: SignalLogs}
	o.signals[SignalLogs] = st
	o.SetWarnLogger(slog.New(slog.NewJSONHandler(&logBuf, nil)), nil)

	body := "invalid credentials for " + id + ":" + token + " (instance " + id + ", token " + token + ") " + strings.Repeat("x", 400)
	fails := []error{
		errors.New("failed to send logs to https://otlp.example.net/otlp/tenant-path/v1/logs?q=1: 401 Unauthorized (body: " + body + ")"),
		&url.Error{Op: "Post", URL: "https://otlp.example.net/otlp/tenant-path/v1/logs", Err: errors.New("dial tcp: connection refused")},
		fmt.Errorf("retry-able request failure: body: %s", body),
	}
	for _, err := range fails {
		st.lastWarn = time.Time{}
		o.exportFailed(st, err)
	}
	lines := strings.Split(strings.TrimSpace(logBuf.String()), "\n")
	if len(lines) != len(fails) {
		t.Fatalf("%d lines:\n%s", len(lines), logBuf.String())
	}
	for i, line := range lines {
		for _, leak := range []string{"tenant-path", "/v1/logs", "q=1", id, token, testAuth, "dGVzdC1pbnN0YW5jZTp0ZXN0LXRva2VuLXNlY3JldA"} {
			if strings.Contains(line, leak) {
				t.Errorf("line %d contains %q: %s", i, leak, line)
			}
		}
		var rec struct{ Error string }
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(rec.Error, "https://otlp.example.net") && !strings.Contains(rec.Error, "body:") {
			t.Errorf("line %d lost the endpoint host: %s", i, rec.Error)
		}
		if j := strings.Index(rec.Error, "body: "); j >= 0 {
			if n := len(rec.Error) - j - len("body: "); n > 200+len("…") {
				t.Errorf("line %d: body excerpt of %d bytes: %s", i, n, rec.Error)
			}
		}
	}
}

// blockingSpanExporter blocks every export until its ctx ends.
type blockingSpanExporter struct{ started chan struct{} }

func (e *blockingSpanExporter) ExportSpans(ctx context.Context, _ []sdktrace.ReadOnlySpan) error {
	select {
	case e.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return ctx.Err()
}
func (e *blockingSpanExporter) Shutdown(context.Context) error { return nil }

// Drops for a full queue raise the same rate-limited warning as failed exports: one line
// a minute per signal, with the reason and the count.
func TestQueueFullDropsWarnOnce(t *testing.T) {
	exp := &blockingSpanExporter{started: make(chan struct{}, 1)}
	o := newTestOTel(t, OTelOptions{
		Enabled: true, Traces: true, SpanExporter: exp, Resource: ResourceOptions{ServiceName: "gossip"},
		SpanQueue: 2, MaxBatch: 1, SpanInterval: time.Hour, ExportTimeout: time.Hour,
	})
	var logBuf syncWriter
	o.SetWarnLogger(slog.New(slog.NewJSONHandler(&logBuf, nil)), nil)
	tr := o.Tracer()
	_, span := tr.Start(t.Context(), "first")
	span.End()
	<-exp.started // the batcher holds one span in a stuck export
	const spans = 50
	for range spans {
		_, span := tr.Start(t.Context(), "x")
		span.End()
	}
	if got := o.Stats()[0].Dropped[DropQueueFull]; got < spans-2 {
		t.Errorf("queue_full = %d, want at least %d", got, spans-2)
	}
	out := logBuf.String()
	if n := strings.Count(out, `"msg":"telemetry dropping"`); n != 1 {
		t.Fatalf("%d dropping lines, want 1:\n%s", n, out)
	}
	for _, want := range []string{`"level":"WARN"`, `"component":"traces"`, `"reason":"queue_full"`, `"dropped":1`} {
		if !strings.Contains(out, want) {
			t.Errorf("dropping line lacks %s: %s", want, out)
		}
	}
}
