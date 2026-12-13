package sip

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/telemetry/otlptest"
)

// lockedBuffer is a bytes.Buffer safe for the stack's goroutines.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *lockedBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *lockedBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

const malformedCaller = "+447700900123"

// malformedInvite is an INVITE sipgo cannot parse (the CSeq number is not a number),
// full of personal data: numbers, a display name, P-Asserted-Identity, addresses.
func malformedInvite(transport string) string {
	return "INVITE sip:+919876543210@203.0.113.10 SIP/2.0\r\n" +
		"Via: SIP/2.0/" + transport + " 127.0.0.1:5070;branch=z9hG4bK-malformed\r\n" +
		"From: \"Jane Caller\" <sip:" + malformedCaller + "@198.51.100.7>;tag=a\r\n" +
		"To: <sip:+919876543210@203.0.113.10>\r\n" +
		"P-Asserted-Identity: \"Jane Caller\" <tel:" + malformedCaller + ">\r\n" +
		"Call-ID: malformed@198.51.100.7\r\n" +
		"CSeq: notanumber INVITE\r\n" +
		"Content-Length: 0\r\n\r\n"
}

// malformedLeaks are the values of malformedInvite that must never reach a log line.
var malformedLeaks = []string{malformedCaller, "Jane Caller", "198.51.100.7", "+919876543210", "notanumber"}

// freshParseFailureLog empties the process-wide parse-failure limiter for one test,
// so another test's flood does not hide the line this one waits for.
func freshParseFailureLog(t *testing.T) {
	t.Helper()
	reset := func() {
		parseFailures.Reset()
		txFailures.Reset()
	}
	reset()
	t.Cleanup(reset)
}

func waitForLog(t *testing.T, out *lockedBuffer, what string) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if s := out.String(); strings.Contains(s, what) {
			return s
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no %q log line:\n%s", what, out.String())
	return ""
}

func assertNoLeak(t *testing.T, got string) {
	t.Helper()
	for _, leak := range malformedLeaks {
		if strings.Contains(got, leak) {
			t.Errorf("log holds %q from a malformed message:\n%s", leak, got)
		}
	}
}

// A message sipgo cannot parse is logged without its content (ADR 0040): only its size
// and a fixed class of parse error, over UDP.
func TestMalformedUDPMessageNotLoggedRaw(t *testing.T) {
	freshParseFailureLog(t)
	var out lockedBuffer
	logger := slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ts := newTestStack(t, func(c *Config) { c.Logger = logger })
	peer := newUDPPeer(t, loopback)
	peer.send(ts.LocalAddr(UDP), malformedInvite("UDP"))
	got := waitForLog(t, &out, "failed to parse")
	assertNoLeak(t, got)
	if !strings.Contains(got, `"bytes":`) {
		t.Errorf("parse failure line has no size:\n%s", got)
	}
}

// The same over TCP. The stack builds its own sipgo TCP transport, which logs to sipgo's
// package-level logger: production routes that through NewLogHandler too
// (SetLibraryLogger in cmd/gossip), so the test does the same.
func TestMalformedTCPMessageNotLoggedRaw(t *testing.T) {
	freshParseFailureLog(t)
	var out lockedBuffer
	logger := slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelInfo}))
	SetLibraryLogger(logger)
	t.Cleanup(func() { SetLibraryLogger(testLogger(t)) })
	ts := newTestStack(t, func(c *Config) { c.Logger = logger })
	c := dialTCP(t, loopback, ts.LocalAddr(TCP))
	writeString(t, c, malformedInvite("TCP"))
	got := waitForLog(t, &out, "failed to parse")
	assertNoLeak(t, got)
}

// The OTLP leg of the production logger gets the reduced line too.
func TestMalformedMessageNotInOTLP(t *testing.T) {
	freshParseFailureLog(t)
	r := otlptest.NewReceiver(t)
	ot, err := telemetry.NewOTel(t.Context(), telemetry.OTelOptions{
		Enabled: true, Endpoint: r.URL(), Logs: true, HTTPClient: r.HTTPClient(),
		LogInterval: 50 * time.Millisecond, Resource: telemetry.ResourceOptions{ServiceName: "gossip"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ot.Shutdown(context.Background()) })
	logger := telemetry.NewLogger(telemetry.LogOptions{Stdout: io.Discard, Level: slog.LevelInfo, OTel: ot})
	ts := newTestStack(t, func(c *Config) { c.Logger = logger })
	peer := newUDPPeer(t, loopback)
	peer.send(ts.LocalAddr(UDP), malformedInvite("UDP"))
	r.WaitFor(t, 5*time.Second, func() bool {
		for _, b := range r.Raw() {
			if bytes.Contains(b, []byte("failed to parse")) {
				return true
			}
		}
		return false
	})
	for _, b := range r.Raw() {
		for _, leak := range malformedLeaks {
			if bytes.Contains(b, []byte(leak)) {
				t.Errorf("OTLP log export holds %q from a malformed message", leak)
			}
		}
	}
}

// Any sipgo record that carries a raw message under the "data" key loses it, whatever
// its text, and its error is reduced to a fixed class.
func TestLogHandlerDropsRawMessageByKey(t *testing.T) {
	freshParseFailureLog(t)
	var buf bytes.Buffer
	l := slog.New(NewLogHandler(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	l.Error("some future sipgo line", "data", malformedInvite("UDP"),
		"error", io.ErrUnexpectedEOF)
	l.Error("failed to parse", "data", malformedInvite("UDP"),
		"error", errorString("CSeq field should have precisely one whitespace section: 'notanumber INVITE'"))
	l.Error("Failed to send stateless 400 for malformed request",
		"error", io.ErrClosedPipe, "reason", "bad header: 'Jane Caller'", "req", "INVITE sip:x@y SIP/2.0")
	got := buf.String()
	assertNoLeak(t, got)
	if strings.Contains(got, "INVITE INVITE") || !strings.Contains(got, "bytes=") {
		t.Errorf("raw message not replaced by its size:\n%s", got)
	}
}

// A flood of unparseable messages is logged at a bounded rate; the rest are counted as
// suppressed on the next line.
func TestLogHandlerParseFailuresRateLimited(t *testing.T) {
	freshParseFailureLog(t)
	var buf bytes.Buffer
	l := slog.New(NewLogHandler(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	for range 500 {
		l.Error("failed to parse", "data", "SIP/2.0 200 OK\r\nx", "error", io.ErrUnexpectedEOF)
	}
	if n := strings.Count(buf.String(), "failed to parse"); n > 20 {
		t.Errorf("%d parse failure lines for 500 messages logged at once", n)
	}
}

// The limiter refills at its rate, puts the number of lines it dropped on the next one,
// and tells OnParseFailure about every failure, logged or not.
func TestParseFailureLogRefillsAndCounts(t *testing.T) {
	freshParseFailureLog(t)
	n := 0
	OnParseFailure(func() { n++ })
	t.Cleanup(func() { OnParseFailure(nil) })
	var buf bytes.Buffer
	h := NewLogHandler(slog.NewJSONHandler(&buf, nil))
	// The limiter runs on the records' own times, so the test needs no clock.
	failure := func(at time.Time) {
		r := slog.NewRecord(at, slog.LevelError, "failed to parse", 0)
		r.AddAttrs(slog.String("data", "SIP/2.0 200 OK\r\nx"), slog.Any("error", io.ErrUnexpectedEOF))
		if err := h.Handle(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	t0 := time.Unix(1_700_000_000, 0)
	for range 100 {
		failure(t0)
	}
	if logged := strings.Count(buf.String(), "\n"); logged != parseLogBurst || n != 100 {
		t.Fatalf("burst: logged %d of 100 (want %d), hook told %d", logged, parseLogBurst, n)
	}
	buf.Reset()
	failure(t0.Add(time.Second))
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("no line a second later: %q", buf.String())
	}
	if s, _ := line["suppressed"].(float64); s != 100-parseLogBurst {
		t.Errorf("suppressed = %v, want %d", line["suppressed"], 100-parseLogBurst)
	}
}

type errorString string

func (e errorString) Error() string { return string(e) }
