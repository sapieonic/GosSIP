package media

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/sapieonic/gossip/internal/testportal/model"
)

// fakeClock is a settable clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// manualTicker delivers a tick only when the test sends one.
type manualTicker struct{ c chan time.Time }

func (t *manualTicker) C() <-chan time.Time { return t.c }
func (t *manualTicker) Stop()               {}

// rig is a Manager behind an httptest server, with an edge-side client per socket.
type rig struct {
	t      *testing.T
	m      *Manager
	store  *model.FakeStore
	clips  *Library
	clock  *fakeClock
	ticks  chan time.Time
	srv    *httptest.Server
	served chan struct{}
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, store: model.NewFakeStore(), clock: newFakeClock(), ticks: make(chan time.Time), served: make(chan struct{}, 16)}
	r.clips = NewClips(r.clock.Now)
	r.m = NewSessions(Options{
		MediaURLPrefix: "wss://portal.test/gossip/media/",
		Store:          r.store,
		Clips:          r.clips,
		Clock:          r.clock.Now,
		NewTicker:      func(time.Duration) Ticker { return &manualTicker{c: r.ticks} },
		Linger:         time.Hour,
	})
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if callID, ok := strings.CutPrefix(req.URL.Path, "/browser/"); ok {
			conn, err := websocket.Accept(w, req, nil)
			if err != nil {
				return
			}
			h, err := ReadHello(req.Context(), conn)
			if err != nil || h.CSRF != "ok" {
				_ = conn.Close(websocket.StatusPolicyViolation, "bad hello")
				return
			}
			ServeBrowser(req.Context(), conn, r.m, callID, h.Talk)
			return
		}
		sid := strings.TrimPrefix(req.URL.Path, "/gossip/media/")
		conn, err := websocket.Accept(w, req, &websocket.AcceptOptions{Subprotocols: []string{Subprotocol}})
		if err != nil {
			return
		}
		conn.SetReadLimit(64 << 10)
		r.m.Serve(req.Context(), sid, conn)
		r.served <- struct{}{}
	}))
	t.Cleanup(func() {
		r.m.Close()
		r.srv.Close()
	})
	return r
}

func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// edge is the edge's side of one media socket.
type edge struct {
	t    *testing.T
	conn *websocket.Conn
	seq  int64
	ts   int64
}

func (r *rig) dial(sid string) *edge {
	r.t.Helper()
	url := "ws" + strings.TrimPrefix(r.srv.URL, "http") + "/gossip/media/" + sid
	conn, resp, err := websocket.Dial(ctxT(r.t), url, &websocket.DialOptions{Subprotocols: []string{Subprotocol}})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = conn.CloseNow() })
	return &edge{t: r.t, conn: conn}
}

const callA = "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"

func (e *edge) send(v map[string]any) {
	e.t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.conn.Write(ctxT(e.t), websocket.MessageText, b); err != nil {
		e.t.Fatal(err)
	}
}

func (e *edge) start(callID string, resumedFrom string) {
	e.t.Helper()
	e.seq = 1
	f := map[string]any{
		"event": "start", "sequence": 1, "timestamp": e.ts, "stream_id": "str_01KBZ3VVYVHHHHHHHHHHHHHHH" + fmt.Sprint(len(resumedFrom)%10),
		"call_id": callID, "consumer": "testportal", "direction": "outbound", "from": "+918045671234",
		"to": "+919812345678", "did": nil, "trunk_id": "sim", "client_ref": "tp", "codec": "pcma",
		"media_format":  map[string]any{"encoding": "audio/x-alaw", "sample_rate": 8000, "channels": 1, "frame_ms": 20},
		"stream_params": map[string]any{}, "record": false,
	}
	if resumedFrom != "" {
		f["resumed"] = true
		f["previous_stream_id"] = resumedFrom
	}
	e.send(f)
}

func (e *edge) media(audio []byte) {
	e.t.Helper()
	e.seq++
	e.send(map[string]any{"event": "media", "sequence": e.seq, "timestamp": e.ts, "payload": base64.StdEncoding.EncodeToString(audio)})
	e.ts += 20
}

func (e *edge) frame(event string, extra map[string]any) {
	e.t.Helper()
	e.seq++
	f := map[string]any{"event": event, "sequence": e.seq, "timestamp": e.ts}
	for k, v := range extra {
		f[k] = v
	}
	e.send(f)
}

// outFrameT is a consumer → edge frame as the edge reads it.
type outFrameT struct {
	Event   string `json:"event"`
	Payload string `json:"payload"`
	Name    string `json:"name"`
	raw     []byte
}

func (f outFrameT) audio(t *testing.T) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(f.Payload)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// read returns the next frame the portal sent.
func (e *edge) read() outFrameT {
	e.t.Helper()
	typ, b, err := e.conn.Read(ctxT(e.t))
	if err != nil {
		e.t.Fatal(err)
	}
	if typ != websocket.MessageText {
		e.t.Fatalf("frame type %v", typ)
	}
	var f outFrameT
	if err := json.Unmarshal(b, &f); err != nil {
		e.t.Fatal(err)
	}
	f.raw = b
	return f
}

// readTimeout returns the next frame or false when none comes within d.
func (e *edge) readTimeout(d time.Duration) (outFrameT, bool) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	_, b, err := e.conn.Read(ctx)
	if err != nil {
		return outFrameT{}, false
	}
	var f outFrameT
	_ = json.Unmarshal(b, &f)
	f.raw = b
	return f, true
}

// waitCall polls the store until cond holds for the call (the session writes it from its
// socket goroutine).
func (r *rig) waitCall(id string, what string, cond func(model.CallView, []model.Event) bool) model.CallView {
	r.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		v, ev, ok := r.store.Call(id)
		if ok && cond(v, ev) {
			return v
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("timed out waiting for %s; call %+v", what, v)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func hasEvent(name string) func(model.CallView, []model.Event) bool {
	return func(_ model.CallView, ev []model.Event) bool {
		for _, e := range ev {
			if e.Name == name {
				return true
			}
		}
		return false
	}
}

func frameOf(b byte) []byte { return []byte(strings.Repeat(string([]byte{b}), FrameBytes)) }
