package media

import (
	"bytes"
	"encoding/base64"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

func TestNewStream(t *testing.T) {
	r := newRig(t)
	url, sid := r.m.NewStream(model.ModeEcho, "")
	if len(sid) != 32 || url != "wss://portal.test/gossip/media/"+sid {
		t.Fatalf("NewStream = %q %q", url, sid)
	}
	if !r.m.Known(sid) || r.m.Known("nope") {
		t.Fatal("Known")
	}
	r.clock.Add(PendingTTL)
	if r.m.Known(sid) {
		t.Fatal("pending stream not expired after 10 minutes")
	}
	var first string
	for i := range MaxPending + 5 {
		_, s := r.m.NewStream(model.ModeEcho, "")
		if i == 0 {
			first = s
		}
		r.clock.Add(time.Second)
	}
	if r.m.Known(first) {
		t.Fatal("oldest pending stream kept beyond the bound")
	}
	r.m.mu.Lock()
	n := len(r.m.pending)
	r.m.mu.Unlock()
	if n != MaxPending {
		t.Fatalf("%d pending streams, want %d", n, MaxPending)
	}
}

func TestUnknownStreamClosed(t *testing.T) {
	r := newRig(t)
	e := r.dial("unknown")
	_, _, err := e.conn.Read(ctxT(t))
	if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("read err %v", err)
	}
}

func TestEchoReturnsPayloads(t *testing.T) {
	r := newRig(t)
	_, sid := r.m.NewStream(model.ModeEcho, "")
	e := r.dial(sid)
	e.start(callA, "")
	var sent [][]byte
	for i := range 5 {
		a := frameOf(byte(i * 17))
		sent = append(sent, a)
		e.media(a)
	}
	for i := range sent {
		f := e.read()
		if f.Event != "media" || !bytes.Equal(f.audio(t), sent[i]) {
			t.Fatalf("frame %d: %s", i, f.raw)
		}
		if err := contract.ValidateFrame(contract.ConsumerToEdge, f.raw); err != nil {
			t.Fatal(err)
		}
	}
	v := r.waitCall(callA, "start in summary", func(v model.CallView, _ []model.Event) bool { return v.WS.Sockets == 1 })
	if v.Mode != model.ModeEcho || v.Direction != "outbound" || v.To != "+919812345678" {
		t.Fatalf("call view %+v", v)
	}
	e.frame("stop", map[string]any{"reason": "remote_hangup"})
	_ = e.conn.Close(websocket.StatusNormalClosure, "")
	v = r.waitCall(callA, "close", hasEvent("close"))
	if v.WS.Counts["in:media"] != 5 || v.WS.Counts["out:media"] != 5 || v.WS.MediaBytesIn != 800 || v.WS.MediaBytesOut != 800 ||
		v.WS.StopReason != "remote_hangup" || v.WS.CloseCode != 1000 || v.WS.Violations != 0 || v.WS.Invalid != 0 {
		t.Fatalf("summary %+v", v.WS)
	}
	_, ev, _ := r.store.Call(callA)
	var names []string
	for _, e := range ev {
		names = append(names, e.Name)
	}
	if got := strings.Join(names, ","); got != "start,stop,close" {
		t.Fatalf("timeline %s", got)
	}
	if _, ok := r.m.session(callA); ok {
		t.Fatal("session kept after stop and close")
	}
}

func TestSummaryCountsGapsAndInvalid(t *testing.T) {
	r := newRig(t)
	_, sid := r.m.NewStream(model.ModeSilence, "")
	e := r.dial(sid)
	e.start(callA, "")
	e.media(frameOf(1))
	e.seq += 3 // three frames dropped by the edge
	e.media(frameOf(2))
	e.ts -= 30 // timestamp goes back
	e.media(frameOf(3))
	e.media([]byte{1, 2, 3}) // wrong size
	if err := e.conn.Write(ctxT(t), websocket.MessageBinary, []byte{1}); err != nil {
		t.Fatal(err)
	}
	e.frame("dtmf", map[string]any{"digit": "5", "duration_ms": 160})
	e.frame("mark", map[string]any{"name": "tp-1", "cleared": false})
	v := r.waitCall(callA, "mark", hasEvent("mark"))
	if v.WS.SeqGaps != 3 || v.WS.TSRegressions != 1 || v.WS.Invalid != 2 || v.WS.Violations != 1 ||
		v.WS.Counts["in:dtmf"] != 1 || v.WS.Counts["in:mark"] != 1 || v.WS.Counts["out:media"] != 0 {
		t.Fatalf("summary %+v", v.WS)
	}
	_, ev, _ := r.store.Call(callA)
	for _, x := range ev {
		if x.Name == "dtmf" && x.Summary != "DTMF 5 (160 ms)" {
			t.Fatalf("dtmf summary %q", x.Summary)
		}
	}
}

// goertzel returns the power of frequency f (Hz) in x sampled at 8 kHz.
func goertzel(x []float64, f float64) float64 {
	k := 2 * math.Cos(2*math.Pi*f/8000)
	var s1, s2 float64
	for _, v := range x {
		s0 := v + k*s1 - s2
		s2, s1 = s1, s0
	}
	return s1*s1 + s2*s2 - k*s1*s2
}

func decodeFrames(frames ...[]byte) []float64 {
	var out []float64
	for _, f := range frames {
		pcm := make([]byte, 2*len(f))
		ALawToPCM16(pcm, f)
		for i := 0; i < len(pcm); i += 2 {
			out = append(out, float64(int16(uint16(pcm[i])|uint16(pcm[i+1])<<8)))
		}
	}
	return out
}

func TestToneFrameIs1kHz(t *testing.T) {
	f := ToneFrame()
	x := decodeFrames(f[:])
	p1k := goertzel(x, 1000)
	for _, other := range []float64{500, 1500, 2000, 3000} {
		if p := goertzel(x, other); p*1000 > p1k {
			t.Fatalf("power at %v Hz is %g, at 1 kHz %g", other, p, p1k)
		}
	}
	var sum float64
	for _, v := range x {
		sum += v * v
	}
	dbfs := 20 * math.Log10(math.Sqrt(sum/float64(len(x)))*math.Sqrt2/32768)
	if dbfs < -10.5 || dbfs > -9.5 {
		t.Fatalf("tone level %.2f dBFS, want −10", dbfs)
	}
}

func TestTonePaced(t *testing.T) {
	r := newRig(t)
	_, sid := r.m.NewStream(model.ModeTone, "")
	e := r.dial(sid)
	e.start(callA, "")
	tone := ToneFrame()
	var mu sync.Mutex
	got := 0
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			f, ok := e.readTimeout(500 * time.Millisecond) // no more frames: the source is idle
			if !ok {
				return
			}
			if f.Event == "media" && f.Payload == base64.StdEncoding.EncodeToString(tone[:]) {
				mu.Lock()
				got++
				mu.Unlock()
			}
		}
	}()
	for range 100 { // 2 s of 20 ms ticks
		r.clock.Add(20 * time.Millisecond)
		r.ticks <- r.clock.Now()
	}
	<-done
	mu.Lock()
	defer mu.Unlock()
	if got < 99 || got > 101 {
		t.Fatalf("%d tone frames in 2 s, want 100 ± 1", got)
	}
}

func TestToneCatchUpBounded(t *testing.T) {
	r := newRig(t)
	_, sid := r.m.NewStream(model.ModeTone, "")
	e := r.dial(sid)
	e.start(callA, "")
	if f := e.read(); f.Event != "media" {
		t.Fatalf("first frame %s", f.raw)
	}
	r.clock.Add(time.Second) // the ticker stalled for a second
	r.ticks <- r.clock.Now()
	n := 0
	for {
		if _, ok := e.readTimeout(200 * time.Millisecond); !ok {
			break
		}
		n++
	}
	if n != sourceLeadMax {
		t.Fatalf("caught up %d frames, want %d (100 ms)", n, sourceLeadMax)
	}
}

func TestClipPlaysThenMark(t *testing.T) {
	r := newRig(t)
	wav := pcmWAV(8000, 1, sine(8000, 440, 0.3, 560)) // 4 frames (the last padded)
	if _, err := r.clips.Add("hello", wav); err != nil {
		t.Fatal(err)
	}
	want, _ := r.clips.Frames("hello")
	_, sid := r.m.NewStream(model.ModeClip, "hello")
	e := r.dial(sid)
	e.start(callA, "")
	go func() {
		for range 10 {
			r.clock.Add(20 * time.Millisecond)
			r.ticks <- r.clock.Now()
		}
	}()
	for i := range want {
		f := e.read()
		if f.Event != "media" || !bytes.Equal(f.audio(t), want[i][:]) {
			t.Fatalf("frame %d: %s", i, f.raw)
		}
	}
	if f := e.read(); f.Event != "mark" || f.Name != "tp-clip-end-1" {
		t.Fatalf("after the clip: %s", f.raw)
	}
	if err := contract.ValidateFrame(contract.ConsumerToEdge, markFrame("tp-clip-end-1")); err != nil {
		t.Fatal(err)
	}
	if f, ok := e.readTimeout(100 * time.Millisecond); ok {
		t.Fatalf("frame after the clip ended: %s", f.raw)
	}
}

func TestModeChangeSendsClearFirst(t *testing.T) {
	r := newRig(t)
	_, sid := r.m.NewStream(model.ModeEcho, "")
	e := r.dial(sid)
	e.start(callA, "")
	r.waitCall(callA, "start", hasEvent("start"))
	if err := r.m.SetMode(callA, model.ModeTone, ""); err != nil {
		t.Fatal(err)
	}
	if f := e.read(); f.Event != "clear" {
		t.Fatalf("first frame after the mode change: %s", f.raw)
	}
	if err := contract.ValidateFrame(contract.ConsumerToEdge, clearFrame); err != nil {
		t.Fatal(err)
	}
	tone := ToneFrame()
	if f := e.read(); f.Event != "media" || !bytes.Equal(f.audio(t), tone[:]) {
		t.Fatalf("second frame: %s", f.raw)
	}
	v := r.waitCall(callA, "mode event", hasEvent("media.mode"))
	if v.Mode != model.ModeTone {
		t.Fatalf("mode %q", v.Mode)
	}
	if err := r.m.SetMode(callA, "loud", ""); err == nil {
		t.Fatal("unknown mode accepted")
	}
	if err := r.m.SetMode(callA, model.ModeClip, "missing"); !errors.Is(err, ErrUnknownClip) {
		t.Fatalf("missing clip: %v", err)
	}
	if err := r.m.SetMode("call_other", model.ModeEcho, ""); !errors.Is(err, ErrUnknownCall) {
		t.Fatalf("unknown call: %v", err)
	}
}

func TestMarkAndClear(t *testing.T) {
	r := newRig(t)
	_, sid := r.m.NewStream(model.ModeSilence, "")
	e := r.dial(sid)
	e.start(callA, "")
	r.waitCall(callA, "start", hasEvent("start"))
	for i, want := range []string{"tp-1", "tp-2"} {
		name, err := r.m.SendMark(callA)
		if err != nil || name != want {
			t.Fatalf("mark %d = %q %v", i, name, err)
		}
		if f := e.read(); f.Event != "mark" || f.Name != want {
			t.Fatalf("frame %s", f.raw)
		}
	}
	if err := r.m.SendClear(callA); err != nil {
		t.Fatal(err)
	}
	if f := e.read(); f.Event != "clear" {
		t.Fatalf("frame %s", f.raw)
	}
	if _, err := r.m.SendMark("call_none"); !errors.Is(err, ErrUnknownCall) {
		t.Fatalf("SendMark unknown call: %v", err)
	}
}

func TestReconnectReattaches(t *testing.T) {
	r := newRig(t)
	_, sid := r.m.NewStream(model.ModeEcho, "")
	e1 := r.dial(sid)
	e1.start(callA, "")
	e1.media(frameOf(1))
	e1.read()
	if err := r.m.SetMode(callA, model.ModeSilence, ""); err != nil {
		t.Fatal(err)
	}
	_ = e1.conn.Close(websocket.StatusGoingAway, "edge lost the socket")
	r.waitCall(callA, "close", hasEvent("close"))
	if _, ok := r.m.session(callA); !ok {
		t.Fatal("session ended at once without a stop")
	}
	e2 := r.dial(sid) // the same stream URL, as the edge redials (ADR 0027)
	e2.ts = 1000
	e2.start(callA, "str_01KBZ3VVYVHHHHHHHHHHHHHHH0")
	v := r.waitCall(callA, "second socket", func(v model.CallView, _ []model.Event) bool { return v.WS.Sockets == 2 })
	if v.WS.Resumed != 1 || v.WS.PreviousStreamID == "" || v.Mode != model.ModeSilence || v.WS.CloseCode != 1001 {
		t.Fatalf("after reconnect %+v mode %q", v.WS, v.Mode)
	}
	// The mode survived the reconnect: silence sends nothing back.
	e2.media(frameOf(2))
	if f, ok := e2.readTimeout(100 * time.Millisecond); ok {
		t.Fatalf("frame in silence mode: %s", f.raw)
	}
}

func TestLingerEndsSession(t *testing.T) {
	r := newRig(t)
	var fire func()
	r.m.o.AfterFunc = func(_ time.Duration, f func()) func() { fire = f; return func() {} }
	_, sid := r.m.NewStream(model.ModeEcho, "")
	e := r.dial(sid)
	e.start(callA, "")
	_ = e.conn.Close(websocket.StatusGoingAway, "")
	<-r.served
	if fire == nil {
		t.Fatal("no linger timer")
	}
	fire()
	if _, ok := r.m.session(callA); ok {
		t.Fatal("session kept after the linger time")
	}
}

func TestQueueDropCounted(t *testing.T) {
	q := newOutQueue(OutQueueFrames)
	drops := 0
	for i := range OutQueueFrames + 7 {
		if q.push(outFrame{b: []byte{byte(i)}, media: true}) {
			drops++
		}
	}
	if drops != 7 || q.dropped() != 7 || q.len() != OutQueueFrames {
		t.Fatalf("drops %d/%d, len %d", drops, q.dropped(), q.len())
	}
	if f := q.take(); f[0].b[0] != 7 {
		t.Fatalf("oldest kept frame %d, want 7", f[0].b[0])
	}
	// Through a session: frames queued while the writer is stuck are dropped and counted.
	m := NewSessions(Options{MediaURLPrefix: "wss://x/", Store: model.NewFakeStore()})
	cs := &callSession{m: m, callID: callA, mode: model.ModeEcho, ws: model.WSSummary{Counts: map[string]int{}}}
	cs.sock = &socket{q: newOutQueue(OutQueueFrames)}
	cs.mu.Lock()
	for range OutQueueFrames + 20 {
		cs.sendMediaLocked(frameOf(1))
	}
	cs.flushLocked()
	cs.mu.Unlock()
	v, _, _ := m.o.Store.Call(callA)
	if v.WS.Drops != 20 || v.WS.Counts["out:media"] != OutQueueFrames+20 {
		t.Fatalf("summary %+v", v.WS)
	}
}

// peer records what the media session sends to a browser.
type recPeer struct {
	mu     sync.Mutex
	pcm    [][]byte
	states []string
	closed int
}

func (p *recPeer) SendPCM(f []byte) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pcm = append(p.pcm, bytes.Clone(f))
	return true
}

func (p *recPeer) SendState(m model.MediaMode, ws string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.states = append(p.states, string(m)+"/"+ws)
}

func (p *recPeer) Close(code int, _ string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = code
}

func (p *recPeer) snapshot() ([][]byte, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][]byte(nil), p.pcm...), append([]string(nil), p.states...)
}

func TestBrowserRelay(t *testing.T) {
	r := newRig(t)
	_, sid := r.m.NewStream(model.ModeBrowser, "")
	first, second := &recPeer{}, &recPeer{}
	if _, err := r.m.AttachBrowser(callA, first); err != nil {
		t.Fatal(err)
	}
	detach, err := r.m.AttachBrowser(callA, second)
	if err != nil {
		t.Fatal(err)
	}
	if first.closed != 4000 {
		t.Fatalf("first browser closed with %d, want 4000", first.closed)
	}
	e := r.dial(sid)
	e.start(callA, "")
	r.waitCall(callA, "start", hasEvent("start"))

	// Edge audio → PCM to the browser.
	e.media(frameOf(0xD5 ^ 0x2A))
	deadline := time.Now().Add(5 * time.Second)
	for {
		pcm, _ := second.snapshot()
		if len(pcm) == 1 {
			want := make([]byte, PCMFrameBytes)
			ALawToPCM16(want, frameOf(0xD5^0x2A))
			if !bytes.Equal(pcm[0], want) {
				t.Fatal("PCM to the browser differs from the decoded A-law")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no PCM reached the browser")
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Browser PCM → A-law media frames to the edge.
	pcm := make([]byte, PCMFrameBytes)
	for i := 0; i < len(pcm); i += 2 {
		pcm[i], pcm[i+1] = byte(i), byte(i>>3)
	}
	if !r.m.BrowserPCM(callA, pcm) {
		t.Fatal("browser frame dropped")
	}
	if r.m.BrowserPCM(callA, pcm[:100]) {
		t.Fatal("short frame accepted")
	}
	f := e.read()
	want := make([]byte, FrameBytes)
	PCM16ToALaw(want, pcm)
	if f.Event != "media" || !bytes.Equal(f.audio(t), want) {
		t.Fatalf("frame to the edge %s", f.raw)
	}
	if err := contract.ValidateFrame(contract.ConsumerToEdge, f.raw); err != nil {
		t.Fatal(err)
	}
	// Talk is refused outside browser mode.
	if err := r.m.SetMode(callA, model.ModeSilence, ""); err != nil {
		t.Fatal(err)
	}
	if r.m.BrowserPCM(callA, pcm) {
		t.Fatal("browser audio relayed in silence mode")
	}
	e.frame("stop", map[string]any{"reason": "local_hangup"})
	deadline = time.Now().Add(5 * time.Second)
	for {
		_, states := second.snapshot()
		if len(states) > 0 && states[len(states)-1] == "silence/closed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("states %v", states)
		}
		time.Sleep(2 * time.Millisecond)
	}
	_, states := second.snapshot()
	if states[0] != "/closed" || states[1] != "browser/open" {
		t.Fatalf("states %v", states)
	}
	detach()
	if r.m.browser(callA) != nil {
		t.Fatal("browser still attached after detach")
	}
	for i := range MaxBrowsers {
		if _, err := r.m.AttachBrowser("call_"+string(rune('a'+i)), &recPeer{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.m.AttachBrowser("call_z", &recPeer{}); !errors.Is(err, ErrTooManyBrowsers) {
		t.Fatalf("browser beyond the limit: %v", err)
	}
}

func TestBrowserTalkDropsBeyondOneSecond(t *testing.T) {
	m := NewSessions(Options{MediaURLPrefix: "wss://x/", Store: model.NewFakeStore()})
	cs := &callSession{m: m, callID: callA, mode: model.ModeBrowser, ws: model.WSSummary{Counts: map[string]int{}}}
	cs.sock = &socket{q: newOutQueue(OutQueueFrames)}
	m.calls[callA] = cs
	pcm := make([]byte, PCMFrameBytes)
	ok := 0
	for range TalkQueueFrames + 10 {
		if m.BrowserPCM(callA, pcm) {
			ok++
		}
	}
	if ok != TalkQueueFrames || cs.ws.Drops != 10 {
		t.Fatalf("relayed %d, drops %d", ok, cs.ws.Drops)
	}
}

func TestCloseGoingAway(t *testing.T) {
	r := newRig(t)
	_, sid := r.m.NewStream(model.ModeSilence, "")
	e := r.dial(sid)
	e.start(callA, "")
	r.waitCall(callA, "start", hasEvent("start"))
	r.m.Close()
	_, _, err := e.conn.Read(ctxT(t))
	if websocket.CloseStatus(err) != websocket.StatusGoingAway {
		t.Fatalf("close status %v", err)
	}
}

// The stop frame may arrive after the hangup callback: its reason still reaches the final.
func TestStopAfterHangupFillsFinalStopReason(t *testing.T) {
	r := newRig(t)
	_, sid := r.m.NewStream(model.ModeSilence, "")
	e := r.dial(sid)
	e.start(callA, "")
	r.waitCall(callA, "start in summary", func(v model.CallView, _ []model.Event) bool { return v.WS.Sockets == 1 })
	r.store.UpdateCall(callA, func(c *model.CallView) { c.Final = &model.Final{Status: "completed", EndedBy: "remote"} })
	e.frame("stop", map[string]any{"reason": "remote_hangup"})
	v := r.waitCall(callA, "stop in summary", func(v model.CallView, _ []model.Event) bool { return v.WS.StopReason != "" })
	if v.Final == nil || v.Final.StopReason != "remote_hangup" {
		t.Fatalf("final %+v", v.Final)
	}
}

// A socket that reconnects just as the linger time runs out keeps a live session: the
// timer never ends the session the new socket attached to.
func TestLingerRaceKeepsReconnectedSession(t *testing.T) {
	r := newRig(t)
	var fire func()
	r.m.o.AfterFunc = func(_ time.Duration, f func()) func() { fire = f; return func() {} }
	p := pendingStream{mode: model.ModeSilence}
	for i := range 1000 {
		s1 := &socket{q: newOutQueue(OutQueueFrames)}
		cs, err := r.m.attach(callA, p, s1)
		if err != nil {
			t.Fatal(err)
		}
		cs.detach(s1, 1006, "")
		var wg sync.WaitGroup
		var cs2 *callSession
		s2 := &socket{q: newOutQueue(OutQueueFrames)}
		wg.Go(fire)
		wg.Go(func() { cs2, _ = r.m.attach(callA, p, s2) })
		wg.Wait()
		cur, ok := r.m.session(callA)
		cs2.mu.Lock()
		ended, sock := cs2.ended, cs2.sock
		cs2.mu.Unlock()
		if !ok || cur != cs2 || ended || sock != s2 {
			t.Fatalf("iteration %d: the reconnected socket's session was ended (in map %v, ended %v)", i, ok && cur == cs2, ended)
		}
		cs2.detach(s2, 1000, "")
		fire()
	}
}
