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

// LogOptions configure NewLogger.
type LogOptions struct {
	// Stdout receives the JSON lines; nil: no stdout sink (GOSSIP_LOG_STDOUT=false).
	Stdout io.Writer
	// Level is the minimum level of both sinks; nil: info.
	Level slog.Leveler //nolint:misspell // stdlib identifier
	// OTel supplies its LoggerProvider when LogsEnabled(); nil: no OTLP sink.
	OTel *OTel
	// Version, when set, is attached to every record of both sinks as "version" (the build
	// version, as in gossip_build_info and the resource's service.version), so that lines
	// shipped from stdout by a host agent can be filtered by release like OTLP records.
	Version string
}

// NewLogger returns the process logger (ADR 0033): one level check, then a fan-out of the
// stdout JSON handler (today's lines, plus trace_id and span_id inside a span) and the
// OTLP handler (the otelslog bridge, after converting values so that core.Secret stays
// redacted). Every record carries version when o.Version is set. With neither sink it
// discards.
func NewLogger(o LogOptions) *slog.Logger {
	var stdout slog.Handler
	if o.Stdout != nil {
		stdout = newJSONHandler(o.Stdout, o.Level)
	}
	otlp := newOTLPHandler(o.OTel)
	if stdout == nil && otlp == nil {
		return slog.New(slog.DiscardHandler)
	}
	log := slog.New(newFanoutHandler(o.Level, stdout, otlp))
	if o.Version != "" {
		log = log.With(KeyVersion, o.Version)
	}
	return log
}

// newJSONHandler is the stdout sink. Values of type core.Secret are redacted by their
// LogValue, MarshalJSON and Format methods, so this handler needs no special filtering.
func newJSONHandler(w io.Writer, level slog.Leveler) slog.Handler { //nolint:misspell // stdlib identifier
	return slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level, ReplaceAttr: readableDurations})
}

// readableDurations writes time.Duration values as Go duration strings ("10m0s") rather
// than integer nanoseconds, which operators cannot read at a glance. It also redacts a
// value holding a map keyed by a secret type, whose keys encoding/json would write raw
// (hasRawSecretKeys); an error the handler writes as its Error() text is not walked.
func readableDurations(_ []string, a slog.Attr) slog.Attr {
	switch a.Value.Kind() {
	case slog.KindDuration:
		return slog.String(a.Key, a.Value.Duration().String())
	case slog.KindAny:
		x := a.Value.Any()
		if !isPlainError(x) && hasRawSecretKeys(x) {
			return slog.String(a.Key, redacted)
		}
	default:
	}
	return a
}

// Log attribute keys shared by every package.
const (
	KeyCallID   = "call_id"
	KeyConsumer = "consumer"
	KeyTrunk    = "trunk"
	KeyVersion  = "version" // the build version, on every record (LogOptions.Version)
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
