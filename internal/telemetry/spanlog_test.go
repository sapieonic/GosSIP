package telemetry

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"go.opentelemetry.io/otel/trace"
)

// ctxHandler records the span context of every record it handles, and the groups and
// attributes it was built with.
type ctxHandler struct {
	got   *[]trace.SpanContext
	attrs []slog.Attr
	group string
}

func (h *ctxHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *ctxHandler) Handle(ctx context.Context, _ slog.Record) error {
	*h.got = append(*h.got, trace.SpanContextFromContext(ctx))
	return nil
}

func (h *ctxHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	c := *h
	c.attrs = append(append([]slog.Attr(nil), h.attrs...), attrs...)
	return &c
}

func (h *ctxHandler) WithGroup(name string) slog.Handler {
	c := *h
	c.group = name
	return &c
}

func otherSpanContext(t *testing.T) trace.SpanContext {
	t.Helper()
	tid, _ := trace.TraceIDFromHex("0af7651916cd43dd8448eb211c80319c")
	sid, _ := trace.SpanIDFromHex("b7ad6b7169203331")
	return trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled})
}

func TestLoggerWithSpanBindsSpan(t *testing.T) {
	var got []trace.SpanContext
	sc := testSpanContext(t, true)
	log := LoggerWithSpan(slog.New(&ctxHandler{got: &got}), sc)
	log.Info("no ctx")
	log.InfoContext(context.Background(), "background ctx")
	if len(got) != 2 {
		t.Fatalf("handled %d records, want 2", len(got))
	}
	for i, g := range got {
		if !g.Equal(sc) {
			t.Errorf("record %d: span %v, want %v", i, g, sc)
		}
	}
}

func TestLoggerWithSpanContextSpanWins(t *testing.T) {
	var got []trace.SpanContext
	log := LoggerWithSpan(slog.New(&ctxHandler{got: &got}), testSpanContext(t, true))
	other := otherSpanContext(t)
	log.InfoContext(trace.ContextWithSpanContext(context.Background(), other), "ctx span")
	if len(got) != 1 || !got[0].Equal(other) {
		t.Fatalf("got %v, want the context's span %v", got, other)
	}
}

func TestLoggerWithSpanWithAndGroupKeepSpan(t *testing.T) {
	var got []trace.SpanContext
	sc := testSpanContext(t, false)
	log := LoggerWithSpan(slog.New(&ctxHandler{got: &got}), sc)
	log.With("call_id", "call_1").Info("with")
	log.WithGroup("g").Info("group")
	log.With("a", 1).WithGroup("g").With("b", 2).Info("both")
	if len(got) != 3 {
		t.Fatalf("handled %d records, want 3", len(got))
	}
	for i, g := range got {
		if !g.Equal(sc) {
			t.Errorf("record %d: span %v, want %v", i, g, sc)
		}
	}
}

func TestLoggerWithSpanRebindReplaces(t *testing.T) {
	var got []trace.SpanContext
	other := otherSpanContext(t)
	log := LoggerWithSpan(LoggerWithSpan(slog.New(&ctxHandler{got: &got}), testSpanContext(t, true)), other)
	log.Info("rebound")
	if len(got) != 1 || !got[0].Equal(other) {
		t.Fatalf("got %v, want %v", got, other)
	}
}

func TestLoggerWithSpanInvalidAndNil(t *testing.T) {
	base := slog.New(slog.DiscardHandler)
	if LoggerWithSpan(base, trace.SpanContext{}) != base {
		t.Fatal("invalid span context: logger changed")
	}
	if LoggerWithSpan(nil, trace.SpanContext{}) != slog.Default() {
		t.Fatal("nil logger, invalid span: want slog.Default()")
	}
	if LoggerWithSpan(nil, testSpanContext(t, true)) == nil {
		t.Fatal("nil logger, valid span: got nil")
	}
}

// A Debug line below the level costs nothing on a span-bound logger: the span context is
// built once, not per Enabled check.
func TestLoggerWithSpanDisabledLineDoesNotAllocate(t *testing.T) {
	log := LoggerWithSpan(NewLogger(LogOptions{Stdout: io.Discard, Level: slog.LevelInfo}), testSpanContext(t, true))
	if n := testing.AllocsPerRun(100, func() { log.Debug("hidden") }); n != 0 {
		t.Errorf("disabled Debug allocates %v times, want 0", n)
	}
}

func BenchmarkLoggerWithSpanDisabledDebug(b *testing.B) {
	tid, _ := trace.TraceIDFromHex("0af7651916cd43dd8448eb211c80319c")
	sid, _ := trace.SpanIDFromHex("b7ad6b7169203331")
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled})
	log := LoggerWithSpan(NewLogger(LogOptions{Stdout: io.Discard, Level: slog.LevelInfo}), sc)
	b.ReportAllocs()
	for b.Loop() {
		log.Debug("hidden")
	}
}
