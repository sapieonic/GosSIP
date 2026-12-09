//go:build scenario

package e2e

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"net/http"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// promptAudio is an announcement of n bytes whose bytes run through 200 non-silence A-law
// values, so the bytes heard at the trunk can be compared with the prompt one by one.
func promptAudio(n int) []byte {
	var vals []byte
	for v := 0; v < 256 && len(vals) < 200; v++ {
		if b := byte(v); b != 0xD5 && b != 0x55 && b != 0xD4 && b != 0x54 {
			vals = append(vals, b)
		}
	}
	out := make([]byte, n)
	for i := range out {
		out[i] = vals[(i/7)%len(vals)]
	}
	return out
}

// heardPrompt rebuilds what the trunk heard of a prompt: captured payloads in RTP sequence
// order with silence frames dropped, and the arrival times of the first and last prompt
// packets.
func heardPrompt(pkts []simtrunk.RTPPacket) (audio []byte, first, last time.Time) {
	sort.SliceStable(pkts, func(i, j int) bool {
		return int16(pkts[i].Header.SequenceNumber-pkts[j].Header.SequenceNumber) < 0
	})
	for _, p := range pkts {
		if p.Header.PayloadType != 8 {
			continue
		}
		var b []byte
		for _, x := range p.Payload {
			if x != 0xD5 && x != 0x55 && x != 0xD4 && x != 0x54 {
				b = append(b, x)
			}
		}
		if len(b) == 0 {
			continue
		}
		if first.IsZero() {
			first = p.Time
		}
		last = p.Time
		audio = append(audio, b...)
	}
	return audio, first, last
}

// TestScenarioAnnouncements: voice-core places announcement calls. On answer it plays a
// fixed prompt (1.5 to 5 s) in irregular chunks, staying at most 1.5 s ahead of real time,
// then sends a mark and hangs up (DELETE) when the mark comes back. The trunk must hear the
// whole prompt, byte for byte and in order, over about the prompt's length; the mark must
// come back after about the prompt's length. One misbehaving announcer pushes a 4 s prompt
// at once: the contract says the edge keeps the newest 2 s, and the drops are counted.
func TestScenarioAnnouncements(t *testing.T) {
	sc := newScenario(t)
	const calls = 24
	seed := uint64(time.Now().UnixNano())
	r, rmu := rand.New(rand.NewPCG(seed, 3)), &sync.Mutex{}
	sc.note("seed %d", seed)

	e := newEdge(t, edgeConfig{rtpPorts: scenarioPorts(), agencyMax: 20, voiceMax: 40, globalChannels: 60})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.6", DisableTCP: true})
	spec := trunkSpec(tr, "udp")
	spec.Cps = 10
	e.putTrunk(e.voiceCtl, "announce", spec)

	var wg sync.WaitGroup
	for i := range calls {
		rmu.Lock()
		promptMs := 1500 + r.IntN(3501)
		ring := ms(r, 100, 1500)
		rmu.Unlock()
		n := fmt.Sprintf("+91991%07d", i+1)
		s := simtrunk.Script{Provisionals: []simtrunk.Provisional{{Code: 183}, {Code: 180}},
			Final: simtrunk.Final{Code: 200, After: ring},
			Media: simtrunk.Media{Mode: simtrunk.MediaPattern, Pattern: []byte{fakeconsumer.SilenceByte}, Capture: 1000}}
		tr.SetScript(n, s)
		wg.Add(1)
		go func() {
			defer wg.Done()
			runAnnouncement(t, sc, e, tr, i, n, promptAudio(promptMs*8), irregular(r, rmu))
		}()
		time.Sleep(100 * time.Millisecond)
	}
	wg.Wait()

	// The misbehaving announcer: 4 s pushed at once.
	n := "+919919999999"
	tr.SetScript(n, simtrunk.Script{Final: simtrunk.Final{Code: 200},
		Media: simtrunk.Media{Mode: simtrunk.MediaPattern, Pattern: []byte{fakeconsumer.SilenceByte}, Capture: 1000}})
	before := metricSum(e.metrics(t), "sip_media_ws_dropped_frames_total", `consumer="voice-core"`, `direction="to_trunk"`)
	c := mustDial(t, e.voiceCtl, dialReq(e.voice, "announce", n, n))
	st, err := e.voice.WaitStream(ctxT(t, 10*time.Second), n)
	sc.must(err == nil, "burst announcer: no stream: %v", err)
	_, err = st.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("start"))
	sc.must(err == nil, "burst announcer: no start: %v", err)
	prompt := promptAudio(32000)
	for off := 0; off < len(prompt); off += 4000 {
		sc.must(st.SendMedia(ctxT(t, 5*time.Second), prompt[off:off+4000]) == nil, "burst send")
	}
	sc.must(st.SendMark(ctxT(t, 5*time.Second), "end") == nil, "burst mark")
	_, err = st.WaitFrame(ctxT(t, 10*time.Second), fakeconsumer.IsMark("end"))
	sc.check(err == nil, "burst announcer: mark not echoed: %v", err)
	time.Sleep(100 * time.Millisecond)
	_, _ = e.voiceCtl.Hangup(ctxT(t, 5*time.Second), c.Id)
	ev := hangup(t, e.voice, c.Id, "completed", "", "local")
	_ = ev
	dropped := metricSum(e.metrics(t), "sip_media_ws_dropped_frames_total", `consumer="voice-core"`, `direction="to_trunk"`) - before
	_, pkts := waitCall(t, tr, n).RTP()
	heard, _, _ := heardPrompt(pkts)
	sc.note("burst announcer: pushed 4000 ms, heard %d ms, %v frames counted dropped", len(heard)/8, dropped)
	sc.check(dropped > 0, "4 s pushed at once: no to_trunk drop counted")
	sc.check(len(heard) >= 15000 && len(heard) <= 17600, "4 s pushed at once: trunk heard %d ms, want the newest ~2 s", len(heard)/8)
	// What was heard is the newest audio, after at most the frames already playing when the
	// rest of the burst arrived.
	suffix := commonSuffix(heard, prompt)
	head := heard[:len(heard)-suffix]
	sc.check(suffix >= 15000 && len(head) <= 2*160 && bytes.Contains(prompt[:len(prompt)-suffix], head),
		"4 s pushed at once: heard %d bytes = %d (%x) + %d from the end of the prompt", len(heard), len(head), head, suffix)
	sc.calls.Add(calls + 1)

	sc.settled(e)
	ends := sc.exactlyOneEnding(e.voice)
	sc.check(len(ends) == calls+1, "%d calls ended, want %d", len(ends), calls+1)
	m := e.metrics(t)
	sc.callbacksConsistent(e, e.voice, "ringing", "answer", "hangup")
	sc.check(int(metricSum(m, "sip_invites_total", `consumer="voice-core"`, `result="answered"`)) == calls+1,
		"sip_invites_total{answered} = %v", metricSum(m, "sip_invites_total", `consumer="voice-core"`, `result="answered"`))
	sc.check(metricSum(m, "sip_media_ws_dropped_frames_total", `direction="to_consumer"`) == 0, "frames to the consumer dropped")
}

func runAnnouncement(t *testing.T, sc *scenario, e *edge, tr *simtrunk.Trunk, i int, n string, prompt []byte, chunks func() int) {
	what := fmt.Sprintf("announcement %d (%d ms)", i, len(prompt)/8)
	r := dial(t, e.voiceCtl, dialReq(e.voice, "announce", n, n), "")
	if !sc.check(r.status == http.StatusCreated, "%s: dial %d %s", what, r.status, r.body) {
		return
	}
	ctx := ctxT(t, 60*time.Second)
	s, err := e.voice.WaitStream(ctx, n)
	if !sc.check(err == nil, "%s: no stream: %v", what, err) {
		return
	}
	if _, err := s.WaitFrame(ctx, fakeconsumer.IsEvent("start")); !sc.check(err == nil, "%s: no start: %v", what, err) {
		return
	}
	t0 := time.Now()
	sent, err := paceAudio(ctx, s, prompt, chunks, 1500*time.Millisecond)
	if !sc.check(err == nil && sent == len(prompt), "%s: sent %d of %d: %v", what, sent, len(prompt), err) {
		return
	}
	_ = s.SendMark(ctx, "prompt-end")
	f, err := s.WaitFrame(ctx, fakeconsumer.IsMark("prompt-end"))
	if !sc.check(err == nil && !f.Cleared, "%s: mark %v cleared=%v", what, err, f.Cleared) {
		return
	}
	echo := f.ReceivedAt.Sub(t0)
	want := time.Duration(len(prompt)/8) * time.Millisecond
	sc.observe("mark echo − prompt length", echo-want)
	sc.check(echo >= want-40*time.Millisecond && echo <= want+400*time.Millisecond, "%s: mark echoed after %s", what, echo)
	hr, err := e.voiceCtl.Hangup(ctx, r.call.Id)
	sc.check(err == nil && hr.StatusCode() == http.StatusAccepted, "%s: DELETE %v", what, err)
	ev, err := e.voice.WaitHangup(ctx, r.call.Id)
	if !sc.check(err == nil, "%s: no hangup: %v", what, err) {
		return
	}
	sc.checkEnding(what, ev, outcome{status: "completed", endedBy: "local", answered: true, sip: -1, q850: -1})
	sc.checkStop(what, e.voice, r.call.Id, "consumer_hangup")

	call := waitCall(t, tr, n)
	if _, err := call.WaitEnded(ctx); !sc.check(err == nil, "%s: trunk call not ended: %v", what, err) {
		return
	}
	_, pkts := call.RTP()
	heard, first, last := heardPrompt(pkts)
	sc.check(bytes.Equal(heard, prompt), "%s: trunk heard %d bytes, prompt %d (equal prefix %d)", what, len(heard), len(prompt), commonPrefix(heard, prompt))
	span := last.Sub(first) + 20*time.Millisecond
	sc.observe("prompt span at trunk − length", span-want)
	sc.check(span >= want-60*time.Millisecond && span <= want+200*time.Millisecond, "%s: prompt played over %s", what, span)
	st := call.State()
	sc.check(!st.EndedAt.Before(last), "%s: BYE before the last prompt packet", what)
}

func commonPrefix(a, b []byte) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

func commonSuffix(a, b []byte) int {
	n := 0
	for n < len(a) && n < len(b) && a[len(a)-1-n] == b[len(b)-1-n] {
		n++
	}
	return n
}
