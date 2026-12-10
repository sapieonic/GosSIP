package fakeconsumer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/signing"
)

// story is the edge → consumer fixtures in socket order (sequences increase, with gaps).
var story = []string{
	"ws-start.json", "ws-media-from-edge.json", "ws-dtmf.json",
	"ws-mark-from-edge.json", "ws-mark-from-edge-cleared.json", "ws-stop.json",
}

func openStream(t *testing.T, c *Consumer, label, callID string) (*websocket.Conn, *Stream) {
	t.Helper()
	conn, res, err := newEdge(c).dial(ctxT(t), c.StreamURL(label), callID, true)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	closeRes(res)
	t.Cleanup(func() { _ = conn.CloseNow() })
	if conn.Subprotocol() != Subprotocol {
		t.Fatalf("sub-protocol %q", conn.Subprotocol())
	}
	s, err := c.WaitStream(ctxT(t), label)
	if err != nil {
		t.Fatal(err)
	}
	return conn, s
}

func write(t *testing.T, conn *websocket.Conn, frame []byte) {
	t.Helper()
	if err := conn.Write(ctxT(t), websocket.MessageText, frame); err != nil {
		t.Fatal(err)
	}
}

func TestReplayFrameFixtures(t *testing.T) {
	// Every edge → consumer frame fixture is in the story or the inbound stream below.
	inStory := map[string]bool{"ws-start-inbound.json": true, "ws-stop-session-expired.json": true, // inbound below
		"ws-start-resumed.json": true} // resumed: TestStreamResume
	for _, f := range story {
		inStory[f] = true
	}
	for _, e := range fixturesOfKind(t, "ws_frame") {
		if e.Direction == "edge_to_consumer" && !inStory[e.Fixture] {
			t.Errorf("fixture %s not replayed", e.Fixture)
		}
	}

	c := New(t, Options{})
	conn, s := openStream(t, c, "call-a", callA)
	for _, f := range story {
		write(t, conn, fixture(t, f))
	}
	if _, err := s.WaitFrame(ctxT(t), IsEvent("stop")); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.WaitDone(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	frames := s.Frames()
	if len(frames) != len(story) || s.CallID() != callA || s.CloseStatus() != websocket.StatusNormalClosure {
		t.Fatalf("frames %d, call %s, close %d", len(frames), s.CallID(), s.CloseStatus())
	}
	if len(frames[1].Audio) != 160 || frames[2].Digit != "5" || frames[3].Name != "utterance-17" || !frames[4].Cleared || frames[5].Reason != "remote_hangup" {
		t.Fatalf("decoded frames %+v", frames)
	}
	// 2 → 412 → 530 → 531 → 3011: 409 + 117 + 0 + 2479 skipped.
	if got := s.SequenceGaps(); got != 409+117+2479 {
		t.Fatalf("gaps %d", got)
	}
	if got := c.Frames(callA); len(got) != len(story) {
		t.Fatalf("Frames(callA) = %d", len(got))
	}
	if f, err := c.WaitFrame(ctxT(t), callA, IsMark("utterance-18")); err != nil || !f.Cleared {
		t.Fatalf("frame %+v, %v", f, err)
	}

	in := New(t, Options{ConsumerID: "voice-core"})
	conn, s = openStream(t, in, "in", "")
	write(t, conn, fixture(t, "ws-start-inbound.json"))
	if _, err := s.WaitFrame(ctxT(t), IsEvent("start")); err != nil || s.CallID() != callB {
		t.Fatalf("inbound start: %v, call %s", err, s.CallID())
	}
	write(t, conn, fixture(t, "ws-stop-session-expired.json"))
	if f, err := s.WaitFrame(ctxT(t), IsEvent("stop")); err != nil || f.Reason != "session_expired" {
		t.Fatalf("inbound stop %+v, %v", f, err)
	}
}

func TestStreamUpgradeSignatureRequired(t *testing.T) {
	c := New(t, Options{})
	_, res, err := newEdge(c).dial(ctxT(t), c.StreamURL("x"), callA, false)
	if err == nil || res == nil || res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unsigned upgrade: err %v, res %v", err, res)
	}
	closeRes(res)
	ed := newEdge(c)
	ed.secrets = []string{"gsk_test_wrong_secret_0123456789abcdef0123456789"}
	_, res, err = ed.dial(ctxT(t), c.StreamURL("x"), callA, true)
	if err == nil || res == nil || res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong secret: err %v, res %v", err, res)
	}
	closeRes(res)
	rej := c.TakeRejections()
	if len(rej) != 2 || rej[0].Kind != signing.KindMissingHeader || rej[1].Kind != signing.KindSignatureMismatch || rej[0].Endpoint != "stream" {
		t.Fatalf("rejections %v", rej)
	}
	if !strings.HasPrefix(rej[0].URL, "ws://") {
		t.Fatalf("verified URL %q", rej[0].URL)
	}
	if len(c.Streams()) != 0 {
		t.Fatal("stream accepted")
	}
}

func TestStreamRefuseAndDelay(t *testing.T) {
	c := New(t, Options{})
	c.SetStreamBehaviour("refuse", StreamBehaviour{RefuseStatus: http.StatusServiceUnavailable})
	_, res, err := newEdge(c).dial(ctxT(t), c.StreamURL("refuse"), callA, true)
	if err == nil || res == nil || res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("err %v, res %v", err, res)
	}
	closeRes(res)

	c.SetStreamBehaviour("slow", StreamBehaviour{UpgradeDelay: 2 * time.Second})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, res, err = newEdge(c).dial(ctx, c.StreamURL("slow"), callA, true)
	closeRes(res)
	if err == nil {
		t.Fatal("slow upgrade succeeded")
	}
}

func TestStreamNoSubprotocol(t *testing.T) {
	c := New(t, Options{})
	c.SetStreamBehaviour("", StreamBehaviour{NoSubprotocol: true})
	conn, res, err := newEdge(c).dial(ctxT(t), c.StreamURL("np"), callA, true)
	if err != nil {
		t.Fatal(err)
	}
	closeRes(res)
	defer func() { _ = conn.CloseNow() }()
	if conn.Subprotocol() != "" {
		t.Fatalf("sub-protocol %q", conn.Subprotocol())
	}
}

func TestStreamActions(t *testing.T) {
	c := New(t, Options{})
	conn, s := openStream(t, c, "call-a", callA)
	ctx := ctxT(t)
	if err := s.PlayAudio(ctx, 100, 333, 0x55); err != nil { // 800 bytes: 333 + 333 + 134
		t.Fatal(err)
	}
	if err := s.SendMark(ctx, "m1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SendClear(ctx); err != nil {
		t.Fatal(err)
	}
	var sizes []int
	var events []string
	for range 5 {
		_, b, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := contract.ValidateFrame(contract.ConsumerToEdge, b); err != nil {
			t.Fatalf("frame %s: %v", b, err)
		}
		var f struct{ Event, Payload, Name string }
		mustJSON(t, b, &f)
		events = append(events, f.Event)
		if f.Event == "media" {
			audio, _ := base64.StdEncoding.DecodeString(f.Payload)
			if !bytes.Equal(audio, bytes.Repeat([]byte{0x55}, len(audio))) {
				t.Fatal("audio content changed")
			}
			sizes = append(sizes, len(audio))
		}
	}
	if strings.Join(events, ",") != "media,media,media,mark,clear" || sizes[0] != 333 || sizes[2] != 134 {
		t.Fatalf("events %v sizes %v", events, sizes)
	}
	if err := s.SendMedia(ctx, nil); err == nil {
		t.Fatal("empty media frame sent")
	}
	if err := s.SendRaw(ctx, []byte(`{"event":"bogus"}`)); err != nil {
		t.Fatal(err)
	}
	if _, b, err := conn.Read(ctx); err != nil || string(b) != `{"event":"bogus"}` {
		t.Fatalf("raw: %s, %v", b, err)
	}

	s.CloseAbruptly()
	_, _, err := conn.Read(ctx)
	if err == nil || websocket.CloseStatus(err) != -1 {
		t.Fatalf("read after abrupt close: %v", err)
	}
	if err := s.WaitDone(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestStreamEcho(t *testing.T) {
	c := New(t, Options{})
	started := make(chan *Stream, 1)
	c.SetStreamBehaviour("echo", StreamBehaviour{Echo: true, OnStart: func(s *Stream) { started <- s }})
	conn, _ := openStream(t, c, "echo", callA)
	write(t, conn, fixture(t, "ws-start.json"))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("OnStart not called")
	}
	media := fixture(t, "ws-media-from-edge.json")
	write(t, conn, media)
	_, b, err := conn.Read(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	var in, out struct{ Payload string }
	mustJSON(t, media, &in)
	mustJSON(t, b, &out)
	if in.Payload != out.Payload {
		t.Fatal("echo payload differs")
	}
	if err := contract.ValidateFrame(contract.ConsumerToEdge, b); err != nil {
		t.Fatal(err)
	}
}

func TestStreamOrderViolations(t *testing.T) {
	frame := func(event string, seq, ts int) []byte {
		m := map[string]any{"event": event, "sequence": seq, "timestamp": ts}
		switch event {
		case "media":
			m["payload"] = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{SilenceByte}, 160))
		case "stop":
			m["reason"] = "remote_hangup"
		case "dtmf":
			m["digit"], m["duration_ms"] = "1", 100
		}
		b, _ := json.Marshal(m)
		return b
	}
	start := fixture(t, "ws-start.json")
	tests := []struct {
		name   string
		frames [][]byte
		close  websocket.StatusCode
		want   string
	}{
		{"media before start", [][]byte{frame("media", 2, 0)}, websocket.StatusNormalClosure, "want start seq 1"},
		{"sequence goes back", [][]byte{start, frame("media", 3, 20), frame("media", 2, 40)}, websocket.StatusNormalClosure, "sequence 2 after 3"},
		{"timestamp goes back", [][]byte{start, frame("media", 2, 40), frame("media", 3, 20)}, websocket.StatusNormalClosure, "timestamp 20 after 40"},
		{"dtmf at its start time", [][]byte{start, frame("media", 2, 40), frame("dtmf", 3, 20), frame("media", 4, 60)}, websocket.StatusNormalClosure, ""},
		{"frame after stop", [][]byte{start, frame("stop", 2, 0), frame("dtmf", 3, 0)}, websocket.StatusNormalClosure, "dtmf frame after stop"},
		{"second start", [][]byte{start, start}, websocket.StatusNormalClosure, "second start"},
		{"invalid frame", [][]byte{start, []byte(`{"event":"media","sequence":2,"timestamp":0,"payload":"AAAA"}`)}, websocket.StatusNormalClosure, "invalid frame"},
		{"close code", [][]byte{start}, websocket.StatusInternalError, "closed with code 1011"},
		{"wrong call id", [][]byte{[]byte(strings.Replace(string(start), callA, callB, 1))}, websocket.StatusNormalClosure, "upgrade X-Gossip-Call-Id"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := New(t, Options{})
			conn, s := openStream(t, c, "x", callA)
			for _, f := range tc.frames {
				write(t, conn, f)
			}
			_ = conn.Close(tc.close, "")
			if err := s.WaitDone(ctxT(t)); err != nil {
				t.Fatal(err)
			}
			vs := c.TakeViolations()
			if tc.want == "" {
				if len(vs) != 0 {
					t.Fatalf("violations %v, want none", vs)
				}
				return
			}
			if len(vs) == 0 || !strings.Contains(vs[0].Msg, tc.want) {
				t.Fatalf("violations %v, want the first containing %q", vs, tc.want)
			}
		})
	}
}

func TestStreamBinaryFrameIsViolation(t *testing.T) {
	c := New(t, Options{})
	conn, s := openStream(t, c, "x", callA)
	if err := conn.Write(ctxT(t), websocket.MessageBinary, []byte{1, 2}); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")
	_ = s.WaitDone(ctxT(t))
	if vs := c.TakeViolations(); len(vs) != 1 || !strings.Contains(vs[0].Msg, "binary") {
		t.Fatalf("violations %v", vs)
	}
}

func TestStreamNeverReadBacksUp(t *testing.T) {
	c := New(t, Options{})
	c.SetStreamBehaviour("", StreamBehaviour{NeverRead: true})
	conn, s := openStream(t, c, "slow", callA)
	big := bytes.Repeat([]byte("x"), 1<<20)
	blocked := false
	for range 256 {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		err := conn.Write(ctx, websocket.MessageText, big)
		cancel()
		if err != nil {
			blocked = true
			break
		}
	}
	if !blocked {
		t.Fatal("writes never blocked")
	}
	if len(s.Frames()) != 0 {
		t.Fatal("frames recorded while never reading")
	}
	s.CloseAbruptly()
	if err := s.WaitDone(ctxT(t)); err != nil {
		t.Fatal(err)
	}
}

func TestCloseClosesStreams(t *testing.T) {
	c := New(t, Options{})
	conn, s := openStream(t, c, "x", callA)
	c.Close()
	if err := s.WaitDone(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.Read(ctxT(t)); err == nil {
		t.Fatal("socket still open")
	}
}

func closeRes(res *http.Response) {
	if res != nil && res.Body != nil {
		_ = res.Body.Close()
	}
}

// dialN opens connection n (0-based) on label for callID and returns it with its Stream.
func dialN(t *testing.T, c *Consumer, label, callID string, n int) (*websocket.Conn, *Stream) {
	t.Helper()
	conn, res, err := newEdge(c).dial(ctxT(t), c.StreamURL(label), callID, true)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	closeRes(res)
	t.Cleanup(func() { _ = conn.CloseNow() })
	s, err := c.WaitStreamN(ctxT(t), label, n)
	if err != nil {
		t.Fatal(err)
	}
	return conn, s
}

func TestStreamResume(t *testing.T) {
	c := New(t, Options{})
	conn, first := dialN(t, c, "call-a", callA, 0)
	write(t, conn, fixture(t, "ws-start.json"))
	write(t, conn, fixture(t, "ws-media-from-edge.json"))
	if _, err := first.WaitFrame(ctxT(t), IsEvent("media")); err != nil {
		t.Fatal(err)
	}
	_ = conn.CloseNow() // the socket drops
	if err := first.WaitDone(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	conn2, second := dialN(t, c, "call-a", callA, 1)
	write(t, conn2, fixture(t, "ws-start-resumed.json"))
	if _, err := second.WaitFrame(ctxT(t), IsEvent("start")); err != nil {
		t.Fatal(err)
	}
	resumed, prev, ts := second.Resumed()
	if !resumed || prev != first.StreamID() || ts != 48260 || second.StreamID() == first.StreamID() {
		t.Fatalf("resumed %v prev %s ts %d", resumed, prev, ts)
	}
	if got := c.CallStreams(callA); len(got) != 2 || got[0] != first || got[1] != second {
		t.Fatalf("CallStreams = %v", got)
	}
	if vs := c.TakeViolations(); len(vs) != 0 {
		t.Fatalf("violations %v", vs)
	}

	// A third connection is refused once the behaviour says so.
	c.SetStreamBehaviour("call-a", StreamBehaviour{RefuseReconnectStatus: http.StatusServiceUnavailable})
	_, res, err := newEdge(c).dial(ctxT(t), c.StreamURL("call-a"), callA, true)
	if err == nil || res == nil || res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("reconnect not refused: %v %v", err, res)
	}
	closeRes(res)
	// ... but a first connection of another call is accepted.
	conn3, _ := dialN(t, c, "call-a", callB, 2)
	_ = conn3.CloseNow()
}

func TestStreamResumeViolations(t *testing.T) {
	start := fixture(t, "ws-start.json")
	resumed := fixture(t, "ws-start-resumed.json")
	wrongPrev := []byte(strings.Replace(string(resumed), `"previous_stream_id": "str_01KBZ3VVYVHHHHHHHHHHHHHHHH"`,
		`"previous_stream_id": "str_01KBZ3VVYVHHHHHHHHHHHHHHH0"`, 1))
	tests := []struct {
		name          string
		first, second []byte
		want          string
	}{
		{"resumed on the first socket", nil, resumed, "resumed start without an earlier socket"},
		{"second socket not resumed", start, []byte(strings.Replace(string(start), "str_01KBZ3VVYVHHHHHHHHHHHHHHHH", "str_01KBZ3S8EWHHHHHHHHHHHHHHHH", 1)), "without resumed"},
		{"stream id reused", start, start, "reused"},
		{"wrong previous", start, wrongPrev, "previous_stream_id"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := New(t, Options{})
			n := 0
			if tc.first != nil {
				conn, s := dialN(t, c, "x", callA, 0)
				write(t, conn, tc.first)
				if _, err := s.WaitFrame(ctxT(t), IsEvent("start")); err != nil {
					t.Fatal(err)
				}
				_ = conn.CloseNow()
				n = 1
			}
			conn, s := dialN(t, c, "x", callA, n)
			write(t, conn, tc.second)
			_ = conn.Close(websocket.StatusNormalClosure, "")
			if err := s.WaitDone(ctxT(t)); err != nil {
				t.Fatal(err)
			}
			vs := c.TakeViolations()
			found := false
			for _, v := range vs {
				found = found || strings.Contains(v.Msg, tc.want)
			}
			if !found {
				t.Fatalf("violations %v, want one containing %q", vs, tc.want)
			}
		})
	}
}
