package telemetry

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Export-health bookkeeping (ADR 0032 §6–7, docs/telemetry-design.md §4).

var (
	dropReasons    = []string{DropQueueFull, DropExportFailed, DropShutdown}
	failureReasons = []string{FailureTimeout, FailureRejected, FailureUnavailable, FailureOther}
)

// warnEvery is the shortest interval between two warnings ("telemetry export failing"
// or "telemetry dropping") of one signal.
const warnEvery = time.Minute

// signalState holds one signal's cumulative counters and its warning state.
type signalState struct {
	signal   string
	exported atomic.Uint64
	dropped  [3]atomic.Uint64 // by dropReasons index
	failures [4]atomic.Uint64 // by failureReasons index
	queued   func() int       // nil: no queue (metrics)
	o        *OTel            // nil: drops raise no warning (tests)

	failing atomic.Bool
	mu      sync.Mutex
	// Since the last warning.
	lastWarn                    time.Time
	lastWarnNano                atomic.Int64 // lastWarn, read without mu on the drop path
	failuresAtWarn, dropsAtWarn uint64
}

// drop counts n items lost for reason and warns "telemetry dropping" (rate limited with
// the export-failure line). An export_failed drop is followed by exportFailed, whose line
// reports it.
func (s *signalState) drop(reason string, n int) {
	if n <= 0 {
		return
	}
	s.dropped[slices.Index(dropReasons, reason)].Add(uint64(n))
	if s.o != nil && reason != DropExportFailed {
		s.o.dropped(s, reason)
	}
}

// claimWarn reports whether a warning of s may be logged at now and, if so, records it
// and returns the failures and drops since the previous one. Callers hold s.mu.
func (s *signalState) claimWarn(now time.Time) (failures, drops uint64, ok bool) {
	if !s.lastWarn.IsZero() && now.Sub(s.lastWarn) < warnEvery {
		return 0, 0, false
	}
	f, d := s.totalFailures(), s.totalDropped()
	failures, drops = f-s.failuresAtWarn, d-s.dropsAtWarn
	s.lastWarn, s.failuresAtWarn, s.dropsAtWarn = now, f, d
	s.lastWarnNano.Store(now.UnixNano())
	return failures, drops, true
}

func (s *signalState) totalDropped() uint64 {
	var t uint64
	for i := range s.dropped {
		t += s.dropped[i].Load()
	}
	return t
}

func (s *signalState) totalFailures() uint64 {
	var t uint64
	for i := range s.failures {
		t += s.failures[i].Load()
	}
	return t
}

func (s *signalState) stats() SignalStats {
	st := SignalStats{
		Signal:   s.signal,
		Exported: s.exported.Load(),
		Dropped:  make(map[string]uint64, len(dropReasons)),
		Failures: make(map[string]uint64, len(failureReasons)),
		Queued:   -1,
	}
	for i, r := range dropReasons {
		st.Dropped[r] = s.dropped[i].Load()
	}
	for i, r := range failureReasons {
		st.Failures[r] = s.failures[i].Load()
	}
	if s.queued != nil {
		st.Queued = s.queued()
	}
	return st
}

// exportSucceeded counts n items exported and logs "telemetry export recovered" after a
// failure.
func (o *OTel) exportSucceeded(s *signalState, n int) {
	s.exported.Add(uint64(max(n, 0)))
	if !s.failing.Load() {
		return
	}
	s.mu.Lock()
	recovered := s.failing.CompareAndSwap(true, false)
	s.mu.Unlock()
	if recovered {
		o.warnf(slog.LevelInfo, "telemetry export recovered", "component", s.signal)
	}
}

// exportFailed counts one failed export request and logs "telemetry export failing" at
// most once per warnEvery for the signal, with the failures and drops since the last
// line. Items lost with the request must be counted (drop) before.
func (o *OTel) exportFailed(s *signalState, err error) {
	reason := classifyExportError(err)
	s.failures[slices.Index(failureReasons, reason)].Add(1)
	s.mu.Lock()
	s.failing.Store(true)
	sinceF, sinceD, ok := s.claimWarn(o.clock())
	s.mu.Unlock()
	if !ok {
		return
	}
	o.warnf(slog.LevelWarn, "telemetry export failing",
		"component", s.signal, "reason", reason, "failures", sinceF, "dropped", sinceD,
		"error", o.redact(errText(err)))
}

// dropped logs "telemetry dropping" for a drop of s at most once per warnEvery (shared
// with "telemetry export failing"), with the drops since the last warning. The check
// before the lock is lock free, so a full queue costs the caller no contention; the
// warning is claimed before it is logged, so a drop caused by the line itself (the log
// queue full or closed) does not log again.
func (o *OTel) dropped(s *signalState, reason string) {
	now := o.clock()
	if last := s.lastWarnNano.Load(); last != 0 && now.UnixNano()-last < int64(warnEvery) {
		return
	}
	s.mu.Lock()
	_, sinceD, ok := s.claimWarn(now)
	s.mu.Unlock()
	if !ok {
		return
	}
	o.warnf(slog.LevelWarn, "telemetry dropping", "component", s.signal, "reason", reason, "dropped", sinceD)
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (o *OTel) clock() time.Time {
	if o.now != nil {
		return o.now()
	}
	return time.Now()
}

// warnf writes an export-health line to the warn logger and, when set, to stderr as
// well (ADR 0033 §6: with stdout off the OTLP log path may be the one failing).
func (o *OTel) warnf(level slog.Level, msg string, args ...any) {
	o.warnMu.Lock()
	l, errLog := o.warn, o.stderrLog
	o.warnMu.Unlock()
	if l != nil {
		l.Log(context.Background(), level, msg, args...)
	}
	if errLog != nil {
		errLog.Log(context.Background(), level, msg, args...)
	}
}

// SetWarnLogger sets where export-health warnings go (ADR 0032 §7, ADR 0033 §6): l for
// the logger, and stderr too when it is not nil (cmd/gossip passes it when
// GOSSIP_LOG_STDOUT=false).
func (o *OTel) SetWarnLogger(l *slog.Logger, stderr io.Writer) {
	if o == nil {
		return
	}
	var errLog *slog.Logger
	if stderr != nil {
		errLog = slog.New(slog.NewJSONHandler(stderr, nil))
	}
	o.warnMu.Lock()
	o.warn, o.stderrLog = l, errLog
	o.warnMu.Unlock()
}

// headerSecrets returns the strings to scrub from error texts: every header value, and
// each word of it from 6 characters on (the credential of "Basic <credential>"); for a
// Basic credential also its decoded "id:token", the id and the token (from 4 characters
// on); longest first.
func headerSecrets(h map[string]string) []string {
	var out []string
	for _, v := range h {
		if v == "" {
			continue
		}
		out = append(out, v, url.QueryEscape(v), url.PathEscape(v))
		fields := strings.Fields(v)
		for _, f := range fields {
			if len(f) >= 6 {
				out = append(out, f)
			}
		}
		if len(fields) == 2 && strings.EqualFold(fields[0], "Basic") {
			out = append(out, basicParts(fields[1])...)
		}
	}
	slices.SortFunc(out, func(a, b string) int { return len(b) - len(a) })
	return slices.Compact(out)
}

// minBasicPart is the shortest id or token of a Basic credential that is scrubbed on its
// own; shorter ones would turn common words and numbers into [REDACTED].
const minBasicPart = 4

// basicParts decodes a Basic credential and returns "id:token", the id and the token
// (each when long enough), or nothing when it is not base64.
func basicParts(cred string) []string {
	var dec []byte
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(cred); err == nil {
			dec = b
			break
		}
	}
	if len(dec) == 0 || !utf8.Valid(dec) {
		return nil
	}
	pair := string(dec)
	out := []string{pair, url.QueryEscape(pair)}
	if id, token, ok := strings.Cut(pair, ":"); ok {
		for _, p := range []string{id, token} {
			if len(p) >= minBasicPart {
				out = append(out, p, url.QueryEscape(p))
			}
		}
	}
	return out
}

// scrub removes header values from s.
func (o *OTel) scrub(s string) string {
	for _, secret := range o.secrets {
		s = strings.ReplaceAll(s, secret, "[REDACTED]")
	}
	return s
}

// maxBodyExcerpt bounds the collector's answer quoted in an export-failure line.
const maxBodyExcerpt = 200

// urlInText finds absolute URLs in an error text (up to a space, a quote or a bracket).
var urlInText = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"'()<>]+`)

// redact makes an export error fit for a log line: header values scrubbed (first, so
// that a cut cannot leave part of one), every URL reduced to its scheme and host (the
// path may carry a tenant or a token), and the collector's answer cut to
// maxBodyExcerpt bytes.
func (o *OTel) redact(s string) string {
	s = o.scrub(s)
	s = urlInText.ReplaceAllStringFunc(s, func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return "[URL]"
		}
		return u.Scheme + "://" + u.Host
	})
	if i := strings.Index(s, "body: "); i >= 0 {
		start := i + len("body: ")
		if len(s)-start > maxBodyExcerpt {
			end := start + maxBodyExcerpt
			for end > start && !utf8.RuneStart(s[end]) {
				end--
			}
			s = s[:end] + "…"
		}
	}
	return s
}

// statusInError finds the HTTP status in the error of a non-retryable OTLP/HTTP response
// ("failed to send [logs|metrics] to <url>: 403 Forbidden (body: …)").
var statusInError = regexp.MustCompile(`failed to send (?:\w+ )?to \S+: (\d{3})`)

// classifyExportError maps a failed export to a Failure* reason: a 4xx other than 429 is
// rejected; 429, 5xx and connection failures are unavailable; a request that did not
// complete in time is a timeout. The exporters' errors carry no status code type, so
// their texts are read; tests pin them against the real exporters.
func classifyExportError(err error) string {
	if err == nil {
		return FailureOther
	}
	text := err.Error()
	if m := statusInError.FindStringSubmatch(text); m != nil {
		code, _ := strconv.Atoi(m[1])
		if code >= 400 && code < 500 && code != 429 {
			return FailureRejected
		}
		return FailureUnavailable
	}
	// The retryable statuses (429, 502, 503, 504) leave "retry-able request failure:
	// body: …" after the exporter's retries, even when the retries ran out of time.
	if strings.Contains(text, "retry-able request failure: body:") {
		return FailureUnavailable
	}
	// The last attempt's transport error.
	if ue, ok := errors.AsType[*url.Error](err); ok {
		// A context ended with a cause ("reader collect and export timeout") is not a
		// net.Error timeout.
		if ue.Timeout() || errors.Is(ue.Err, context.DeadlineExceeded) || strings.Contains(ue.Err.Error(), "timeout") {
			return FailureTimeout
		}
		return FailureUnavailable
	}
	if errors.Is(err, context.DeadlineExceeded) || strings.Contains(text, "deadline exceeded") ||
		strings.Contains(text, "export timeout") {
		return FailureTimeout
	}
	if _, ok := errors.AsType[net.Error](err); ok || strings.Contains(text, "retry-able request failure") {
		return FailureUnavailable
	}
	return FailureOther
}

// countedError marks an export error already counted by GosSIP's own wrappers, so the
// global error handler (which the periodic metric reader also reports to) does not count
// it twice.
type countedError struct{ err error }

func (e countedError) Error() string { return e.err.Error() }
func (e countedError) Unwrap() error { return e.err }

// handleError receives errors from the OTel global error handler: an error not already
// counted is counted as a failure of the signal it names (traces when it names none) and
// warned about like the others.
func (o *OTel) handleError(err error) {
	if o == nil || err == nil {
		return
	}
	if _, ok := errors.AsType[countedError](err); ok || readerDone(err) {
		return
	}
	text := strings.ToLower(err.Error())
	sig := SignalTraces
	switch {
	case strings.Contains(text, "metric"):
		sig = SignalMetrics
	case strings.Contains(text, "log"):
		sig = SignalLogs
	}
	for _, name := range []string{sig, SignalTraces, SignalMetrics, SignalLogs} {
		if s := o.signals[name]; s != nil {
			o.exportFailed(s, err)
			return
		}
	}
}
