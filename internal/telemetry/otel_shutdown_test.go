package telemetry

import (
	"context"
	"runtime"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/sapieonic/gossip/internal/telemetry/otlptest"
)

// waitGoroutines waits until the number of goroutines is back to at most base; it
// fails the test with a dump of them if that does not happen within d.
func waitGoroutines(t *testing.T, base int, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		n := runtime.NumGoroutine()
		if n <= base {
			return
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			buf = buf[:runtime.Stack(buf, true)]
			t.Fatalf("%d goroutines, want at most %d:\n%s", n, base, buf)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// With the collector black-holed and a batch of every signal waiting, Shutdown returns
// within its budget, stops every batcher (no goroutine or export outlives it) and counts
// what it could not send: the traces drain does not use up the budget of the logs.
func TestOTelShutdownBlackholeStopsEverySignal(t *testing.T) {
	r := otlptest.NewReceiver(t)
	r.SetBlackhole(true)
	base := runtime.NumGoroutine()

	opts := testOTelOptions(r)
	opts.ExportTimeout = 10 * time.Second
	o, err := NewOTel(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	m, err := New(Options{Readers: []sdkmetric.Reader{o.MetricReader()}, Resource: o.Resource()})
	if err != nil {
		t.Fatal(err)
	}
	const spans, logs = 5, 7
	for range spans {
		_, span := o.Tracer().Start(t.Context(), "x")
		span.End()
	}
	for range logs {
		var rec otellog.Record
		rec.SetBody(attribute.StringValue("queued"))
		o.LoggerProvider().Logger(ScopeName).Emit(t.Context(), rec)
	}

	const budget = 300 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	start := time.Now()
	_ = o.Shutdown(ctx)
	if d := time.Since(start); d > budget+200*time.Millisecond {
		t.Errorf("Shutdown took %s with a %s budget", d, budget)
	}
	_ = m.Shutdown(context.Background())

	stats := map[string]SignalStats{}
	for _, s := range o.Stats() {
		stats[s.Signal] = s
	}
	if s := stats[SignalTraces]; s.Dropped[DropShutdown] != spans || s.Queued != 0 {
		t.Errorf("traces %+v", s)
	}
	if s := stats[SignalLogs]; s.Dropped[DropShutdown] != logs || s.Queued != 0 {
		t.Errorf("logs %+v", s)
	}
	// Close the receiver's idle connections so only leaked goroutines remain.
	r.HTTPClient().CloseIdleConnections()
	waitGoroutines(t, base, 2*time.Second)
}
