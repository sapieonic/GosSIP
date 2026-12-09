//go:build scenario

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// Bytes that tell the utterances apart at the trunk (A-law, none of them silence).
const (
	greetByte  = 0x2a
	answerByte = 0x3b
	byeByte    = 0x4c
	speechByte = 0x9b // the caller talking
)

// countByte counts payload bytes equal to b in captured RTP.
func countByte(pkts []simtrunk.RTPPacket, b byte) int {
	n := 0
	for _, p := range pkts {
		n += bytes.Count(p.Payload, []byte{b})
	}
	return n
}

// irregular returns chunk sizes between 40 and 3000 bytes, the way a TTS engine emits them.
func irregular(r *rand.Rand, mu *sync.Mutex) func() int {
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return 40 + r.IntN(2961)
	}
}

// voiceAgent is voice-core's AI pipeline for one inbound call.
type voiceAgent struct {
	sc      *scenario
	e       *edge
	s       *fakeconsumer.Stream
	callID  string
	what    string
	chunks  func() int
	record  bool
	queued  chan struct{} // closed once the second utterance is queued
	done    chan struct{} // closed once the last mark came back
	marks   []fakeconsumer.Frame
	bargeAt time.Time
}

func (a *voiceAgent) waitMark(ctx context.Context, name string) (fakeconsumer.Frame, error) {
	f, err := a.s.WaitFrame(ctx, fakeconsumer.IsMark(name))
	if err == nil {
		a.marks = append(a.marks, f)
	}
	return f, err
}

// run greets, records on demand, asks a question that the caller interrupts (clear), and
// says goodbye.
func (a *voiceAgent) run(ctx context.Context) {
	defer close(a.done)
	sc, s := a.sc, a.s
	if _, err := s.WaitFrame(ctx, fakeconsumer.IsEvent("start")); !sc.check(err == nil, "%s: no start: %v", a.what, err) {
		return
	}
	// 1. Greeting, 2 s in irregular chunks paced 1 s ahead, then a mark.
	t0 := time.Now()
	if _, err := paceAudio(ctx, s, bytes.Repeat([]byte{greetByte}, 16000), a.chunks, time.Second); err != nil {
		sc.check(false, "%s: greeting: %v", a.what, err)
		return
	}
	_ = s.SendMark(ctx, "greeting")
	f, err := a.waitMark(ctx, "greeting")
	if !sc.check(err == nil && !f.Cleared, "%s: greeting mark %v cleared=%v", a.what, err, f.Cleared) {
		return
	}
	played := f.ReceivedAt.Sub(t0)
	sc.observe("greeting(2s) mark echo", played)
	sc.check(played >= 1900*time.Millisecond && played < 3500*time.Millisecond, "%s: 2 s greeting echoed after %s", a.what, played)

	// 2. Recording on demand, from here on.
	if a.record {
		code, body, err := a.e.voiceCtl.Do(ctx, http.MethodPost, "/v1/calls/"+a.callID+"/recording", nil, nil)
		sc.check(err == nil && code == http.StatusAccepted, "%s: POST recording %v %d %s", a.what, err, code, body)
	}

	// 3. A question: 1.8 s queued at once with two marks; the caller barges in.
	q := bytes.Repeat([]byte{answerByte}, 8000)
	for _, step := range []func() error{
		func() error { return s.SendMedia(ctx, q[:4000]) },
		func() error { return s.SendMedia(ctx, q[4000:]) },
		func() error { return s.SendMark(ctx, "q1") },
		func() error { return s.SendMedia(ctx, bytes.Repeat([]byte{answerByte}, 6400)) },
		func() error { return s.SendMark(ctx, "q2") },
	} {
		if err := step(); !sc.check(err == nil, "%s: queueing the question: %v", a.what, err) {
			return
		}
	}
	queuedAt := time.Now()
	close(a.queued)
	// Barge-in detection: a DTMF digit or caller speech on the stream after the question.
	f, err = s.WaitFrame(ctx, func(f fakeconsumer.Frame) bool {
		return f.ReceivedAt.After(queuedAt) &&
			(f.Event == "dtmf" || (f.Event == "media" && bytes.Count(f.Audio, []byte{speechByte}) > 80))
	})
	if !sc.check(err == nil, "%s: no barge-in detected: %v", a.what, err) {
		return
	}
	a.bargeAt = time.Now()
	sc.observe("barge-in detect (after queue)", a.bargeAt.Sub(queuedAt))
	if err := s.SendClear(ctx); !sc.check(err == nil, "%s: clear: %v", a.what, err) {
		return
	}
	for _, name := range []string{"q1", "q2"} {
		f, err := a.waitMark(ctx, name)
		if sc.check(err == nil && f.Cleared, "%s: mark %s %v cleared=%v", a.what, name, err, f.Cleared) {
			sc.observe("clear→cleared mark echo", f.ReceivedAt.Sub(a.bargeAt))
		}
	}

	// 4. Goodbye.
	if _, err := paceAudio(ctx, s, bytes.Repeat([]byte{byeByte}, 4800), a.chunks, time.Second); err != nil {
		sc.check(false, "%s: goodbye: %v", a.what, err)
		return
	}
	_ = s.SendMark(ctx, "bye")
	f, err = a.waitMark(ctx, "bye")
	sc.check(err == nil && !f.Cleared, "%s: bye mark %v cleared=%v", a.what, err, f.Cleared)
}

// TestScenarioVoiceCoreAI: callers ring voice-core's DIDs; voice-core answers with a stream
// and runs an AI conversation: TTS in irregular chunks, marks as checkpoints, the caller
// barges in (DTMF on half the calls, speech on the others) and voice-core sends clear,
// recording is switched on mid-call on half the calls, and each call ends with the
// caller's BYE. Mark echoes must come back in order with exact cleared flags, the trunk
// must hear every byte of the greeting and goodbye but only the start of the interrupted
// question, and the recordings must land in voice-core's bucket after inbound-status.
func TestScenarioVoiceCoreAI(t *testing.T) {
	sc := newScenario(t)
	const calls = 8
	seed := uint64(time.Now().UnixNano())
	r, rmu := rand.New(rand.NewPCG(seed, 7)), &sync.Mutex{}
	sc.note("seed %d", seed)

	e := newEdge(t, edgeConfig{rtpPorts: scenarioPorts(), voiceMax: 20})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.5", DisableTCP: true})
	e.putTrunk(e.voiceCtl, "carrier", trunkSpec(tr, "udp"))
	dids := []string{"+918000100001", "+918000100002"}
	for _, d := range dids {
		url := e.voice.OfferURLFor("ai")
		sc.must(putDID(t, e.voiceCtl, d, api.DidPutRequest{TrunkId: "carrier", OfferUrl: &url}) == http.StatusCreated, "PUT DID %s", d)
	}
	e.voice.SetOfferPolicyFor("ai", e.voice.Stream(fakeconsumer.StreamOptions{MaxDurationS: 600}))
	target := e.app.SIPAddr(sip.UDP).String()

	var wg sync.WaitGroup
	for i := range calls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(time.Duration(i) * 250 * time.Millisecond)
			runAICall(t, sc, e, tr, target, i, dids[i%2], irregular(r, rmu))
		}()
	}
	wg.Wait()
	sc.calls.Add(calls)

	sc.settled(e)
	ends := sc.exactlyOneEnding(e.voice)
	sc.check(len(ends) == calls, "%d calls ended, want %d", len(ends), calls)
	recorded := 0
	for i := range calls {
		if i%2 == 0 {
			recorded++
		}
	}
	m := e.metrics(t)
	sc.callbacksConsistent(e, e.voice, "inbound-status", "recording")
	sc.check(countEvents(e.voice, "recording") == recorded, "recording callbacks %d, want %d", countEvents(e.voice, "recording"), recorded)
	sc.check(int(metricSum(m, "sip_invites_total", `consumer="voice-core"`, `direction="inbound"`)) == calls,
		"sip_invites_total inbound = %v", metricSum(m, "sip_invites_total", `consumer="voice-core"`, `direction="inbound"`))
	sc.check(int(metricSum(m, "sip_recording_uploads_total", `consumer="voice-core"`)) == recorded,
		"sip_recording_uploads_total = %v", metricSum(m, "sip_recording_uploads_total", `consumer="voice-core"`))
	sc.check(e.store.Len() == recorded, "store holds %d recordings, want %d", e.store.Len(), recorded)
	sc.check(metricSum(m, "sip_media_ws_dropped_frames_total") == 0, "media frames dropped: %v", metricSum(m, "sip_media_ws_dropped_frames_total"))
	sc.check(len(e.agency.Events("")) == 0, "agency got callbacks: %v", e.agency.EventNames(""))
}

func runAICall(t *testing.T, sc *scenario, e *edge, tr *simtrunk.Trunk, target string, i int, did string, chunks func() int) {
	what := fmt.Sprintf("AI call %d", i)
	dtmf := i%2 == 1
	silence := []byte{fakeconsumer.SilenceByte}
	ctx := ctxT(t, 60*time.Second)
	c, err := tr.Dial(ctx, simtrunk.DialOptions{
		Target: target, To: did, From: fmt.Sprintf("+9198765%05d", i),
		Script: simtrunk.Script{Media: simtrunk.Media{Mode: simtrunk.MediaPattern, Pattern: silence, Capture: 3000}},
	})
	if !sc.check(err == nil, "%s: dial: %v", what, err) {
		return
	}
	offer, err := e.voice.WaitOffer(ctx, func(ev fakeconsumer.Event) bool { return ev.String("sip_call_id") == c.ID })
	if !sc.check(err == nil, "%s: no offer: %v", what, err) {
		return
	}
	s, err := e.voice.WaitStream(ctx, offer.CallID)
	if !sc.check(err == nil, "%s: no stream: %v", what, err) {
		return
	}
	if st, err := c.WaitState(ctx, func(s simtrunk.CallState) bool { return s.Answered }); err == nil {
		for _, m := range c.Messages() {
			if m.Dir == simtrunk.DirOut && m.Method() == "INVITE" && m.Request() != nil {
				sc.observe("inbound INVITE→200", st.AnsweredAt.Sub(m.Time))
				break
			}
		}
	}
	if f, err := s.WaitFrame(ctx, fakeconsumer.IsEvent("start")); err == nil {
		sc.observe("offer→WS start", f.ReceivedAt.Sub(offer.ReceivedAt))
	}
	a := &voiceAgent{sc: sc, e: e, s: s, callID: offer.CallID, what: what, chunks: chunks, record: i%2 == 0,
		queued: make(chan struct{}), done: make(chan struct{})}
	go a.run(ctx)

	// The caller interrupts 300 ms into the question.
	select {
	case <-a.queued:
		time.Sleep(300 * time.Millisecond)
		if dtmf {
			sc.check(c.SendDTMF("5", 100*time.Millisecond) == nil, "%s: DTMF", what)
		} else {
			sc.check(c.SetPattern([]byte{speechByte}) == nil, "%s: speech", what)
			time.Sleep(600 * time.Millisecond)
			sc.check(c.SetPattern(silence) == nil, "%s: silence", what)
		}
	case <-a.done:
	}
	<-a.done
	// The caller hears the goodbye out (the echo goes out with its last frame), then hangs up.
	_ = c.Wait(ctxT(t, 2*time.Second), func() bool {
		_, pkts := c.RTP()
		return countByte(pkts, byeByte) >= 4800
	})
	sc.check(c.Bye(ctx, 16) == nil, "%s: caller BYE", what)

	ev, err := e.voice.WaitEvent(ctx, offer.CallID, "inbound-status")
	if !sc.check(err == nil, "%s: no inbound-status: %v", what, err) {
		return
	}
	sc.checkEnding(what, ev, outcome{status: "completed", endedBy: "remote", answered: true, sip: -1, q850: 16})
	sc.checkStop(what, e.voice, offer.CallID, "remote_hangup")
	sc.check(ev.String("did") == did, "%s: did %s", what, ev.String("did"))

	// Mark echoes: exactly these, in this order, with these cleared flags.
	var got []string
	for _, f := range s.Frames() {
		if f.Event == "mark" {
			got = append(got, fmt.Sprintf("%s:%v", f.Name, f.Cleared))
		}
	}
	sc.check(fmt.Sprint(got) == "[greeting:false q1:true q2:true bye:false]", "%s: mark echoes %v", what, got)
	sc.check(s.Count("media") > 100, "%s: only %d caller media frames", what, s.Count("media"))
	if dtmf {
		n := 0
		for _, f := range s.Frames() {
			if f.Event == "dtmf" {
				n++
				sc.check(f.Digit == "5", "%s: dtmf %q", what, f.Digit)
			}
		}
		sc.check(n == 1, "%s: %d dtmf frames, want 1", what, n)
	}

	// What the caller heard: all of the greeting and goodbye, only the start of the question.
	_, pkts := c.RTP()
	sc.check(countByte(pkts, greetByte) == 16000, "%s: caller heard %d greeting bytes, want 16000", what, countByte(pkts, greetByte))
	sc.check(countByte(pkts, byeByte) == 4800, "%s: caller heard %d goodbye bytes, want 4800", what, countByte(pkts, byeByte))
	q := countByte(pkts, answerByte)
	sc.observe("question heard before clear", time.Duration(q/8)*time.Millisecond)
	sc.check(q > 0 && q < 8000, "%s: caller heard %d bytes of the 14400-byte question (cleared before the first mark)", what, q)

	if a.record {
		rec, err := e.voice.WaitEvent(ctxT(t, 20*time.Second), offer.CallID, "recording")
		if !sc.check(err == nil, "%s: no recording callback: %v", what, err) {
			return
		}
		sc.check(rec.Sequence == ev.Sequence+1, "%s: recording sequence %d after inbound-status %d", what, rec.Sequence, ev.Sequence)
		rf, _ := rec.Fields["recording"].(map[string]any)
		key, _ := rf["key"].(string)
		obj, ok := e.store.Get(recording.Location{Bucket: "voice-core-recordings", Region: "ap-south-1", Key: key})
		if sc.check(ok && rf["status"] == "uploaded", "%s: recording %s", what, rec.Body) {
			w, err := recording.ParseWAV(bytes.NewReader(obj.Body))
			if sc.check(err == nil, "%s: WAV: %v", what, err) {
				talk, _ := ev.Int("talk_ms")
				dur := int64(len(w.Trunk) / 8)
				// Recording started once the 2 s greeting had played.
				sc.check(dur > talk-2400 && dur < talk-1800, "%s: recording %d ms of a %d ms call", what, dur, talk)
			}
		}
	} else {
		sc.check(ev.Fields["recording_pending"] == false, "%s: recording_pending on an unrecorded call", what)
	}
}
