// Package telemetry provides GosSIP's structured logger, its metrics (an
// OpenTelemetry meter exported in Prometheus format, built from one table that
// is also the published manifest, docs/metrics.md) and the ops HTTP handler.
//
// telemetry is a leaf package: it imports no other GosSIP package. Adapters
// from other packages' hook types to *Metrics live in telemetry/adapters.
package telemetry

import (
	"context"
	"io"
	"log/slog"
)

// NewLogger returns a JSON slog logger writing to w at the given minimum
// level. Values of type core.Secret are redacted by their LogValue method,
// so this handler needs no special filtering.
func NewLogger(w io.Writer, level slog.Leveler) *slog.Logger { //nolint:misspell // stdlib identifier
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level, ReplaceAttr: readableDurations}))
}

// readableDurations writes time.Duration values as Go duration strings ("10m0s") rather
// than integer nanoseconds, which operators cannot read at a glance.
func readableDurations(_ []string, a slog.Attr) slog.Attr {
	if a.Value.Kind() == slog.KindDuration {
		return slog.String(a.Key, a.Value.Duration().String())
	}
	return a
}

// Log attribute keys shared by every package.
const (
	KeyCallID   = "call_id"
	KeyConsumer = "consumer"
	KeyTrunk    = "trunk"
)

// WithCall returns log with call_id and consumer attached, for call-scoped
// logging. A nil log uses slog.Default().
func WithCall(log *slog.Logger, callID, consumer string) *slog.Logger {
	return orDefault(log).With(KeyCallID, callID, KeyConsumer, consumer)
}

// WithConsumer returns log with consumer attached.
func WithConsumer(log *slog.Logger, consumer string) *slog.Logger {
	return orDefault(log).With(KeyConsumer, consumer)
}

type loggerKey struct{}

// ContextWithLogger returns ctx carrying log.
func ContextWithLogger(ctx context.Context, log *slog.Logger) context.Context {
	return context.WithValue(ctx, loggerKey{}, log)
}

// LoggerFrom returns the logger carried by ctx, or fallback (slog.Default()
// when nil) if there is none.
func LoggerFrom(ctx context.Context, fallback *slog.Logger) *slog.Logger {
	if l, ok := ctx.Value(loggerKey{}).(*slog.Logger); ok && l != nil {
		return l
	}
	return orDefault(fallback)
}

func orDefault(log *slog.Logger) *slog.Logger {
	if log == nil {
		return slog.Default()
	}
	return log
}
