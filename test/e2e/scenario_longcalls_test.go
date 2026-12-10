//go:build scenario

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// talker is a consumer that talks continuously on a call, one second of audio and a mark
// per second, and follows the call onto a new socket after a reconnect.
type talker struct {
	sc     *scenario
	fc     *fakeconsumer.Consumer
	label  string
	what   string
	marks  int
	mu     sync.Mutex
	stream *fakeconsumer.Stream
}

func (k *talker) current() *fakeconsumer.Stream {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.stream
}

// run talks until ctx ends or the call stops; it drops the socket once at dropAt.
func (k *talker) run(ctx context.Context, dropAt time.Duration) {
	start := time.Now()
	dropped := false
	s := k.current()
	// Half a second of audio primes the play-out queue, so a mark is usually pending.
	_ = s.SendMedia(ctx, bytes.Repeat([]byte{agentByte}, 4000))
	for i := 1; ctx.Err() == nil; {
		select {
		case <-s.Done():
			if !dropped {
				return
			}
			// After our drop: wait for the edge's new socket.
			ns, err := k.fc.WaitStreamN(ctx, k.label, 1)
			if !k.sc.check(err == nil, "%s: no reconnect: %v", k.what, err) {
				return
			}
			if _, err := ns.WaitFrame(ctx, fakeconsumer.IsEvent("start")); !k.sc.check(err == nil, "%s: no resumed start", k.what) {
				return
			}
			k.mu.Lock()
			k.stream = ns
			k.mu.Unlock()
			s, dropped, dropAt = ns, false, 1<<62-1
			continue
		default:
		}
		if dropped {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		if time.Since(start) >= dropAt {
			dropped = true
			s.CloseAbruptly()
			continue
		}
		if s.SendMedia(ctx, bytes.Repeat([]byte{agentByte}, 8000)) != nil || s.SendMark(ctx, fmt.Sprintf("m%d", i)) != nil {
			return
		}
		k.mu.Lock()
		k.marks = i
		k.mu.Unlock()
		i++
		select {
		case <-ctx.Done():
		case <-s.Done():
		case <-time.After(time.Second):
		}
	}
}

// TestScenarioLongCalls: a few calls stay up for many RFC 4028 refresh cycles (2 s
// sessions refreshed by the trunk every 0.6 s, by re-INVITE and UPDATE), the trunk holds
// and resumes each one with re-INVITEs (holding longer than the no-RTP timeout), and the
// consumer's media socket drops once mid-call and is reconnected. Media must keep flowing
// both ways throughout, every refresh must be answered 200, every mark sent must come back
// exactly once and in order across the two sockets, and the calls must end as asked.
func TestScenarioLongCalls(t *testing.T) {
	sc := newScenario(t)
	const talk = 18 * time.Second
	e := newEdge(t, edgeConfig{rtpPorts: scenarioPorts(), noRTP: 3 * time.Second,
		dialog: dialog.Config{MinSE: 1}, reconnectWindow: 5 * time.Second})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.11", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))
	e.putTrunk(e.voiceCtl, "carrier", trunkSpec(tr, "udp"))
	did := "+918000600001"
	url := e.voice.OfferURLFor("long")
	sc.must(putDID(t, e.voiceCtl, did, api.DidPutRequest{TrunkId: "carrier", OfferUrl: &url}) == http.StatusCreated, "PUT DID")
	e.voice.SetOfferPolicyFor("long", e.voice.Stream(fakeconsumer.StreamOptions{}))

	timer := func(method siplib.RequestMethod) *simtrunk.SessionTimer {
		return &simtrunk.SessionTimer{Expires: 2, Refresher: simtrunk.RefresherTrunk, Method: method, RefreshEvery: 600 * time.Millisecond}
	}
	holds := []simtrunk.InDialogRequest{
		{After: 4 * time.Second, Method: siplib.INVITE, Hold: true},
		{After: 8 * time.Second, Method: siplib.INVITE},
	}
	media := simtrunk.Media{Mode: simtrunk.MediaPattern, Pattern: []byte{calleeByte}, Capture: -1}

	type leg struct {
		what   string
		callID string
		trunk  *simtrunk.Call
		k      *talker
		cons   *fakeconsumer.Consumer
		want   outcome
	}
	var (
		legs []*leg
		mu   sync.Mutex
		wg   sync.WaitGroup
	)
	ctx, stop := context.WithTimeout(context.Background(), 2*talk)
	defer stop()
	// Four outbound calls (Agency hangs up), two refreshed by re-INVITE, two by UPDATE.
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n := fmt.Sprintf("+91998%07d", i+1)
			s := answered(100*time.Millisecond, 0)
			s.Media = media
			s.SessionTimer = timer([]siplib.RequestMethod{siplib.INVITE, siplib.UPDATE}[i%2])
			s.InDialog = holds
			tr.SetScript(n, s)
			c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
			st, err := e.agency.WaitStream(ctx, n)
			sc.must(err == nil, "outbound %d: no stream: %v", i, err)
			l := &leg{what: fmt.Sprintf("outbound %d", i), callID: c.Id, trunk: waitCall(t, tr, n), cons: e.agency,
				want: outcome{status: "completed", endedBy: "local", answered: true, sip: -1, stop: "consumer_hangup"}}
			l.k = &talker{sc: sc, fc: e.agency, label: n, what: l.what, stream: st}
			mu.Lock()
			legs = append(legs, l)
			mu.Unlock()
			callCtx, cancel := context.WithTimeout(ctx, talk)
			defer cancel()
			go l.k.run(callCtx, 7*time.Second+time.Duration(i)*300*time.Millisecond)
			<-callCtx.Done()
			hr, err := e.agencyCtl.Hangup(context.Background(), c.Id)
			sc.check(err == nil && hr.StatusCode() == http.StatusAccepted, "%s: DELETE %v", l.what, err)
		}()
	}
	// Two inbound calls to voice-core, the caller refreshing and hanging up.
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := simtrunk.Script{Media: media, SessionTimer: timer(siplib.UPDATE), InDialog: holds, ByeAfter: talk + 300*time.Millisecond, ByeQ850: 16} // not on a refresh
			c, err := tr.Dial(ctx, simtrunk.DialOptions{Target: e.app.SIPAddr(sip.UDP).String(), To: did,
				From: fmt.Sprintf("+9198111%05d", i), Script: s})
			sc.must(err == nil, "inbound %d: %v", i, err)
			offer, err := e.voice.WaitOffer(ctx, func(ev fakeconsumer.Event) bool { return ev.String("sip_call_id") == c.ID })
			sc.must(err == nil, "inbound %d: no offer: %v", i, err)
			st, err := e.voice.WaitStream(ctx, offer.CallID)
			sc.must(err == nil, "inbound %d: no stream: %v", i, err)
			l := &leg{what: fmt.Sprintf("inbound %d", i), callID: offer.CallID, trunk: c, cons: e.voice,
				want: outcome{status: "completed", endedBy: "remote", answered: true, sip: -1, q850: 16, stop: "remote_hangup"}}
			l.k = &talker{sc: sc, fc: e.voice, label: offer.CallID, what: l.what, stream: st}
			mu.Lock()
			legs = append(legs, l)
			mu.Unlock()
			l.k.run(ctx, 6*time.Second+time.Duration(i)*500*time.Millisecond)
		}()
	}
	wg.Wait()
	sc.calls.Add(int64(len(legs)))

	for _, l := range legs {
		ev, err := l.cons.WaitEvent(ctxT(t, 20*time.Second), l.callID, map[bool]string{true: "hangup", false: "inbound-status"}[l.cons == e.agency])
		if !sc.check(err == nil, "%s: no ending: %v", l.what, err) {
			continue
		}
		sc.checkEnding(l.what, ev, l.want)
		talkMS, _ := ev.Int("talk_ms")
		sc.check(talkMS > int64(talk/time.Millisecond)-1000, "%s: talk_ms %d", l.what, talkMS)
		st := l.trunk.State()
		sent, ok, bad := inDialogRequests(l.trunk)
		sc.note("%s: %d in-dialog re-INVITE/UPDATE from the trunk, %d answered 200", l.what, sent, ok)
		sc.check(sent >= 20 && ok == sent, "%s: %d of %d in-dialog requests answered 200; others: %v", l.what, ok, sent, bad)
		// Two sockets: the first dropped, the second resumed and stopped normally.
		streams := l.cons.CallStreams(l.callID)
		if sc.check(len(streams) == 2, "%s: %d sockets, want 2", l.what, len(streams)) {
			resumed, prev, _ := streams[1].Resumed()
			sc.check(resumed && prev == streams[0].StreamID(), "%s: second socket resumed=%v prev=%s", l.what, resumed, prev)
			sc.checkStop(l.what, l.cons, l.callID, l.want.stop)
			// Media kept flowing to the consumer after the reconnect and the unhold.
			last := time.Time{}
			n := 0
			for _, f := range streams[1].Frames() {
				if f.Event == "media" {
					n++
					last = f.ReceivedAt
				}
			}
			sc.check(n > 200 && ev.ReceivedAt.Sub(last) < time.Second, "%s: %d media frames on the second socket, last %s before the end",
				l.what, n, ev.ReceivedAt.Sub(last))
			// Every mark sent came back exactly once, in order, across both sockets.
			var echoed []string
			cleared := 0
			for _, s := range streams {
				for _, f := range s.Frames() {
					if f.Event == "mark" {
						echoed = append(echoed, f.Name)
						if f.Cleared {
							cleared++
						}
					}
				}
			}
			l.k.mu.Lock()
			sent := l.k.marks
			l.k.mu.Unlock()
			var want []string
			for i := 1; i <= sent; i++ {
				want = append(want, fmt.Sprintf("m%d", i))
			}
			// The last marks may still be queued when the call ends (never echoed: no
			// stop-time echo is promised).
			sc.check(len(echoed) >= sent-3 && fmt.Sprint(echoed) == fmt.Sprint(want[:len(echoed)]), "%s: marks echoed %v, sent %d", l.what, echoed, sent)
			sc.check(cleared >= 1 && cleared <= 2, "%s: %d marks cleared by the reconnect", l.what, cleared)
		}
		// The trunk heard the consumer after the unhold, and the consumer heard the trunk.
		r, _ := l.trunk.RTP()
		sc.check(r.PacketsRecv > int(talk/(20*time.Millisecond))/2, "%s: trunk got %d RTP packets in %s", l.what, r.PacketsRecv, talk)
		sc.check(!st.RemoteHeld, "%s: still held at the end", l.what)
	}
	m := e.metrics(t)
	sc.check(int(metricSum(m, "sip_media_ws_reconnects_total", `result="ok"`)) == len(legs), "reconnects ok %v, want %d",
		metricSum(m, "sip_media_ws_reconnects_total", `result="ok"`), len(legs))
	sc.check(metricSum(m, "sip_media_ws_reconnects_total", `result="failed"`) == 0, "failed reconnects")
	sc.note("rtp lost %v, underruns %v, ws drops %v", metricSum(m, "sip_rtp_packets_lost_total"),
		metricSum(m, "sip_rtp_underruns_total"), metricSum(m, "sip_media_ws_dropped_frames_total"))
	sc.settled(e)
	sc.exactlyOneEnding(e.agency)
	sc.exactlyOneEnding(e.voice)
	sc.callbacksConsistent(e, e.agency, "ringing", "answer", "hangup")
	sc.callbacksConsistent(e, e.voice, "inbound-status")
}

// inDialogRequests counts the re-INVITEs and UPDATEs the trunk sent inside the dialog and
// how many got a 200. A refresh sent in the last 300 ms of the call may cross the BYE and
// is not counted.
func inDialogRequests(c *simtrunk.Call) (sent, ok int, bad []string) {
	pending := map[string]bool{}
	endedAt := c.State().EndedAt
	defer func() {
		st := c.State()
		for cs := range pending {
			bad = append(bad, fmt.Sprintf("%s (call ended %s by %s)", cs, st.EndedAt.Format("15:04:05.000"), st.EndedBy))
		}
		for _, m := range c.Messages() {
			if m.Dir == simtrunk.DirIn && m.Response() != nil && pending[m.Header("CSeq")] {
				bad = append(bad, fmt.Sprintf("%s → %d at %s", m.Header("CSeq"), m.StatusCode(), m.Time.Format("15:04:05.000")))
			}
			if m.Dir == simtrunk.DirOut && m.Request() != nil && pending[m.Header("CSeq")] {
				bad = append(bad, fmt.Sprintf("%s sent at %s", m.Header("CSeq"), m.Time.Format("15:04:05.000")))
			}
		}
	}()
	for _, m := range c.Messages() {
		switch {
		case m.Dir == simtrunk.DirOut && m.Request() != nil && (m.Method() == siplib.INVITE || m.Method() == siplib.UPDATE) &&
			strings.Contains(m.Header("To"), "tag=") && m.Time.Before(endedAt.Add(-300*time.Millisecond)):
			if cs := m.Header("CSeq"); !pending[cs] {
				pending[cs] = true
				sent++
			}
		case m.Dir == simtrunk.DirIn && m.Response() != nil && m.StatusCode() == 200 && pending[m.Header("CSeq")]:
			delete(pending, m.Header("CSeq"))
			ok++
		}
	}
	return sent, ok, nil
}
