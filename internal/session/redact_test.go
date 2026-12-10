package session

import (
	"bytes"
	"errors"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/ws"
)

// syncBuffer is a log sink safe for the call goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func captureLogs(buf *syncBuffer) func(*Config, *Deps) {
	return func(_ *Config, d *Deps) {
		d.Logger = slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
}

// A failed socket dial is logged without the stream URL's token, even when the dialer's
// error carries the full URL.
func TestSocketDialErrorLoggedRedacted(t *testing.T) {
	var logs syncBuffer
	r := newRig(t, captureLogs(&logs))
	const secretURL = "wss://agency.internal/stream?token=SECRET123"
	r.socks.err = errors.Join(ws.ErrUnavailable, &url.Error{Op: "Get", URL: secretURL, Err: errors.New("connection refused")})
	req := baseReq()
	req.StreamURL = secretURL
	_, d := r.connect(req)
	d.push(answered(0, false))
	wantBye(r, d)
	d.push(dialog.ByeCompleted{Code: 200})
	out := logs.String()
	if !strings.Contains(out, "media socket unavailable") {
		t.Fatalf("no socket failure logged:\n%s", out)
	}
	if strings.Contains(out, "SECRET123") {
		t.Fatalf("logs carry the stream URL token:\n%s", out)
	}
}

// A failed offer is logged without the offer URL's token.
func TestOfferErrorLoggedRedacted(t *testing.T) {
	var logs syncBuffer
	r := newInRig(t, captureLogs(&logs))
	d, oc := r.arrive(testDID(""))
	oc.reply <- offerResult{err: &callbacks.OfferError{Kind: callbacks.OfferTransport,
		Err: &url.Error{Op: "Post", URL: "https://agency.internal/offer?token=SECRET123", Err: errors.New("refused")}}}
	r.waitEnded(oc.ev.CallID)
	if !slices.Equal(d.rejected(), []int{480}) {
		t.Fatalf("rejects %v", d.rejected())
	}
	out := logs.String()
	if !strings.Contains(out, "no valid answer") || strings.Contains(out, "SECRET123") {
		t.Fatalf("logs:\n%s", out)
	}
}

// Every callback_urls entry of an offer answer must be inside the consumer's allowed
// prefixes (ADR 0022); otherwise the answer is invalid and none of its URLs is applied.
func TestOfferAnswerCallbackURLsAllowlist(t *testing.T) {
	for name, urls := range map[string]callbacks.CallbackURLs{
		"default":        {Default: "https://evil.example/cb"},
		"ringing":        {Ringing: "https://evil.example/cb"},
		"answer":         {Answer: "https://evil.example/cb"},
		"hangup":         {Hangup: "https://evil.example/cb"},
		"recording":      {Default: "https://agency.internal/cb", Recording: "https://evil.example/cb"},
		"inbound-status": {InboundStatus: "https://evil.example/cb"},
		"websocket kind": {Default: "wss://agency.internal/cb"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInRig(t)
			d, oc := r.arrive(testDID(""))
			ans := streamAnswer()
			ans.CallbackURLs = urls
			oc.reply <- offerResult{ans: ans, stats: okStats()}
			r.waitEnded(oc.ev.CallID)
			if !slices.Equal(d.rejected(), []int{480}) {
				t.Fatalf("rejects %v", d.rejected())
			}
			if got := r.cbs.begun[oc.ev.CallID].URLs; got != (callbacks.CallbackURLs{}) {
				t.Fatalf("callback URLs applied: %+v", got)
			}
			st := r.oneStatus(oc.ev.CallID)
			if st.Reason != core.ReasonOfferTimeout || st.Offer.Action != nil {
				t.Fatalf("status %+v", st)
			}
			r.checkReleased()
		})
	}
}
