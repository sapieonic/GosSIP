//go:build scenario

package e2e

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// consumerBrain is the part of a consumer that keeps the edge's in-memory tables in step
// the way the consumer guide asks for (§5), without polling: it pushes its trunks and DIDs
// when it starts, and again when an edge-started callback arrives and GET /v1/health
// confirms a boot id it has not pushed to.
type consumerBrain struct {
	sc     *scenario
	name   string
	fc     *fakeconsumer.Consumer
	ctl    atomic.Pointer[fakeconsumer.Control]
	trunks map[string]api.TrunkPutRequest
	dids   map[string]api.DidPutRequest

	mu      sync.Mutex
	gate    chan struct{} // closed when the brain may act
	bootID  string
	pushes  int
	pushed  chan string // boot ids pushed to
	stopped chan struct{}
}

func (b *consumerBrain) run(ctx context.Context) {
	defer close(b.stopped)
	for ctx.Err() == nil {
		b.mu.Lock()
		gate := b.gate
		b.mu.Unlock()
		select {
		case <-gate:
		case <-ctx.Done():
			return
		}
		told := len(b.fc.EdgeStarts()) // before the check: an event after it means check again
		confirmed := false
		ctl := b.ctl.Load()
		if res, err := ctl.Health(ctx); err == nil && res.JSON200 != nil {
			boot := res.JSON200.BootId
			b.mu.Lock()
			changed := boot != b.bootID
			b.mu.Unlock()
			confirmed = !changed
			if changed && b.push(ctx, ctl) {
				b.mu.Lock()
				b.bootID = boot
				b.pushes++
				b.mu.Unlock()
				b.pushed <- boot
				confirmed = true
			}
		}
		// Retry a check or push that failed; otherwise sleep until the edge announces a start.
		for first := true; ctx.Err() == nil && (first || confirmed && len(b.fc.EdgeStarts()) == told); first = false {
			select {
			case <-ctx.Done():
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
}

func (b *consumerBrain) push(ctx context.Context, ctl *fakeconsumer.Control) bool {
	for id, spec := range b.trunks {
		res, err := ctl.PutTrunk(ctx, id, spec)
		if err != nil || (res.StatusCode() != http.StatusCreated && res.StatusCode() != http.StatusOK) {
			return false
		}
	}
	for n, d := range b.dids {
		res, err := ctl.PutDID(ctx, n, d)
		if err != nil || (res.StatusCode() != http.StatusCreated && res.StatusCode() != http.StatusOK) {
			return false
		}
	}
	return true
}

// hold stops the brain until the returned release is called.
func (b *consumerBrain) hold() (release func()) {
	g := make(chan struct{})
	b.mu.Lock()
	b.gate = g
	b.mu.Unlock()
	return func() { close(g) }
}

func (b *consumerBrain) pushCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pushes
}

func newBrain(sc *scenario, fc *fakeconsumer.Consumer, ctl *fakeconsumer.Control) *consumerBrain {
	b := &consumerBrain{sc: sc, name: fc.ID(), fc: fc, trunks: map[string]api.TrunkPutRequest{}, dids: map[string]api.DidPutRequest{},
		pushed: make(chan string, 4), stopped: make(chan struct{}), gate: make(chan struct{})}
	close(b.gate)
	b.ctl.Store(ctl)
	return b
}

// TestScenarioEdgeRestart: the edge restarts in the middle of the day. Before the restart,
// recorded calls finish while the object store is failing (recordings stay in the spool),
// and Agency's callback endpoint is down, so the last calls' callbacks sit in the
// callback outbox (a MemoryStore standing in for a durable one). After the restart both
// consumers are told by the edge-started callback and re-push their trunks and DIDs, the
// spool is uploaded with recording callbacks in sequence after each hangup, the outbox is
// delivered with the event ids first attempted before the restart, and new calls work.
func TestScenarioEdgeRestart(t *testing.T) {
	sc := newScenario(t)
	spool := t.TempDir()
	outbox := callbacks.NewMemoryStore()
	broken := recording.NewMemStore()
	broken.FailWith(func(recording.Object) error { return errors.New("s3: 503 SlowDown") })
	agency, voice := newConsumer(t, agencyID), newConsumer(t, voiceID)
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.4", DisableTCP: true})
	tr.SetDefaultScript(answered(100*time.Millisecond, 800*time.Millisecond))
	did := "+918000400001"

	e1 := newEdge(t, edgeConfig{rtpPorts: scenarioPorts(), spoolDir: spool, store: broken, agency: agency, voice: voice,
		callbackStore: outbox, callbackFlush: time.Second})
	ag := newBrain(sc, agency, e1.agencyCtl)
	ag.trunks["sim"] = trunkSpec(tr, "udp")
	vc := newBrain(sc, voice, e1.voiceCtl)
	vc.trunks["carrier"] = trunkSpec(tr, "udp")
	url := voice.OfferURLFor("restart")
	vc.dids[did] = api.DidPutRequest{TrunkId: "carrier", OfferUrl: &url}
	voice.SetOfferPolicyFor("restart", voice.Stream(fakeconsumer.StreamOptions{}))
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go ag.run(ctx)
	go vc.run(ctx)
	for _, b := range []*consumerBrain{ag, vc} {
		select {
		case <-b.pushed:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s never pushed its tables", b.name)
		}
	}

	num := 0
	call := func(e *edge, record bool) string {
		num++
		n := fmt.Sprintf("+91996%07d", num)
		req := dialReq(agency, "sim", n, n)
		req.Record = ptr(record)
		return mustDial(t, e.agencyCtl, req).Id
	}
	inbound := func(e *edge) string {
		c, err := tr.Dial(ctxT(t, 10*time.Second), simtrunk.DialOptions{Target: e.app.SIPAddr(sip.UDP).String(), To: did,
			Script: simtrunk.Script{ByeAfter: 800 * time.Millisecond, ByeQ850: 16}})
		sc.must(err == nil, "inbound dial: %v", err)
		st, err := c.WaitEnded(ctxT(t, 10*time.Second))
		sc.check(err == nil && st.Answered, "inbound call not answered: %v %d", err, st.FinalCode)
		ev, err := voice.WaitOffer(ctxT(t, 5*time.Second), func(ev fakeconsumer.Event) bool { return ev.String("sip_call_id") == c.ID })
		sc.must(err == nil, "no offer: %v", err)
		return ev.CallID
	}

	// Before the restart: recorded calls whose uploads fail.
	var recorded, delivered, pending []string
	for range 4 {
		id := call(e1, true)
		recorded = append(recorded, id)
		delivered = append(delivered, id)
	}
	voiceCalls := []string{inbound(e1)}
	for _, id := range delivered {
		hangup(t, agency, id, "completed", "", "remote")
	}
	eventually(t, 10*time.Second, "failed uploads", func() bool { return broken.Puts() >= 4 })
	// Agency's endpoint goes down; three calls (one recorded) end with their callbacks
	// stuck in the outbox.
	agency.SetCallbackOutage(http.StatusServiceUnavailable)
	for i := range 3 {
		id := call(e1, i == 0)
		pending = append(pending, id)
		if i == 0 {
			recorded = append(recorded, id)
		}
	}
	for _, id := range pending {
		eventually(t, 10*time.Second, "call "+id+" ended", func() bool {
			_, v := getCall(t, e1.agencyCtl, id)
			return v != nil && v.State == "ended"
		})
	}
	// Each call's events wait behind its failing first one; all of them are in the outbox.
	eventually(t, 10*time.Second, "pending callbacks in the outbox", func() bool { return outbox.Len() >= 3*3 })
	sc.settled(e1)
	boot1 := e1.app.BootID()
	e1.stop()
	sc.check(outbox.Len() == 3*3, "outbox holds %d events after stop, want the 9 call callbacks of 3 calls", outbox.Len())
	sc.note("outbox after the first edge stopped: %d events; spool kept %d recordings", outbox.Len(), len(recorded))
	saved, err := outbox.Load(context.Background())
	sc.must(err == nil, "outbox load: %v", err)
	inOutbox := map[string]bool{}
	for _, p := range saved {
		inOutbox[p.EventID] = true
	}
	for _, id := range pending {
		sc.check(len(agency.Events(id)) == 0, "call %s: events accepted during the outage: %v", id, agency.EventNames(id))
	}
	agency.EndCallbackOutage()

	// The restart. The brains are held until the new edge's empty tables are checked.
	holdA, holdV := ag.hold(), vc.hold()
	store2 := recording.NewMemStore()
	restartAt := time.Now()
	e2 := newEdge(t, edgeConfig{rtpPorts: scenarioPorts(), spoolDir: spool, store: store2, agency: agency, voice: voice,
		callbackStore: outbox})
	sc.check(e2.app.BootID() != boot1, "same boot id after the restart")
	ag.ctl.Store(e2.agencyCtl)
	vc.ctl.Store(e2.voiceCtl)
	r := dial(t, e2.agencyCtl, dialReq(agency, "sim", "+919969999999", "x"), "")
	if er := expectError(t, r, http.StatusNotFound, "not_found"); er.Details["resource"] != "trunk" {
		sc.check(false, "dial before re-push: %v", er.Details)
	}
	if res, err := e2.voiceCtl.GetDID(context.Background(), did); err == nil {
		sc.check(res.StatusCode() == http.StatusNotFound, "DID %s exists before re-push: %d", did, res.StatusCode())
	}
	holdA()
	holdV()
	for _, b := range []*consumerBrain{ag, vc} {
		select {
		case boot := <-b.pushed:
			sc.check(boot == e2.app.BootID(), "%s pushed to %s", b.name, boot)
			sc.observe("restart → re-push ("+b.name+")", time.Since(restartAt))
		case <-time.After(5 * time.Second):
			t.Fatalf("%s never re-pushed after the restart", b.name)
		}
	}

	// The outbox is delivered with the event ids attempted before the restart.
	for _, id := range pending {
		evs, err := agency.WaitEvents(ctxT(t, 20*time.Second), id, 3)
		if !sc.check(err == nil, "call %s: restored callbacks %v: %v", id, agency.EventNames(id), err) {
			continue
		}
		sc.check(fmt.Sprint(names(evs[:3])) == "[ringing answer hangup]", "call %s: %v", id, names(evs))
		for _, ev := range evs[:3] {
			sc.check(inOutbox[ev.EventID], "call %s: %s event id %s is not the one saved before the restart", id, ev.Event, ev.EventID)
		}
		sc.checkEnding("restored "+id, evs[2], outcome{status: "completed", endedBy: "remote", answered: true, sip: -1})
	}
	// The spool is uploaded and each recording callback follows its hangup.
	for _, id := range recorded {
		rec, err := agency.WaitEvent(ctxT(t, 30*time.Second), id, "recording")
		if !sc.check(err == nil, "call %s: no recording callback: %v", id, err) {
			continue
		}
		h, _ := agency.WaitHangup(ctxT(t, time.Second), id)
		sc.check(rec.Sequence == h.Sequence+1, "call %s: recording seq %d after hangup %d", id, rec.Sequence, h.Sequence)
		rf, _ := rec.Fields["recording"].(map[string]any)
		sc.check(rf["status"] == "uploaded", "call %s: recording %s", id, rec.Body)
	}
	sc.check(store2.Len() == len(recorded), "new store holds %d recordings, want %d", store2.Len(), len(recorded))
	eventually(t, 10*time.Second, "outbox drained", func() bool { return outbox.Len() == 0 })

	// Life goes on after the re-push.
	var after []string
	for range 3 {
		after = append(after, call(e2, false))
	}
	voiceCalls = append(voiceCalls, inbound(e2))
	for _, id := range after {
		hangup(t, agency, id, "completed", "", "remote")
	}
	stop()
	<-ag.stopped
	<-vc.stopped
	sc.check(ag.pushCount() == 2 && vc.pushCount() == 2, "pushes agency %d voice-core %d, want 2 each", ag.pushCount(), vc.pushCount())
	sc.calls.Add(int64(len(delivered) + len(pending) + len(after) + len(voiceCalls)))

	// One edge-started callback per consumer and start, never through the outbox.
	for _, fc := range []*fakeconsumer.Consumer{agency, voice} {
		var boots []string
		for _, ev := range fc.EdgeStarts() {
			boots = append(boots, ev.BootID())
		}
		sc.check(fmt.Sprint(boots) == fmt.Sprint([]string{boot1, e2.app.BootID()}), "%s: edge-started boot ids %v", fc.ID(), boots)
	}

	sc.settled(e2)
	aEnds := sc.exactlyOneEnding(agency)
	vEnds := sc.exactlyOneEnding(voice)
	sc.check(len(aEnds) == len(delivered)+len(pending)+len(after), "agency endings %d", len(aEnds))
	sc.check(len(vEnds) == len(voiceCalls), "voice-core endings %d", len(vEnds))
	for _, id := range voiceCalls {
		_, ok := vEnds[id]
		sc.check(ok, "voice-core call %s has no inbound-status", id)
	}
	m := e2.metrics(t)
	sc.check(int(metricSum(m, "sip_recording_uploads_total", `consumer="agency"`)) == len(recorded), "uploads %v",
		metricSum(m, "sip_recording_uploads_total", `consumer="agency"`))
	sc.check(metricSum(m, "sip_callbacks_dropped_total") == 0, "callbacks dropped after the restart: %v", metricSum(m, "sip_callbacks_dropped_total"))
}
