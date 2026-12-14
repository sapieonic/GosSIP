package sip

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/core"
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
// errors that may matter pass through, except that a raw SIP message is never
// logged (ADR 0040): a record carrying one is reduced to the message's size,
// its kind and a fixed class of error, logged at Warn and rate-limited across
// the process (see reduceRaw). sipgo's transaction-layer failures, which quote
// the peer's start line, are reduced and limited the same way (reduceTx), and
// no attribute value is kept beyond maxLogValue bytes (ADR 0042).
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

// Enabled is true for errors whatever h's level, so that a parse failure
// (logged by sipgo at Error) is always counted (OnParseFailure).
func (f noiseFilter) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= slog.LevelError || f.h.Enabled(ctx, l) || f.h.Enabled(ctx, slog.LevelDebug)
}

func (f noiseFilter) Handle(ctx context.Context, r slog.Record) error {
	// Whether a reduced record is logged at all is decided before it is built, so a
	// flood of dropped lines costs little.
	if hasRaw, reasonLine := rawRecord(r); hasRaw || reasonLine { // guard:M45 — no raw message
		suppressed := 0
		if hasRaw {
			if h := parseFailureHook.Load(); h != nil {
				(*h)() // every parse failure is counted, logged or not
			}
			var ok bool
			if ok, suppressed = parseFailures.Allow(recordTime(r)); !ok { // guard:M53 — parse failure lines are rate-limited
				return nil
			}
		}
		r = withSuppressed(reduceRaw(r, hasRaw), suppressed)
	} else if txFailure(r) { // guard:M65 — no peer text in a transaction failure
		ok, suppressed := txFailures.Allow(recordTime(r))
		if !ok {
			return nil
		}
		r = withSuppressed(reduceTx(r), suppressed)
	} else if demote(r) {
		r.Level = slog.LevelDebug
	}
	if !f.h.Enabled(ctx, r.Level) {
		return nil
	}
	return f.h.Handle(ctx, capValues(r))
}

// recordTime is the time the rate limits use for r: its own, or now for a record built
// without one.
func recordTime(r slog.Record) time.Time {
	if r.Time.IsZero() {
		return time.Now()
	}
	return r.Time
}

// withSuppressed adds the number of lines a limiter dropped before r, if any.
func withSuppressed(r slog.Record, n int) slog.Record {
	if n > 0 {
		r.AddAttrs(slog.Int("suppressed", n))
	}
	return r
}

// maxLogValue is the most bytes of one attribute value a sipgo record keeps
// (a start line, an error text, a transaction key). Longer values are cut and
// marked with their length, so no value a peer can size is copied in full.
const maxLogValue = 256

// capValues cuts every string or error attribute of r longer than
// maxLogValue. It returns r unchanged when nothing is too long.
func capValues(r slog.Record) slog.Record {
	long := false
	r.Attrs(func(a slog.Attr) bool {
		_, long = capped(a.Value)
		return !long
	})
	if !long {
		return r
	}
	out := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		if s, cut := capped(a.Value); cut {
			a.Value = slog.StringValue(s)
		}
		out.AddAttrs(a)
		return true
	})
	return out
}

// capped returns v's text cut to maxLogValue bytes (on a rune boundary) with
// its full length, and whether it had to be cut.
func capped(v slog.Value) (string, bool) {
	var s string
	switch v.Kind() {
	case slog.KindString:
		s = v.String()
	case slog.KindAny:
		err, ok := v.Any().(error)
		if !ok || err == nil {
			return "", false
		}
		s = err.Error()
	default:
		return "", false
	}
	if len(s) <= maxLogValue {
		return "", false
	}
	return core.TruncateUTF8(s, maxLogValue) + "…(" + strconv.Itoa(len(s)) + " bytes)", true
}

// txFailureMessages are sipgo's transaction-layer lines for a message it
// could parse but not place in a transaction. Their error quotes the peer's
// start line (a reason phrase or Request-URI of any length, messageShortString
// in sipgo), and an allowed or spoofed source can draw one per datagram.
var txFailureMessages = map[string]struct{}{
	"Client tx failed to handle response": {},
	"Server tx failed to handle request":  {},
}

// txFailure reports whether r is a transaction-failure line (txFailureMessages).
func txFailure(r slog.Record) bool {
	_, ok := txFailureMessages[r.Message]
	return ok && r.Level >= slog.LevelWarn
}

// reduceTx rebuilds a transaction-failure record: Warn, its error reduced to a
// fixed class (txErrorClass), its request start line to the method, its
// other attributes kept (they are capped later).
func reduceTx(r slog.Record) slog.Record {
	out := slog.NewRecord(r.Time, slog.LevelWarn, r.Message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "error":
			a = slog.String("error", txErrorClass(a.Value))
		case "req":
			// The start line: only its method, never the Request-URI.
			m, _, _ := strings.Cut(a.Value.String(), " ")
			a = slog.String("method", m[:min(len(m), 32)])
		}
		out.AddAttrs(a)
		return true
	})
	return out
}

// txErrorClass maps a sipgo transaction-layer error to a fixed word. It
// matches sipgo's own wording; the error text itself is never logged.
func txErrorClass(v slog.Value) string {
	err, ok := v.Any().(error)
	if !ok || err == nil {
		return "other"
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return "network"
	}
	switch msg := err.Error(); {
	case strings.Contains(msg, "'branch' not found"):
		return "no_branch"
	case strings.Contains(msg, "'Via' header not found"):
		return "no_via"
	case strings.Contains(msg, "'CSeq' header not found"):
		return "no_cseq"
	default:
		return "other"
	}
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

// rawMessageKey is the attribute under which sipgo logs a whole message it
// could not parse ("failed to parse", UDP, TCP and WS transports). Matching
// the key rather than the text also covers a future sipgo line that logs a
// message the same way.
const rawMessageKey = "data"

// reasonKeyMessages are sipgo lines whose "reason" attribute is a parse error
// of a request, which can quote header text.
var reasonKeyMessages = map[string]struct{}{
	"Failed to send stateless 400 for malformed request": {},
}

// rawRecord reports whether r carries a raw SIP message (rawMessageKey, a parse
// failure) or is a line whose "reason" is a parse error (reasonKeyMessages). Such
// records are rebuilt by reduceRaw before they are logged.
func rawRecord(r slog.Record) (hasRaw, reasonLine bool) {
	_, reasonLine = reasonKeyMessages[r.Message]
	r.Attrs(func(a slog.Attr) bool {
		hasRaw = a.Key == rawMessageKey
		return !hasRaw
	})
	return hasRaw, reasonLine
}

// reduceRaw rebuilds a record that carries a raw SIP message or a parse error
// (rawRecord) so that no part of the message survives: the message becomes
// "bytes" (its length) and "kind" (request, response or other), and
// "error"/"reason" become a fixed class (parseErrorClass), because sipgo's
// parse errors quote header values. The raw text can hold numbers, display
// names, P-Asserted-Identity, SDP addresses and DTMF bodies, and an
// unparseable message is attacker-shaped input. hasRaw reports that r carries
// a message (a parse failure): it is logged at Warn with nothing else.
func reduceRaw(r slog.Record, hasRaw bool) slog.Record {
	out := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	if hasRaw {
		out.Level = slog.LevelWarn
	}
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case rawMessageKey:
			msg := a.Value.String()
			out.AddAttrs(slog.Int("bytes", len(msg)), slog.String("kind", messageKind(msg)))
		case "error", "reason":
			out.AddAttrs(slog.String(a.Key, parseErrorClass(a.Value)))
		case "req":
			// The start line of a request that did parse: kept, it is what
			// every other SIP log line carries (ADR 0036 item 3).
			out.AddAttrs(a)
		default:
			if hasRaw {
				return true // nothing else from a raw-message line
			}
			out.AddAttrs(a)
		}
		return true
	})
	return out
}

// messageKind sorts a raw message by its first bytes without copying any of them.
func messageKind(raw string) string {
	switch {
	case strings.HasPrefix(raw, "SIP/2.0 "):
		return "response"
	case strings.Contains(firstLine(raw), " SIP/2.0"):
		return "request"
	default:
		return "other"
	}
}

func firstLine(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		return s[:i]
	}
	return s
}

// parseErrorClass maps a sipgo parse error to a fixed word. The error text is
// never used: sipgo quotes the offending header in it.
func parseErrorClass(v slog.Value) string {
	err, ok := v.Any().(error)
	if !ok {
		return "malformed"
	}
	switch {
	case errors.Is(err, siplib.ErrMessageTooLarge):
		return "too_large"
	case errors.Is(err, siplib.ErrTooManyHeaderParams):
		return "too_many_params"
	case errors.Is(err, siplib.ErrParseEOF), errors.Is(err, siplib.ErrParseLineNoCRLF),
		errors.Is(err, siplib.ErrParseReadBodyIncomplete), errors.Is(err, io.ErrUnexpectedEOF),
		errors.Is(err, io.EOF):
		return "incomplete"
	default:
		var ne net.Error
		if errors.As(err, &ne) {
			return "network"
		}
		return "malformed"
	}
}

// Parse-failure lines are limited across the process (every Stack and
// sipgo's package-level logger share it): at most parseLogBurst at once and
// parseLogPerSecond after that. A spoofed source can send unparseable
// datagrams at line rate (responses take no token, ADR 0040), so without a
// limit real log lines would be rotated away. The first line logged after a
// gap carries "suppressed", the number of lines dropped since the last one.
const (
	parseLogBurst     = 10
	parseLogPerSecond = 2
)

var parseFailures = core.LogLimiter{Burst: parseLogBurst, PerSecond: parseLogPerSecond}

// txFailures limits transaction-failure lines (reduceTx) like parse
// failures, with a limiter of its own so one kind of flood does not hide the
// other.
var txFailures = core.LogLimiter{Burst: parseLogBurst, PerSecond: parseLogPerSecond}

// parseFailureHook is told about every parse failure (OnParseFailure).
var parseFailureHook atomic.Pointer[func()]

// OnParseFailure sets the function told about every SIP message sipgo could
// not parse, logged or not (sip_parse_errors_total). Process-wide, like
// SetLibraryLogger; nil removes it.
func OnParseFailure(f func()) {
	if f == nil {
		parseFailureHook.Store(nil)
		return
	}
	parseFailureHook.Store(&f)
}
