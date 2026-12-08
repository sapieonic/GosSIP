package fakeconsumer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	apifiles "github.com/sapieonic/gossip/api"
	"github.com/sapieonic/gossip/internal/signing"
)

func fixture(t testing.TB, name string) []byte {
	t.Helper()
	b, err := fs.ReadFile(apifiles.Files, "fixtures/"+name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type indexEntry struct {
	Fixture   string `json:"fixture"`
	Kind      string `json:"kind"`
	Direction string `json:"direction"`
}

func fixturesOfKind(t testing.TB, kind string) []indexEntry {
	t.Helper()
	var idx struct {
		Fixtures []indexEntry `json:"fixtures"`
	}
	if err := json.Unmarshal(fixture(t, "index.json"), &idx); err != nil {
		t.Fatal(err)
	}
	var out []indexEntry
	for _, e := range idx.Fixtures {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	if len(out) == 0 {
		t.Fatalf("no %s fixtures in index.json", kind)
	}
	return out
}

// edge plays the edge's side in self-tests: it signs requests like api/signing.md says.
type edge struct {
	consumer string
	secrets  []string
	client   *http.Client
}

func newEdge(c *Consumer) *edge {
	return &edge{consumer: c.ID(), secrets: c.Secrets(), client: &http.Client{Timeout: 5 * time.Second}}
}

type postOpt func(*http.Request)

func unsigned() postOpt {
	return func(r *http.Request) {
		for _, h := range []string{signing.HeaderConsumer, signing.HeaderTimestamp, signing.HeaderNonce, signing.HeaderSignature} {
			r.Header.Del(h)
		}
	}
}

func withHeader(k, v string) postOpt { return func(r *http.Request) { r.Header.Set(k, v) } }

// post sends a signed callback body to url and returns the status and response body.
func (e *edge) post(ctx context.Context, t testing.TB, url string, body []byte, opts ...postOpt) (int, []byte, error) {
	t.Helper()
	var env envelope
	_ = json.Unmarshal(body, &env)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Gossip-Event", env.Event)
	req.Header.Set("X-Gossip-Event-Id", env.EventID)
	req.Header.Set("X-Gossip-Delivery-Attempt", "1")
	signing.SetHeaders(req.Header, e.secrets, http.MethodPost, url, e.consumer, time.Now(), body)
	for _, o := range opts {
		o(req)
	}
	res, err := e.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	return res.StatusCode, b, err
}

func (e *edge) mustPost(t testing.TB, url string, body []byte, opts ...postOpt) (int, []byte) {
	t.Helper()
	code, b, err := e.post(context.Background(), t, url, body, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return code, b
}

// dial opens the media socket like the edge does: signed GET upgrade with the sub-protocol.
func (e *edge) dial(ctx context.Context, url, callID string, sign bool) (*websocket.Conn, *http.Response, error) {
	h := http.Header{}
	if sign {
		signing.SetHeaders(h, e.secrets, http.MethodGet, url, e.consumer, time.Now(), nil)
	}
	if callID != "" {
		h.Set("X-Gossip-Call-Id", callID)
	}
	return websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: h, Subprotocols: []string{Subprotocol}})
}

// callback builds a minimal valid callback body.
func callback(consumer, callID, event, eventID string, seq int) []byte {
	var extra string
	switch event {
	case "ringing":
		extra = `,"to":"+919812345678","from":"+918045671234","trunk_id":"t1","sip_call_id":"x@y","sip_status":180`
	case "inbound-offer":
		extra = `,"did":"+918047112233","to":"+918047112233","from":"+919900112233","trunk_id":"t1","sip_call_id":"x@y","offer_deadline_at":"2026-12-08T10:15:04.000Z"`
	}
	dir := "outbound"
	if event == "inbound-offer" {
		dir = "inbound"
	}
	return fmt.Appendf(nil, `{"event":%q,"event_id":%q,"sequence":%d,"call_id":%q,"consumer":%q,"direction":%q,"occurred_at":"2026-12-08T10:15:01.420Z","client_ref":null%s}`,
		event, eventID, seq, callID, consumer, dir, extra)
}

const (
	callA = "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"
	callB = "call_01KBZ3W9ZZ8Y7X6W5V4T3S2R1Q"
)

func evtID(n int) string { return fmt.Sprintf("evt_01KBZ3VD4R8S0T2V4W6X8Y0Z%02d", n) }

// fakeTB records Errorf calls and runs cleanups on demand, to test the auto-fail check.
type fakeTB struct {
	testing.TB
	mu       sync.Mutex
	errs     []string
	cleanups []func()
}

func (f *fakeTB) Errorf(format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs = append(f.errs, fmt.Sprintf(format, args...))
}

func (f *fakeTB) Cleanup(fn func()) { f.cleanups = append(f.cleanups, fn) }

func (f *fakeTB) runCleanups() {
	for i := len(f.cleanups) - 1; i >= 0; i-- {
		f.cleanups[i]()
	}
}

func ctxT(t testing.TB) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}
