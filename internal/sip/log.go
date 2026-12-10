package sip

import (
	"context"
	"errors"
	"log/slog"
	"net"

	siplib "github.com/emiago/sipgo/sip"
)

// noisyMessages are sipgo log messages that show up during normal operation
// (LE §2.6 item 10) or that our own design causes on purpose (a dropped TCP
// source makes sipgo log "Read filter error"). They are demoted to debug.
var noisyMessages = map[string]struct{}{
	"TCP ref went negative":                              {},
	"UDP ref went negative on try close":                 {},
	"WS ref went negative":                               {},
	"connection pool not clean cleanup":                  {},
	"Read filter error":                                  {},
	"SIP request handler not found":                      {},
	"Unhandled sip request. OnRequest handler not added": {},
	"TransactionLayer: Unhandled sip response. Possible retransmissions. Set UnhandledResponseHandler": {},
}

// NewLogHandler wraps h for sipgo's logs: Info records become Debug (sipgo is
// chatty at Info), and the known noisy warnings become Debug too. Warnings and
// errors that may matter pass through unchanged.
func NewLogHandler(h slog.Handler) slog.Handler {
	return noiseFilter{h: h}
}

// SetLibraryLogger routes sipgo's package-level default logger (used by a
// few code paths that have no per-instance logger, such as connection
// reference counting) to l through NewLogHandler. sipgo keeps this in a
// global, so call it once at start-up, before any Stack is created.
func SetLibraryLogger(l *slog.Logger) {
	siplib.SetDefaultLogger(slog.New(NewLogHandler(l.Handler())))
}

type noiseFilter struct{ h slog.Handler }

func (f noiseFilter) Enabled(ctx context.Context, l slog.Level) bool {
	return f.h.Enabled(ctx, l) || f.h.Enabled(ctx, slog.LevelDebug)
}

func (f noiseFilter) Handle(ctx context.Context, r slog.Record) error {
	if demote(r) {
		r.Level = slog.LevelDebug
	}
	if !f.h.Enabled(ctx, r.Level) {
		return nil
	}
	return f.h.Handle(ctx, r)
}

func demote(r slog.Record) bool {
	if r.Level <= slog.LevelDebug {
		return false
	}
	if r.Level <= slog.LevelInfo {
		return true
	}
	_, noisy := noisyMessages[r.Message]
	return noisy || r.Message == "Read error" && timeoutErr(r)
}

// timeoutErr reports whether r carries an "error" attribute that is a
// network timeout: an idle TCP connection reaching its read deadline
// (Config.TCPIdleTimeout, Config.TCPFirstMessageTimeout) is closed on
// purpose.
func timeoutErr(r slog.Record) bool {
	found := false
	r.Attrs(func(a slog.Attr) bool {
		if err, ok := a.Value.Any().(error); ok && a.Key == "error" {
			var ne net.Error
			found = errors.As(err, &ne) && ne.Timeout()
			return false
		}
		return true
	})
	return found
}

func (f noiseFilter) WithAttrs(as []slog.Attr) slog.Handler {
	return noiseFilter{h: f.h.WithAttrs(as)}
}

func (f noiseFilter) WithGroup(name string) slog.Handler {
	return noiseFilter{h: f.h.WithGroup(name)}
}
