package ws

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/signing"
)

// readEdge reads the next frame, checks it is a text frame valid against its schema, and
// decodes it.
func readEdge(t *testing.T, p *peer) EdgeFrame {
	t.Helper()
	f := p.next(t)
	if f.err != nil {
		t.Fatalf("peer read: %v", f.err)
	}
	if f.typ != websocket.MessageText {
		t.Fatalf("edge sent a %v message", f.typ)
	}
	validateEdge(t, f.data)
	ef, err := DecodeEdgeFrame(f.data)
	if err != nil {
		t.Fatal(err)
	}
	return ef
}

// waitDone waits for the socket to finish.
func waitDone(t *testing.T, c *Conn) {
	t.Helper()
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("socket not done")
	}
}

func TestDialSignedUpgrade(t *testing.T) {
	for _, noSub := range []bool{false, true} {
		t.Run(map[bool]string{false: "subprotocol", true: "no subprotocol"}[noSub], func(t *testing.T) {
			cs := newConsumerServer(t)
			cs.noSubprotocol = noSub
			c, _ := cs.dial(testOptions())
			if got := cs.header(HeaderCallID); got != testCallID {
				t.Errorf("call id header %q", got)
			}
			if got := cs.header("Sec-WebSocket-Protocol"); got != Subprotocol {
				t.Errorf("offered sub-protocol %q", got)
			}
			if got := cs.header(signing.HeaderConsumer); got != testConsumer {
				t.Errorf("consumer header %q", got)
			}
			select {
			case <-c.Done():
				t.Fatalf("socket done: %v", c.Err())
			default:
			}
			if c.Err() != nil {
				t.Fatal(c.Err())
			}
		})
	}
}

func TestDialRotatedSecrets(t *testing.T) {
	cs := newConsumerServer(t)
	opts := testOptions()
	opts.Secrets = []core.Secret{"old-secret", testSecret}
	cs.dial(opts)
}

func TestDialUnavailable(t *testing.T) {
	cs := newConsumerServer(t)
	notFound := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(notFound.Close)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, cs.srv.URL+"/media", http.StatusFound)
	}))
	t.Cleanup(redirect.Close)
	stall := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stall }))
	t.Cleanup(func() { close(stall); slow.Close() })
	// A port with nothing listening.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := "ws://" + l.Addr().String() + "/media"
	_ = l.Close()

	ws := func(s *httptest.Server) string { return "ws" + strings.TrimPrefix(s.URL, "http") + "/media" }
	tests := []struct {
		name   string
		url    string
		mutate func(*Options)
		status int
	}{
		{"connection refused", refused, nil, 0},
		{"404", ws(notFound), nil, http.StatusNotFound},
		{"401 wrong secret", cs.url() + "/media", func(o *Options) { o.Secrets = []core.Secret{"wrong"} }, http.StatusUnauthorized},
		{"401 wrong consumer", cs.url() + "/media", func(o *Options) { o.Consumer = "voice-core" }, http.StatusUnauthorized},
		{"redirect not followed", ws(redirect), nil, http.StatusFound},
		{"timeout", ws(slow), func(o *Options) { o.DialTimeout = 50 * time.Millisecond }, 0},
		{"ws not allowed", cs.url() + "/media", func(o *Options) { o.AllowInsecureURLs = false }, 0},
		{"http scheme", cs.srv.URL + "/media", nil, 0},
		{"no host", "wss:///media", nil, 0},
		{"credentials", "wss://u:p@example.com/media", nil, 0},
		{"bad url", "ws://[::1/media", nil, 0},
		{"no secrets", cs.url() + "/media", func(o *Options) { o.Secrets = nil }, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts := testOptions()
			if tc.mutate != nil {
				tc.mutate(&opts)
			}
			start := time.Now()
			c, err := Dial(context.Background(), tc.url, opts)
			if err == nil {
				c.Stop(StopSystemShutdown)
				t.Fatal("dial succeeded")
			}
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("error %v is not ErrUnavailable", err)
			}
			if time.Since(start) > 2*time.Second {
				t.Fatalf("dial took %v", time.Since(start))
			}
			var ue *UpgradeError
			if tc.status != 0 {
				if !errors.As(err, &ue) || ue.StatusCode != tc.status {
					t.Fatalf("want upgrade status %d, got %v", tc.status, err)
				}
			}
		})
	}
	select {
	case <-cs.accepted:
		t.Fatal("redirect was followed")
	default:
	}
}

func TestDialHonoursContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cs := newConsumerServer(t)
	if _, err := Dial(ctx, cs.url(), testOptions()); !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestFramesOnTheWire(t *testing.T) {
	cs := newConsumerServer(t)
	c, p := cs.dial(testOptions())

	mustSend := func(f OutFrame) {
		t.Helper()
		if err := c.Send(f); err != nil {
			t.Fatal(err)
		}
	}
	mustSend(testStart())
	for i := 0; i < 3; i++ {
		mustSend(&Media{Payload: silence(FrameBytes)})
	}
	if ef := readEdge(t, p); ef.Sequence != 1 || ef.Timestamp != 0 {
		t.Fatalf("start: %+v", ef)
	}
	for i := int64(0); i < 3; i++ {
		ef := readEdge(t, p)
		m, ok := ef.Frame.(*Media)
		if !ok || len(m.Payload) != FrameBytes || ef.Sequence != 2+i || ef.Timestamp != 20*i {
			t.Fatalf("media %d: %+v", i, ef)
		}
	}
	// Clock is at 60 ms. DTMF began duration ago unless given.
	mustSend(&DTMF{Digit: "5", DurationMS: 40})
	if ef := readEdge(t, p); ef.Sequence != 5 || ef.Timestamp != 20 || ef.Frame.(*DTMF).Digit != "5" {
		t.Fatalf("dtmf: %+v", ef)
	}
	mustSend(DTMF{Digit: "#", DurationMS: 500, BeganAt: ptr(int64(10))})
	if ef := readEdge(t, p); ef.Sequence != 6 || ef.Timestamp != 10 {
		t.Fatalf("dtmf explicit: %+v", ef)
	}
	mustSend(&DTMF{Digit: "1", DurationMS: 8000}) // longer than the clock: clamped at 0
	if ef := readEdge(t, p); ef.Timestamp != 0 {
		t.Fatalf("dtmf clamp: %+v", ef)
	}
	c.AdvanceMediaTime(100 * time.Millisecond)
	mustSend(&MarkEcho{Name: "utterance-17"})
	if ef := readEdge(t, p); ef.Sequence != 8 || ef.Timestamp != 160 || ef.Frame.(*MarkEcho).Name != "utterance-17" || ef.Frame.(*MarkEcho).Cleared {
		t.Fatalf("mark: %+v", ef)
	}
	mustSend(MarkEcho{Name: "utterance-18", Cleared: true, At: ptr(int64(150))})
	if ef := readEdge(t, p); ef.Sequence != 9 || ef.Timestamp != 150 || !ef.Frame.(*MarkEcho).Cleared {
		t.Fatalf("mark cleared: %+v", ef)
	}

	c.Stop(StopRemoteHangup)
	ef := readEdge(t, p)
	if ef.Sequence != 10 || ef.Timestamp != 160 || ef.Frame.(*Stop).Reason != StopRemoteHangup {
		t.Fatalf("stop: %+v", ef)
	}
	f := p.next(t)
	if websocket.CloseStatus(f.err) != websocket.StatusNormalClosure {
		t.Fatalf("close: %v", f.err)
	}
	waitDone(t, c)
	if !errors.Is(c.Err(), ErrStopped) {
		t.Fatalf("err %v", c.Err())
	}
	if err := c.Send(&MarkEcho{Name: "late"}); !errors.Is(err, ErrClosed) {
		t.Fatalf("send after stop: %v", err)
	}
	if st := c.Stats(); st.Sent != 10 || st.Dropped != 0 {
		t.Fatalf("stats %+v", st)
	}
	if _, ok := <-c.Recv(); ok {
		t.Fatal("recv not closed")
	}
	c.Stop(StopRemoteHangup) // idempotent
}

func TestResumedStartContinuesMediaTime(t *testing.T) {
	cs := newConsumerServer(t)
	c, p := cs.dial(testOptions())
	defer c.Stop(StopRemoteHangup)
	for _, f := range []OutFrame{resumedStart(48260), &MarkEcho{Name: "m1", Cleared: true}, &Media{Payload: silence(FrameBytes)},
		&Media{Payload: silence(FrameBytes)}} {
		if err := c.Send(f); err != nil {
			t.Fatal(err)
		}
	}
	ef := readEdge(t, p)
	if st, ok := ef.Frame.(*Start); !ok || !st.Resumed || ef.Sequence != 1 || ef.Timestamp != 48260 {
		t.Fatalf("start: %+v", ef)
	}
	for i, want := range []int64{48260, 48260, 48280} {
		if ef := readEdge(t, p); ef.Sequence != int64(i)+2 || ef.Timestamp != want {
			t.Fatalf("frame %d: %+v", i+2, ef)
		}
	}
}

func TestSendErrors(t *testing.T) {
	cs := newConsumerServer(t)
	c, _ := cs.dial(testOptions())
	for _, f := range []OutFrame{&Media{Payload: silence(FrameBytes)}, &DTMF{Digit: "1"}, &MarkEcho{Name: "a"}} {
		if err := c.Send(f); !errors.Is(err, ErrNotStarted) {
			t.Fatalf("%T before start: %v", f, err)
		}
	}
	if err := c.Send(&Stop{Reason: StopRemoteHangup}); err == nil {
		t.Fatal("stop via Send accepted")
	}
	if err := c.Send(testStart()); err != nil {
		t.Fatal(err)
	}
	if err := c.Send(testStart()); !errors.Is(err, ErrAlreadyStarted) {
		t.Fatalf("second start: %v", err)
	}
	if err := c.Send(&Media{Payload: silence(10)}); err == nil {
		t.Fatal("short media accepted")
	}
	if c.Err() != nil {
		t.Fatalf("socket failed: %v", c.Err())
	}
}

func TestStopWithoutStartAndInvalidReason(t *testing.T) {
	cs := newConsumerServer(t)
	c, p := cs.dial(testOptions())
	c.Stop("not-a-reason")
	f := p.next(t)
	if websocket.CloseStatus(f.err) != websocket.StatusNormalClosure {
		t.Fatalf("want a 1000 close and no frame, got %+v", f)
	}
	waitDone(t, c)
	if !errors.Is(c.Err(), ErrStopped) {
		t.Fatal(c.Err())
	}
}

func TestInvalidStopReasonBecomesSystemShutdown(t *testing.T) {
	cs := newConsumerServer(t)
	c, p := cs.dial(testOptions())
	if err := c.Send(testStart()); err != nil {
		t.Fatal(err)
	}
	c.Stop("bogus")
	readEdge(t, p)
	if ef := readEdge(t, p); ef.Frame.(*Stop).Reason != StopSystemShutdown {
		t.Fatalf("got %+v", ef)
	}
}

func TestRecvStrict(t *testing.T) {
	cs := newConsumerServer(t)
	var hooked []InvalidReason
	hookCh := make(chan InvalidReason, 32)
	opts := testOptions()
	opts.Hooks.OnInvalid = func(r InvalidReason) { hookCh <- r }
	c, p := cs.dial(opts)
	ctx := context.Background()
	send := func(typ websocket.MessageType, s string) {
		t.Helper()
		if err := p.conn.Write(ctx, typ, []byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	send(websocket.MessageText, `{"event":"media","payload":"1dXV"}`)
	send(websocket.MessageText, `{"event":"media","payload":"1dXV","extra":1}`)
	send(websocket.MessageBinary, "\xd5\xd5")
	send(websocket.MessageText, `{"event":"mark","name":"utterance-1"}`)
	send(websocket.MessageText, `{"event":"mark","name":""}`)
	send(websocket.MessageText, `{"event":"stop","sequence":2,"timestamp":0,"reason":"remote_hangup"}`)
	send(websocket.MessageText, `not json`)
	send(websocket.MessageText, `{"event":"media","payload":"1Q"}`)
	send(websocket.MessageText, `{"event":"clear"}`)

	want := []InFrame{InMedia{Payload: silence(3)}, InMark{Name: "utterance-1"}, InClear{}}
	for i, w := range want {
		select {
		case got := <-c.Recv():
			switch g := got.(type) {
			case InMedia:
				if string(g.Payload) != string(w.(InMedia).Payload) {
					t.Fatalf("frame %d: %#v", i, got)
				}
			default:
				if got != w {
					t.Fatalf("frame %d: got %#v want %#v", i, got, w)
				}
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("frame %d not received", i)
		}
	}
	for len(hooked) < 6 {
		select {
		case r := <-hookCh:
			hooked = append(hooked, r)
		case <-time.After(5 * time.Second):
			t.Fatalf("hooks: %v", hooked)
		}
	}
	wantReasons := []InvalidReason{InvalidField, InvalidBinary, InvalidValue, InvalidEvent, InvalidJSON, InvalidValue}
	for i := range wantReasons {
		if hooked[i] != wantReasons[i] {
			t.Fatalf("reasons %v, want %v", hooked, wantReasons)
		}
	}
	if st := c.Stats(); st.Invalid != 6 || st.Received != 3 {
		t.Fatalf("stats %+v", st)
	}
	// The socket stays open after invalid frames.
	if err := c.Send(testStart()); err != nil {
		t.Fatal(err)
	}
	readEdge(t, p)
	if c.Err() != nil {
		t.Fatal(c.Err())
	}
}

func TestReadLimit(t *testing.T) {
	cs := newConsumerServer(t)
	c, p := cs.dial(testOptions())
	// Just under the limit is read (and is invalid: too large a payload).
	big := `{"event":"media","payload":"` + strings.Repeat("A", ReadLimit-40) + `"}`
	if err := p.conn.Write(context.Background(), websocket.MessageText, []byte(big)); err != nil {
		t.Fatal(err)
	}
	if err := p.conn.Write(context.Background(), websocket.MessageText, []byte(`{"event":"clear"}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case f := <-c.Recv():
		if f != (InClear{}) {
			t.Fatalf("got %#v", f)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no frame")
	}
	if c.Stats().Invalid != 1 {
		t.Fatalf("stats %+v", c.Stats())
	}
	// Over the limit: the socket fails.
	huge := strings.Repeat("x", ReadLimit+1)
	_ = p.conn.Write(context.Background(), websocket.MessageText, []byte(huge))
	waitDone(t, c)
	if !errors.Is(c.Err(), ErrPeerClosed) {
		t.Fatalf("err %v", c.Err())
	}
}

func TestAbruptCloseIsDone(t *testing.T) {
	tests := []struct {
		name  string
		close func(*websocket.Conn)
	}{
		{"tcp reset", func(c *websocket.Conn) { _ = c.CloseNow() }},
		{"close 1000", func(c *websocket.Conn) { _ = c.Close(websocket.StatusNormalClosure, "") }},
		{"close 4000", func(c *websocket.Conn) { _ = c.Close(4000, "bye") }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cs := newConsumerServer(t)
			c, p := cs.dial(testOptions())
			if err := c.Send(testStart()); err != nil {
				t.Fatal(err)
			}
			readEdge(t, p)
			tc.close(p.conn)
			waitDone(t, c)
			if !errors.Is(c.Err(), ErrPeerClosed) {
				t.Fatalf("err %v", c.Err())
			}
			if err := c.Send(&Media{Payload: silence(FrameBytes)}); !errors.Is(err, ErrClosed) {
				t.Fatalf("send after close: %v", err)
			}
			if _, ok := <-c.Recv(); ok {
				t.Fatal("recv open")
			}
			c.Stop(StopRemoteHangup) // returns at once, keeps the cause
			if !errors.Is(c.Err(), ErrPeerClosed) {
				t.Fatalf("err after stop %v", c.Err())
			}
		})
	}
}

func TestPingKeepsAliveAndPongTimeoutFails(t *testing.T) {
	t.Run("alive", func(t *testing.T) {
		cs := newConsumerServer(t)
		opts := testOptions()
		opts.PingInterval = 10 * time.Millisecond
		opts.PongTimeout = 500 * time.Millisecond
		c, _ := cs.dial(opts)
		select {
		case <-c.Done():
			t.Fatalf("socket failed: %v", c.Err())
		case <-time.After(80 * time.Millisecond):
		}
	})
	t.Run("no pong", func(t *testing.T) {
		cs := newConsumerServer(t)
		cs.noPong = true
		opts := testOptions()
		opts.PingInterval = 10 * time.Millisecond
		opts.PongTimeout = 30 * time.Millisecond
		c, _ := cs.dial(opts)
		waitDone(t, c)
		if !errors.Is(c.Err(), ErrPingTimeout) {
			t.Fatalf("err %v", c.Err())
		}
	})
}

// dialGated opens a socket whose writes can be held at g.
func dialGated(t *testing.T, cs *consumerServer, opts Options) (*Conn, *peer, *gate, chan struct{}) {
	t.Helper()
	g := newGate()
	client, writing := gatedClient(g)
	opts.HTTPClient = client
	c, p := cs.dial(opts)
	t.Cleanup(g.open)
	// The first ping goes out as the socket opens: let it through before a test holds
	// writes, so the held write is the test's frame.
	select {
	case <-c.Alive():
	case <-time.After(5 * time.Second):
		t.Fatal("socket never alive")
	}
	return c, p, g, writing
}

func waitWriting(t *testing.T, writing chan struct{}) {
	t.Helper()
	select {
	case <-writing:
	case <-time.After(5 * time.Second):
		t.Fatal("writer never reached the held socket")
	}
}

func TestBackPressureDropsOldestMediaAndKeepsControl(t *testing.T) {
	cs := newConsumerServer(t)
	var hookDrops atomic.Int64
	opts := testOptions()
	opts.Hooks.OnDropped = func(n int) { hookDrops.Add(int64(n)) }
	c, p, g, writing := dialGated(t, cs, opts)

	g.hold()
	if err := c.Send(testStart()); err != nil {
		t.Fatal(err)
	}
	waitWriting(t, writing) // the writer holds start and is stuck in Write

	const media = 500
	begin := time.Now()
	var slowest time.Duration
	for i := 0; i < media; i++ {
		if i == 200 {
			for _, f := range []OutFrame{&DTMF{Digit: "7", DurationMS: 100}, &MarkEcho{Name: "m1"}, &MarkEcho{Name: "m2", Cleared: true}} {
				if err := c.Send(f); err != nil {
					t.Fatal(err)
				}
			}
		}
		s := time.Now()
		if err := c.Send(&Media{Payload: silence(FrameBytes)}); err != nil {
			t.Fatal(err)
		}
		slowest = max(slowest, time.Since(s))
	}
	if total := time.Since(begin); total > time.Second || slowest > 50*time.Millisecond {
		t.Fatalf("Send blocked: total %v, slowest %v", total, slowest)
	}
	wantDropped := uint64(media - DefaultMediaQueue)
	if st := c.Stats(); st.Dropped != wantDropped || hookDrops.Load() != int64(wantDropped) {
		t.Fatalf("dropped %d (hook %d), want %d", st.Dropped, hookDrops.Load(), wantDropped)
	}
	go c.Stop(StopConsumerHangup)
	g.open()

	// start, then the priority frames, then the newest 50 media frames, then stop.
	ef := readEdge(t, p)
	if _, ok := ef.Frame.(*Start); !ok || ef.Sequence != 1 {
		t.Fatalf("first frame %+v", ef)
	}
	var got []EdgeFrame
	for {
		ef := readEdge(t, p)
		got = append(got, ef)
		if _, ok := ef.Frame.(*Stop); ok {
			break
		}
	}
	if len(got) != 3+DefaultMediaQueue+1 {
		t.Fatalf("got %d frames after start", len(got))
	}
	if _, ok := got[0].Frame.(*DTMF); !ok {
		t.Fatalf("dtmf not first: %+v", got[0])
	}
	if m, ok := got[1].Frame.(*MarkEcho); !ok || m.Name != "m1" {
		t.Fatalf("mark m1: %+v", got[1])
	}
	if m, ok := got[2].Frame.(*MarkEcho); !ok || m.Name != "m2" || !m.Cleared {
		t.Fatalf("mark m2: %+v", got[2])
	}
	// The gap for the dropped frames shows in the sequence: it ends at the number of frames
	// accepted by Send.
	last := int64(0)
	for i, ef := range got {
		if ef.Sequence <= last {
			t.Fatalf("sequence not increasing at %d: %d after %d", i, ef.Sequence, last)
		}
		last = ef.Sequence
	}
	if want := int64(1 + media + 3 + 1); last != want {
		t.Fatalf("last sequence %d, want %d", last, want)
	}
	// The surviving media frames are the newest ones, with their media time.
	for i, ef := range got[3 : 3+DefaultMediaQueue] {
		want := int64(media-DefaultMediaQueue+i) * FrameMS
		if _, ok := ef.Frame.(*Media); !ok || ef.Timestamp != want {
			t.Fatalf("media %d: %+v, want timestamp %d", i, ef, want)
		}
	}
	waitDone(t, c)
	if !errors.Is(c.Err(), ErrStopped) {
		t.Fatal(c.Err())
	}
}

func TestControlOverflowFailsSocket(t *testing.T) {
	cs := newConsumerServer(t)
	opts := testOptions()
	opts.ControlQueue = 4
	c, _, g, writing := dialGated(t, cs, opts)
	g.hold()
	if err := c.Send(testStart()); err != nil {
		t.Fatal(err)
	}
	waitWriting(t, writing)
	for i := 0; i < 4; i++ {
		if err := c.Send(&MarkEcho{Name: "m"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Send(&MarkEcho{Name: "overflow"}); !errors.Is(err, ErrControlOverflow) {
		t.Fatalf("got %v", err)
	}
	g.open()
	waitDone(t, c)
	if !errors.Is(c.Err(), ErrControlOverflow) {
		t.Fatal(c.Err())
	}
}

func TestBlockedWriteFailsSocket(t *testing.T) {
	cs := newConsumerServer(t)
	opts := testOptions()
	opts.WriteTimeout = 50 * time.Millisecond
	c, _, g, writing := dialGated(t, cs, opts)
	g.hold()
	if err := c.Send(testStart()); err != nil {
		t.Fatal(err)
	}
	waitWriting(t, writing)
	// The expired write deadline makes the library close the connection, which ends the
	// held write.
	waitDone(t, c)
	if !errors.Is(c.Err(), ErrWriteFailed) {
		t.Fatalf("err %v", c.Err())
	}
}

func TestStopIsBounded(t *testing.T) {
	cs := newConsumerServer(t)
	opts := testOptions()
	opts.StopTimeout = 50 * time.Millisecond
	c, _, g, writing := dialGated(t, cs, opts)
	g.hold()
	if err := c.Send(testStart()); err != nil {
		t.Fatal(err)
	}
	waitWriting(t, writing)
	begin := time.Now()
	c.Stop(StopSystemShutdown)
	if d := time.Since(begin); d > time.Second {
		t.Fatalf("Stop took %v", d)
	}
	if !errors.Is(c.Err(), ErrStopped) {
		t.Fatalf("err %v", c.Err())
	}
	g.open()
	waitDone(t, c)
}
