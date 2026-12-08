// Package telemetry provides GosSIP's structured logger and, later, its
// metrics.
package telemetry

import (
	"io"
	"log/slog"
)

// NewLogger returns a JSON slog logger writing to w at the given minimum
// level. Values of type core.Secret are redacted by their LogValue method,
// so this handler needs no special filtering.
func NewLogger(w io.Writer, level slog.Leveler) *slog.Logger { //nolint:misspell // stdlib identifier
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level}))
}
