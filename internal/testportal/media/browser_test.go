package media

import (
	"bytes"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"github.com/sapieonic/gossip/internal/testportal/model"
)

func (r *rig) dialBrowser(callID string) *websocket.Conn {
	r.t.Helper()
	url := "ws" + strings.TrimPrefix(r.srv.URL, "http") + "/browser/" + callID
	b, resp, err := websocket.Dial(ctxT(r.t), url, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = b.CloseNow() })
	return b
}

func TestServeBrowserRelay(t *testing.T) {
	r := newRig(t)
	_, sid := r.m.NewStream(model.ModeBrowser, "")
	e := r.dial(sid)
	e.start(callA, "")
	r.waitCall(callA, "start", hasEvent("start"))

	b := r.dialBrowser(callA)
	if err := b.Write(ctxT(t), websocket.MessageText, []byte(`{"type":"hello","csrf":"ok","talk":true}`)); err != nil {
		t.Fatal(err)
	}
	typ, msg, err := b.Read(ctxT(t))
	if err != nil || typ != websocket.MessageText || string(msg) != `{"type":"state","mode":"browser","ws":"open"}` {
		t.Fatalf("first message %v %s %v", typ, msg, err)
	}
	// Browser → edge: PCM in, A-law media frames out.
	pcm := make([]byte, PCMFrameBytes)
	for i := range pcm {
		pcm[i] = byte(i * 7)
	}
	if err := b.Write(ctxT(t), websocket.MessageBinary, pcm[:100]); err != nil { // dropped: wrong size
		t.Fatal(err)
	}
	if err := b.Write(ctxT(t), websocket.MessageBinary, pcm); err != nil {
		t.Fatal(err)
	}
	want := make([]byte, FrameBytes)
	PCM16ToALaw(want, pcm)
	if f := e.read(); f.Event != "media" || !bytes.Equal(f.audio(t), want) {
		t.Fatalf("edge got %s", f.raw)
	}
	// Edge → browser: A-law in, PCM out.
	e.media(frameOf(0xAA))
	typ, msg, err = b.Read(ctxT(t))
	wantPCM := make([]byte, PCMFrameBytes)
	ALawToPCM16(wantPCM, frameOf(0xAA))
	if err != nil || typ != websocket.MessageBinary || !bytes.Equal(msg, wantPCM) {
		t.Fatalf("browser got %v %d bytes %v", typ, len(msg), err)
	}
	// stop → state closed, then bye.
	e.frame("stop", map[string]any{"reason": "remote_hangup"})
	for _, want := range []string{`{"type":"state","mode":"browser","ws":"closed"}`, `{"type":"bye"}`} {
		if _, msg, err := b.Read(ctxT(t)); err != nil || string(msg) != want {
			t.Fatalf("got %s %v, want %s", msg, err, want)
		}
	}
}

func TestServeBrowserSecondReplacesFirst(t *testing.T) {
	r := newRig(t)
	first := r.dialBrowser(callA)
	if err := first.Write(ctxT(t), websocket.MessageText, []byte(`{"type":"hello","csrf":"ok","talk":false}`)); err != nil {
		t.Fatal(err)
	}
	if _, msg, err := first.Read(ctxT(t)); err != nil || !strings.Contains(string(msg), `"ws":"closed"`) {
		t.Fatalf("first state %s %v", msg, err)
	}
	second := r.dialBrowser(callA)
	if err := second.Write(ctxT(t), websocket.MessageText, []byte(`{"type":"hello","csrf":"ok","talk":false}`)); err != nil {
		t.Fatal(err)
	}
	for {
		_, _, err := first.Read(ctxT(t))
		if err == nil {
			continue // the bye of the first state
		}
		if websocket.CloseStatus(err) != 4000 {
			t.Fatalf("first browser closed with %v, want 4000", err)
		}
		break
	}
}

func TestServeBrowserBadHello(t *testing.T) {
	r := newRig(t)
	for _, hello := range []string{`{"type":"hello","csrf":"wrong","talk":true}`, `{"type":"hi"}`, `not json`} {
		b := r.dialBrowser(callA)
		if err := b.Write(ctxT(t), websocket.MessageText, []byte(hello)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := b.Read(ctxT(t)); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Fatalf("%s: %v", hello, err)
		}
	}
}
