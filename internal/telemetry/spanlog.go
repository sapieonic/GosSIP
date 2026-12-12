package telemetry

import (
	"context"
	"log/slog"

	"go.opentelemetry.io/otel/trace"
)

// LoggerWithSpan returns log with sc bound: every record it emits is handled with sc in its
// context unless the record's own context already has a valid span. log nil → slog.Default().
// sc invalid → log unchanged.
func LoggerWithSpan(log *slog.Logger, sc trace.SpanContext) *slog.Logger {
	if log == nil {
		log = slog.Default()
	}
	if !sc.IsValid() {
		return log
	}
	h := log.Handler()
	if sh, ok := h.(*spanHandler); ok {
		h = sh.next // rebinding replaces the span, it does not stack wrappers
	}
	return slog.New(&spanHandler{next: h, sc: sc, bg: trace.ContextWithSpanContext(context.Background(), sc)})
}

// spanHandler puts a bound span context into the context of every record that has none.
type spanHandler struct {
	next slog.Handler
	sc   trace.SpanContext
	bg   context.Context // context.Background() with sc, built once so a disabled line allocates nothing
}

func (h *spanHandler) ctx(ctx context.Context) context.Context {
	if ctx == nil || ctx == context.Background() {
		return h.bg
	}
	if trace.SpanContextFromContext(ctx).IsValid() {
		return ctx
	}
	return trace.ContextWithSpanContext(ctx, h.sc)
}

func (h *spanHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.next.Enabled(h.ctx(ctx), l)
}

func (h *spanHandler) Handle(ctx context.Context, r slog.Record) error {
	return h.next.Handle(h.ctx(ctx), r)
}

func (h *spanHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &spanHandler{next: h.next.WithAttrs(attrs), sc: h.sc, bg: h.bg}
}

func (h *spanHandler) WithGroup(name string) slog.Handler {
	return &spanHandler{next: h.next.WithGroup(name), sc: h.sc, bg: h.bg}
}
