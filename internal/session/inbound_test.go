package session

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/dids"
	"github.com/sapieonic/gossip/internal/limits"
	"github.com/sapieonic/gossip/internal/media"
	"github.com/sapieonic/gossip/internal/rtp"
	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/urlpolicy"
	"github.com/sapieonic/gossip/internal/ws"
)

// ---- inbound fakes ----

type fakeInDialog struct {
	info dialog.IncomingCall
	ev   chan dialog.Event

	mu        sync.Mutex
	ringing   int
	accepts   int
	acceptErr error
	rejects   []int
	extra     [][]siplib.Header
	byes      []sip.Reason
	closed    bool
}

func newFakeInDialog() *fakeInDialog {
	return &fakeInDialog{
		info: dialog.IncomingCall{CallID: "in-call-1@203.0.113.9", Source: netip.MustParseAddrPort("203.0.113.9:5060")},
		ev:   make(chan dialog.Event, 64),
	}
}

func (d *fakeInDialog) Info() dialog.IncomingCall   { return d.info }
func (d *fakeInDialog) Events() <-chan dialog.Event { return d.ev }
func (d *fakeInDialog) Ringing() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ringing++
	return nil
}

func (d *fakeInDialog) Accept(*sdp.Session, []sdp.Codec) (sdp.Negotiated, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.acceptErr != nil {
		return sdp.Negotiated{}, d.acceptErr
	}
	d.accepts++
	return answered(sdp.PCMA, false).Negotiated, nil
}

func (d *fakeInDialog) Record() dialog.Record {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.accepts == 0 {
		return dialog.Record{}
	}
	return testRecord()
}

// Reject behaves like the layer: the stream ends with Rejected.
func (d *fakeInDialog) Reject(code int, _ sip.Reason, extra ...siplib.Header) error {
	d.mu.Lock()
	d.rejects = append(d.rejects, code)
	d.extra = append(d.extra, extra)
	d.mu.Unlock()
	d.push(dialog.Rejected{Code: code})
	return nil
}

func (d *fakeInDialog) Bye(r sip.Reason) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.byes = append(d.byes, r)
	return nil
}

func (d *fakeInDialog) push(e dialog.Event) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	d.ev <- e
	if dialog.IsTerminal(e) {
		d.closed = true
		close(d.ev)
	}
}

func (d *fakeInDialog) rejected() []int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.rejects)
}

func (d *fakeInDialog) byeReasons() []sip.Reason {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.byes)
}

func (d *fakeInDialog) acceptCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.accepts
}

type offerCall struct {
	url   string
	ev    *callbacks.InboundOffer
	reply chan offerResult
	ctx   context.Context
}

type fakeOffers struct{ calls chan *offerCall }

func (f *fakeOffers) Offer(ctx context.Context, c callbacks.Consumer, url string, ev *callbacks.InboundOffer) (callbacks.OfferAnswer, callbacks.OfferStats, error) {
	oc := &offerCall{url: url, ev: ev, reply: make(chan offerResult, 1), ctx: ctx}
	f.calls <- oc
	select {
	case r := <-oc.reply:
		return r.ans, r.stats, r.err
	case <-ctx.Done():
		return callbacks.OfferAnswer{}, callbacks.OfferStats{}, &callbacks.OfferError{Kind: callbacks.OfferTimeout, Err: ctx.Err()}
	}
}

type fakeClips map[string][]rtp.Frame

func (f fakeClips) Frames(id string) ([]rtp.Frame, bool) { fr, ok := f[id]; return fr, ok }

type prefixURLs string

// Allowed accepts wss:// URLs under p and https:// URLs on the same host and path prefix.
func (p prefixURLs) Allowed(_ core.ConsumerID, raw string, k urlpolicy.Kind) bool {
	switch k {
	case urlpolicy.WebSocket:
		return strings.HasPrefix(raw, string(p))
	case urlpolicy.HTTP:
		return strings.HasPrefix(raw, "https://"+strings.TrimPrefix(string(p), "wss://"))
	}
	return false
}

type inRig struct {
	*rig
	offers *fakeOffers
}

func newInRig(t *testing.T, mods ...func(*Config, *Deps)) *inRig {
	offers := &fakeOffers{calls: make(chan *offerCall, 4)}
	all := append([]func(*Config, *Deps){func(c *Config, d *Deps) {
		a := c.Consumers[agency]
		a.InboundOfferURL = "https://agency.internal/offer"
		c.Consumers[agency] = a
		d.Offers = offers
		d.Clips = fakeClips{"closed": make([]rtp.Frame, 5)}
		d.URLs = prefixURLs("wss://agency.internal/")
	}}, mods...)
	return &inRig{rig: newRig(t, all...), offers: offers}
}

func testDID(clip string) dids.DID {
	return dids.DID{Number: "+918000000001", Consumer: agency, TrunkID: trunkID, FallbackClipID: clip}
}

// arrive delivers an inbound INVITE and waits for the offer.
func (r *inRig) arrive(did dids.DID) (*fakeInDialog, *offerCall) {
	r.t.Helper()
	d := newFakeInDialog()
	tgt, _ := r.trunks.Target(core.TrunkKey{Consumer: agency, ID: trunkID})
	r.m.AcceptInbound(d, InboundRoute{DID: did, Trunk: tgt, To: did.Number, From: "+919812345678"})
	select {
	case oc := <-r.offers.calls:
		return d, oc
	case <-time.After(5 * time.Second):
		r.t.Fatal("no offer")
	}
	return nil, nil
}

func streamAnswer() callbacks.OfferAnswer {
	return callbacks.OfferAnswer{Action: callbacks.ActionStream, StreamURL: "wss://agency.internal/media",
		StreamParams: map[string]string{"k": "v"}, ClientRef: new("in-ref")}
}

func okStats() callbacks.OfferStats {
	return callbacks.OfferStats{HTTPStatus: 200, Responded: true, Elapsed: 120 * time.Millisecond}
}

// stream answers the offer with stream and completes the ACK; it returns the bridge.
func (r *inRig) stream(d *fakeInDialog, oc *offerCall, ans callbacks.OfferAnswer) *fakeBridge {
	r.t.Helper()
	oc.reply <- offerResult{ans: ans, stats: okStats()}
	eventually(r.t, "200 OK", func() bool { return d.acceptCount() == 1 })
	d.push(answered(sdp.PCMA, false))
	return r.waitBridge()
}

func (r *inRig) oneStatus(id string) *callbacks.InboundStatus {
	r.t.Helper()
	var out []*callbacks.InboundStatus
	for _, e := range r.cbs.forCall(id) {
		switch ev := e.(type) {
		case *callbacks.InboundStatus:
			out = append(out, ev)
		default:
			if ev.Name() != callbacks.EventRecording {
				r.t.Fatalf("unexpected %s callback for an inbound call", ev.Name())
			}
		}
	}
	if len(out) != 1 {
		r.t.Fatalf("%d inbound-status callbacks", len(out))
	}
	return out[0]
}

func playAll(t *testing.T, s *fakeStream) {
	t.Helper()
	eventually(t, "clip source", func() bool { return s.source() != nil })
	src := s.source()
	for {
		if _, ok := src.NextFrame(); !ok {
			return
		}
	}
}

type inScenario func(r *inRig, code, q850 int) (id string, sent *sip.Reason, stop ws.StopReason)

var inScenarios = map[Ending]inScenario{
	EndRemoteBye: func(r *inRig, _, q int) (string, *sip.Reason, ws.StopReason) {
		d, oc := r.arrive(testDID(""))
		r.stream(d, oc, streamAnswer())
		d.push(dialog.RemoteBye{Q850: q})
		return oc.ev.CallID, nil, r.lastStop()
	},
	EndConsumerDeleteAfterAnswer: func(r *inRig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		d, oc := r.arrive(testDID(""))
		r.stream(d, oc, streamAnswer())
		if _, err := r.m.Hangup(agency, oc.ev.CallID); err != nil {
			r.t.Fatal(err)
		}
		eventually(r.t, "BYE", func() bool { return len(d.byeReasons()) == 1 })
		reason := d.byeReasons()[0]
		d.push(dialog.ByeCompleted{Code: 200})
		return oc.ev.CallID, &reason, r.lastStop()
	},
	EndInboundConsumerReject: func(r *inRig, code, _ int) (string, *sip.Reason, ws.StopReason) {
		d, oc := r.arrive(testDID(""))
		oc.reply <- offerResult{ans: callbacks.OfferAnswer{Action: callbacks.ActionReject, SIPStatus: code}, stats: okStats()}
		eventually(r.t, "reject", func() bool { return len(d.rejected()) == 1 })
		if got := d.rejected()[0]; got != code {
			r.t.Fatalf("rejected with %d, want %d", got, code)
		}
		return oc.ev.CallID, nil, ""
	},
	EndInboundOfferTimeout: func(r *inRig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		d, oc := r.arrive(testDID(""))
		oc.reply <- offerResult{err: &callbacks.OfferError{Kind: callbacks.OfferTimeout}}
		eventually(r.t, "480", func() bool { return slices.Equal(d.rejected(), []int{480}) })
		return oc.ev.CallID, nil, ""
	},
	EndInboundOfferInvalidAnswer: func(r *inRig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		d, oc := r.arrive(testDID(""))
		oc.reply <- offerResult{stats: okStats(), err: &callbacks.OfferError{Kind: callbacks.OfferInvalidAnswer, HTTPStatus: 200}}
		eventually(r.t, "480", func() bool { return slices.Equal(d.rejected(), []int{480}) })
		return oc.ev.CallID, nil, ""
	},
	EndInboundOfferFallback: func(r *inRig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		d, oc := r.arrive(testDID("closed"))
		oc.reply <- offerResult{err: &callbacks.OfferError{Kind: callbacks.OfferTimeout}}
		eventually(r.t, "200 OK", func() bool { return d.acceptCount() == 1 })
		d.push(answered(sdp.PCMA, false))
		playAll(r.t, r.alloc.last())
		eventually(r.t, "BYE", func() bool { return len(d.byeReasons()) == 1 })
		reason := d.byeReasons()[0]
		d.push(dialog.ByeCompleted{Code: 200})
		if len(r.socks.all()) != 0 {
			r.t.Fatal("media socket opened for a fallback clip")
		}
		return oc.ev.CallID, &reason, ""
	},
	EndInboundFallbackRemoteBye: func(r *inRig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		d, oc := r.arrive(testDID("closed"))
		oc.reply <- offerResult{err: &callbacks.OfferError{Kind: callbacks.OfferTransport}}
		eventually(r.t, "200 OK", func() bool { return d.acceptCount() == 1 })
		d.push(answered(sdp.PCMA, false))
		eventually(r.t, "clip source", func() bool { return r.alloc.last().source() != nil })
		d.push(dialog.RemoteBye{})
		return oc.ev.CallID, nil, ""
	},
	EndInboundCallerCancel: func(r *inRig, _, q int) (string, *sip.Reason, ws.StopReason) {
		d, oc := r.arrive(testDID(""))
		d.push(dialog.Canceled{Code: 487, Q850: q, ByCaller: true})
		return oc.ev.CallID, nil, ""
	},
	EndInboundCodecReject: func(r *inRig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		d, oc := r.arrive(testDID(""))
		d.acceptErr = sdp.ErrNoG711
		oc.reply <- offerResult{ans: streamAnswer(), stats: okStats()}
		return oc.ev.CallID, nil, ""
	},
	EndAnswerUnusable: func(r *inRig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		d, oc := r.arrive(testDID(""))
		oc.reply <- offerResult{ans: streamAnswer(), stats: okStats()}
		eventually(r.t, "200 OK", func() bool { return d.acceptCount() == 1 })
		d.push(dialog.AnswerUnusable{Err: dialog.ErrAnswerSDP}) // the ACK's answer to our offer
		return oc.ev.CallID, nil, ""
	},
	EndMaxDuration: func(r *inRig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		d, oc := r.arrive(testDID(""))
		ans := streamAnswer()
		ans.MaxDurationS = 30
		r.stream(d, oc, ans)
		r.clock.Advance(30 * time.Second)
		eventually(r.t, "BYE", func() bool { return len(d.byeReasons()) == 1 })
		reason := d.byeReasons()[0]
		d.push(dialog.ByeCompleted{Code: 200})
		return oc.ev.CallID, &reason, r.lastStop()
	},
	EndMediaTimeout: func(r *inRig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		d, oc := r.arrive(testDID(""))
		r.stream(d, oc, streamAnswer()).result <- media.ErrMediaTimeout
		eventually(r.t, "BYE", func() bool { return len(d.byeReasons()) == 1 })
		reason := d.byeReasons()[0]
		d.push(dialog.ByeCompleted{Code: 200})
		return oc.ev.CallID, &reason, r.lastStop()
	},
	EndStreamLost: func(r *inRig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		d, oc := r.arrive(testDID(""))
		r.stream(d, oc, streamAnswer()).result <- media.ErrStreamLost
		eventually(r.t, "BYE", func() bool { return len(d.byeReasons()) == 1 })
		reason := d.byeReasons()[0]
		d.push(dialog.ByeCompleted{Code: 200})
		return oc.ev.CallID, &reason, r.lastStop()
	},
	EndStreamUnavailable: func(r *inRig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		r.socks.err = ws.ErrUnavailable
		d, oc := r.arrive(testDID(""))
		oc.reply <- offerResult{ans: streamAnswer(), stats: okStats()}
		eventually(r.t, "200 OK", func() bool { return d.acceptCount() == 1 })
		d.push(answered(sdp.PCMA, false))
		eventually(r.t, "BYE", func() bool { return len(d.byeReasons()) == 1 })
		reason := d.byeReasons()[0]
		d.push(dialog.ByeCompleted{Code: 200})
		return oc.ev.CallID, &reason, ""
	},
	EndConsumerDeleteBeforeAnswer: func(r *inRig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		// DELETE after our 200 OK, before the caller's ACK.
		d, oc := r.arrive(testDID(""))
		oc.reply <- offerResult{ans: streamAnswer(), stats: okStats()}
		eventually(r.t, "200 OK", func() bool { return d.acceptCount() == 1 })
		if _, err := r.m.Hangup(agency, oc.ev.CallID); err != nil {
			r.t.Fatal(err)
		}
		eventually(r.t, "BYE", func() bool { return len(d.byeReasons()) == 1 })
		reason := d.byeReasons()[0]
		d.push(dialog.ByeCompleted{Code: 200})
		if len(d.rejected()) != 0 || len(r.socks.all()) != 0 {
			r.t.Fatalf("rejects %v, %d media sockets", d.rejected(), len(r.socks.all()))
		}
		return oc.ev.CallID, &reason, ""
	},
	EndInboundFallbackConsumerDelete: func(r *inRig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		d, oc := r.arrive(testDID("closed"))
		oc.reply <- offerResult{err: &callbacks.OfferError{Kind: callbacks.OfferTimeout}}
		eventually(r.t, "200 OK", func() bool { return d.acceptCount() == 1 })
		d.push(answered(sdp.PCMA, false))
		eventually(r.t, "clip source", func() bool { return r.alloc.last().source() != nil })
		if _, err := r.m.Hangup(agency, oc.ev.CallID); err != nil {
			r.t.Fatal(err)
		}
		eventually(r.t, "BYE", func() bool { return len(d.byeReasons()) == 1 })
		reason := d.byeReasons()[0]
		d.push(dialog.ByeCompleted{Code: 200})
		return oc.ev.CallID, &reason, ""
	},
	EndDrainUnanswered: func(r *inRig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		// The drain deadline passes while the offer is pending: 503 with Retry-After.
		d, oc := r.arrive(testDID(""))
		r.m.Drain(r.clock.Now())
		eventually(r.t, "503", func() bool { return slices.Equal(d.rejected(), []int{503}) })
		return oc.ev.CallID, nil, ""
	},
	EndDrainAnswered: func(r *inRig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		d, oc := r.arrive(testDID(""))
		r.stream(d, oc, streamAnswer())
		r.m.Drain(r.clock.Now())
		eventually(r.t, "BYE", func() bool { return len(d.byeReasons()) == 1 })
		reason := d.byeReasons()[0]
		d.push(dialog.ByeCompleted{Code: 200})
		return oc.ev.CallID, &reason, r.lastStop()
	},
}

func init() {
	wantSent[EndInboundOfferFallback] = `Q.850;cause=16;text="fallback_played"`
	wantSent[EndInboundFallbackConsumerDelete] = `Q.850;cause=16;text="consumer_hangup"`
}

// TestInboundOutcomes runs every inbound call_outcomes row of the failure-mapping fixture.
func TestInboundOutcomes(t *testing.T) {
	f := loadFixture(t)
	seen := map[Ending]bool{}
	for _, row := range f.CallOutcomes {
		if row.Direction != core.DirectionInbound {
			continue
		}
		sc, ok := inScenarios[row.Context]
		if !ok {
			t.Errorf("%s: no inbound scenario for %s", row.ID, row.Context)
			continue
		}
		seen[row.Context] = true
		t.Run(row.ID, func(t *testing.T) {
			r := newInRig(t)
			code, q := 0, 0
			if row.SIPStatus != nil {
				code = *row.SIPStatus
			}
			if row.Q850 != nil {
				q = *row.Q850
			}
			id, sent, stop := sc(r, code, q)
			v := r.waitEnded(id)
			wantReason := core.ReasonNone
			if row.ExpectReason != nil {
				wantReason = *row.ExpectReason
			}
			if v.Status != row.ExpectStatus || v.Reason != wantReason || v.EndedBy != row.ExpectEndedBy || v.Answered != row.ExpectAnswered {
				t.Fatalf("view %s/%q/%s answered=%v, want %s/%q/%s answered=%v",
					v.Status, v.Reason, v.EndedBy, v.Answered, row.ExpectStatus, wantReason, row.ExpectEndedBy, row.ExpectAnswered)
			}
			if v.Direction != core.DirectionInbound || v.DID != "+918000000001" {
				t.Fatalf("view direction %s did %q", v.Direction, v.DID)
			}
			st := r.oneStatus(id)
			if st.Status != v.Status || st.Reason != v.Reason || st.DID != v.DID || st.SIPCallID != "in-call-1@203.0.113.9" {
				t.Fatalf("inbound-status %+v", st)
			}
			if !row.ExpectAnswered && st.SIPStatus != code {
				t.Fatalf("sip_status %d, want %d", st.SIPStatus, code)
			}
			if (q != 0) != (st.Q850 != nil) {
				t.Fatalf("q850 %v, want %d", st.Q850, q)
			}
			// An unanswered inbound call ends with a final response, not a CANCEL: no
			// Reason is sent for the drain 503.
			if want := wantSent[row.Context]; want != "" && row.Context != EndDrainUnanswered && (sent == nil || sent.String() != want) {
				t.Fatalf("sent Reason %v, want %s", sent, want)
			}
			if want := wantStop[row.Context]; want != "" && stop != want {
				t.Fatalf("stop %q, want %q", stop, want)
			}
			validateEvents(t, r.cbs.forCall(id))
			r.checkReleased()
		})
	}
	for e := range inScenarios {
		if !seen[e] {
			t.Errorf("inbound scenario %s has no fixture row", e)
		}
	}
}

func TestInboundOfferAndStart(t *testing.T) {
	r := newInRig(t)
	did := testDID("")
	did.OfferURL = "https://agency.internal/did-offer"
	d, oc := r.arrive(did)
	ev := oc.ev
	if oc.url != did.OfferURL || ev.DID != did.Number || ev.To != did.Number || ev.From != "+919812345678" ||
		ev.TrunkID != trunkID || ev.SIPCallID != d.info.CallID || ev.Consumer != agency {
		t.Fatalf("offer %+v to %s", ev, oc.url)
	}
	if got := ev.OfferDeadlineAt.Sub(r.clock.Now()); got != DefaultOfferBudget {
		t.Fatalf("deadline in %s", got)
	}
	if dl, ok := oc.ctx.Deadline(); !ok || time.Until(dl) > DefaultOfferBudget {
		t.Fatalf("offer context deadline %v %v", dl, ok)
	}
	v, _ := r.m.Get(agency, ev.CallID)
	if v.State != core.StateOffering || v.Direction != core.DirectionInbound {
		t.Fatalf("view %+v", v)
	}
	ans := streamAnswer()
	ans.Record = true
	ans.CallbackURLs = callbacks.CallbackURLs{Default: "https://agency.internal/cb"}
	if n := r.lim.confirmed.Load(); n != 0 {
		t.Fatalf("lease confirmed %d times before the ACK", n)
	}
	b := r.stream(d, oc, ans)
	// The caller's ACK confirms the call: it no longer counts as unconfirmed (ADR 0038).
	eventually(t, "lease confirmed at the ACK", func() bool { return r.lim.confirmed.Load() == 1 })
	if d.ringing != 1 {
		t.Fatalf("%d 180s", d.ringing)
	}
	s := b.cfg.Start
	if s.Direction != core.DirectionInbound || s.DID == nil || *s.DID != did.Number || *s.ClientRef != "in-ref" ||
		s.StreamParams["k"] != "v" || !s.Record || s.From != "+919812345678" {
		t.Fatalf("start %+v", s)
	}
	if r.cbs.begun[ev.CallID].URLs.Default != "https://agency.internal/cb" {
		t.Fatal("answer callback URLs not applied")
	}
	if recs := r.recs.all(); len(recs) != 1 || recs[0].meta.NextSequence != 2 || recs[0].meta.Direction != core.DirectionInbound {
		t.Fatalf("recorders %+v", recs)
	}
	v, _ = r.m.Get(agency, ev.CallID)
	if v.State != core.StateAnswered || v.RingingAt.IsZero() {
		t.Fatalf("view %+v", v)
	}
	d.push(dialog.RemoteBye{})
	r.waitEnded(ev.CallID)
	st := r.oneStatus(ev.CallID)
	if !st.RecordingPending || st.Offer.Action == nil || *st.Offer.Action != callbacks.ActionStream ||
		*st.Offer.HTTPStatus != 200 || *st.Offer.ResponseMS != 120 || st.ClientRef == nil || *st.ClientRef != "in-ref" {
		t.Fatalf("status %+v offer %+v", st, st.Offer)
	}
	if st.Sequence != 0 && st.Sequence != 2 {
		t.Fatalf("sequence %d", st.Sequence)
	}
	if it := r.ups.all(); len(it) != 1 {
		t.Fatalf("enqueued %d", len(it))
	}
}

func TestInboundRefusals(t *testing.T) {
	t.Run("draining", func(t *testing.T) {
		r := newInRig(t)
		r.m.Drain(r.clock.Now().Add(time.Minute))
		d := newFakeInDialog()
		r.m.AcceptInbound(d, InboundRoute{DID: testDID("")})
		if got := d.rejected(); !slices.Equal(got, []int{503}) || d.extra[0][0].Value() != "60" {
			t.Fatalf("rejects %v %v", got, d.extra)
		}
		if len(r.offers.calls) != 0 || r.m.Active() != 0 {
			t.Fatal("offer sent while draining")
		}
	})
	t.Run("limits", func(t *testing.T) {
		r := newInRig(t)
		r.lim.err = errors.New("full")
		d := newFakeInDialog()
		r.m.AcceptInbound(d, InboundRoute{DID: testDID("")})
		if got := d.rejected(); !slices.Equal(got, []int{503}) {
			t.Fatalf("rejects %v", got)
		}
		r.checkReleased()
	})
	t.Run("limit refusals counted as inbound INVITEs", func(t *testing.T) {
		// Found by TestScenarioMixedTenants: INVITEs refused here were missing from
		// sip_invites_total, unlike every refusal the router makes itself.
		var mt *telemetry.Metrics
		r := newInRig(t, withMetrics(t, &mt))
		for _, err := range []error{
			&limits.QuotaError{Limit: limits.LimitConsumerChannels},
			&limits.CapacityError{Limit: limits.LimitGlobalChannels},
		} {
			r.lim.err = err
			r.m.AcceptInbound(newFakeInDialog(), InboundRoute{DID: testDID("")})
		}
		for result, want := range map[string]float64{"quota_exceeded": 1, "capacity_exceeded": 1} {
			got := counterSum(t, mt, "sip_invites_total", map[string]string{"direction": "inbound", "result": result})
			if got != want {
				t.Errorf("sip_invites_total{inbound,%s} = %v, want %v", result, got, want)
			}
		}
	})
	t.Run("inbound admission refusals", func(t *testing.T) {
		// Above the trunk's inbound call rate or the unconfirmed-call caps (ADR 0038): 503
		// with Retry-After, counted in sip_limit_refusals_total by limit.
		var mt *telemetry.Metrics
		r := newInRig(t, withMetrics(t, &mt))
		for _, err := range []error{
			&limits.CapacityError{Limit: limits.LimitInboundTrunkCPS},
			&limits.CapacityError{Limit: limits.LimitInboundUnconfirmedTrunk},
			&limits.QuotaError{Limit: limits.LimitInboundUnconfirmedConsumer},
		} {
			r.lim.err = err
			d := newFakeInDialog()
			r.m.AcceptInbound(d, InboundRoute{DID: testDID("")})
			if got := d.rejected(); !slices.Equal(got, []int{503}) || d.extra[0][0].Name() != "Retry-After" {
				t.Fatalf("%v: rejects %v %v", err, got, d.extra)
			}
			var l string
			var ce *limits.CapacityError
			var qe *limits.QuotaError
			switch {
			case errors.As(err, &ce):
				l = string(ce.Limit)
			case errors.As(err, &qe):
				l = string(qe.Limit)
			}
			if got := counterSum(t, mt, "sip_limit_refusals_total", map[string]string{"consumer": string(agency), "limit": l}); got != 1 {
				t.Errorf("sip_limit_refusals_total{limit=%s} = %v, want 1", l, got)
			}
		}
		r.checkReleased()
	})
	t.Run("stream_url outside the allowlist", func(t *testing.T) {
		r := newInRig(t)
		d, oc := r.arrive(testDID(""))
		ans := streamAnswer()
		ans.StreamURL = "wss://evil.example/x"
		oc.reply <- offerResult{ans: ans, stats: okStats()}
		r.waitEnded(oc.ev.CallID)
		if !slices.Equal(d.rejected(), []int{480}) {
			t.Fatalf("rejects %v", d.rejected())
		}
		st := r.oneStatus(oc.ev.CallID)
		if st.Reason != core.ReasonOfferTimeout || st.Offer.Action != nil {
			t.Fatalf("status %+v", st)
		}
	})
	t.Run("record without a recording bucket", func(t *testing.T) {
		// D2: like a dial with record:true, an answer asking to record for a consumer
		// without a recording bucket is invalid: no answer, so fallback (here 480).
		r := newInRig(t, func(c *Config, _ *Deps) {
			a := c.Consumers[agency]
			a.RecordingBucket = ""
			c.Consumers[agency] = a
		})
		d, oc := r.arrive(testDID(""))
		ans := streamAnswer()
		ans.Record = true
		oc.reply <- offerResult{ans: ans, stats: okStats()}
		v := r.waitEnded(oc.ev.CallID)
		if !slices.Equal(d.rejected(), []int{480}) || d.ringing != 0 || v.Record {
			t.Fatalf("rejects %v ringing %d view %+v", d.rejected(), d.ringing, v)
		}
		st := r.oneStatus(oc.ev.CallID)
		if st.Reason != core.ReasonOfferTimeout || st.Offer.Action != nil || *st.Offer.HTTPStatus != 200 || st.RecordingPending {
			t.Fatalf("status %+v offer %+v", st, st.Offer)
		}
		r.checkReleased()
	})
	t.Run("no G.711", func(t *testing.T) {
		var mt *telemetry.Metrics
		r := newInRig(t, withMetrics(t, &mt))
		d, oc := r.arrive(testDID(""))
		d.acceptErr = sdp.ErrNoG711
		oc.reply <- offerResult{ans: streamAnswer(), stats: okStats()}
		v := r.waitEnded(oc.ev.CallID)
		if !slices.Equal(d.rejected(), []int{488}) || v.Status != core.StatusFailed || v.Reason != core.ReasonMediaNotAcceptable || v.SIPStatus != 488 {
			t.Fatalf("rejects %v view %+v", d.rejected(), v)
		}
		r.oneStatus(oc.ev.CallID)
		r.checkReleased()
		// Counted once (CON-15): sip_codec_rejections_total and the 488 final response.
		if n := counterSum(t, mt, "sip_codec_rejections_total", map[string]string{"direction": "inbound"}); n != 1 {
			t.Fatalf("sip_codec_rejections_total = %v, want 1", n)
		}
		if n := counterSum(t, mt, "sip_final_responses_total", map[string]string{"code": "488"}); n != 1 {
			t.Fatalf("sip_final_responses_total{code=488} = %v, want 1", n)
		}
	})
	t.Run("delete while offering", func(t *testing.T) {
		r := newInRig(t)
		d, oc := r.arrive(testDID(""))
		if _, err := r.m.Hangup(agency, oc.ev.CallID); err != nil {
			t.Fatal(err)
		}
		v := r.waitEnded(oc.ev.CallID)
		if !slices.Equal(d.rejected(), []int{603}) || v.EndedBy != core.EndedByLocal {
			t.Fatalf("rejects %v view %+v", d.rejected(), v)
		}
		r.oneStatus(oc.ev.CallID)
		r.checkReleased()
	})
	t.Run("drain deadline while offering", func(t *testing.T) {
		r := newInRig(t)
		d, oc := r.arrive(testDID(""))
		r.m.Drain(r.clock.Now())
		v := r.waitEnded(oc.ev.CallID)
		if !slices.Equal(d.rejected(), []int{503}) || v.Reason != core.ReasonSystemShutdown {
			t.Fatalf("rejects %v view %+v", d.rejected(), v)
		}
	})
	t.Run("caller cancel beats a late answer", func(t *testing.T) {
		r := newInRig(t)
		d, oc := r.arrive(testDID(""))
		d.push(dialog.Canceled{Code: 487, ByCaller: true})
		v := r.waitEnded(oc.ev.CallID)
		if v.Status != core.StatusCanceled || v.EndedBy != core.EndedByRemote || d.acceptCount() != 0 {
			t.Fatalf("view %+v", v)
		}
		r.checkReleased()
	})
	t.Run("missing clip falls back to 480", func(t *testing.T) {
		r := newInRig(t)
		d, oc := r.arrive(testDID("nope"))
		oc.reply <- offerResult{err: &callbacks.OfferError{Kind: callbacks.OfferTimeout}}
		r.waitEnded(oc.ev.CallID)
		if !slices.Equal(d.rejected(), []int{480}) {
			t.Fatalf("rejects %v", d.rejected())
		}
	})
}

func TestPartyNumber(t *testing.T) {
	r := newRig(t)
	tgt, _ := r.trunks.Target(core.TrunkKey{Consumer: agency, ID: trunkID})
	for in, want := range map[string]string{"+919812345678": "+919812345678", "anonymous": "anonymous", "a b": "anonymous", "": "anonymous"} {
		if got := PartyNumber(in, tgt); got != want {
			t.Errorf("PartyNumber(%q) = %q, want %q", in, got, want)
		}
	}
}
