package session

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/media"
	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/ws"
)

// Test hooks: dependency wrappers that panic on the actor's goroutine, or on the
// goroutines the actor starts, for one call only (the victim's request To number).

const victimTo = "+919800000666"

// panicCallbacks panics in the call actor when it emits an event panicOn selects.
type panicCallbacks struct {
	*fakeCallbacks
	mu      sync.Mutex
	beginP  int // BeginCall panics left for the victim's dial (by To number)
	panicOn func(ev callbacks.Event) bool
	left    int // Emit panics left (-1: always)
}

func (p *panicCallbacks) Emit(ev callbacks.Event) {
	p.mu.Lock()
	fire := p.panicOn != nil && p.left != 0 && p.panicOn(ev)
	if fire && p.left > 0 {
		p.left--
	}
	p.mu.Unlock()
	if fire {
		panic(fmt.Sprintf("injected panic emitting %s", ev.Name()))
	}
	p.fakeCallbacks.Emit(ev)
}

func (p *panicCallbacks) BeginCall(id string, cfg callbacks.CallConfig) {
	p.mu.Lock()
	fire := p.beginP > 0
	if fire {
		p.beginP--
	}
	p.mu.Unlock()
	if fire {
		panic("injected panic beginning callbacks")
	}
	p.fakeCallbacks.BeginCall(id, cfg)
}

// panicBridges makes the victim's bridge panic in Run (the media bridge goroutine).
type panicBridges struct {
	*fakeBridges
	next atomic.Bool
}

type panickingBridge struct{ *fakeBridge }

func (b panickingBridge) Run(context.Context) error { panic("injected panic in the media bridge") }

func (p *panicBridges) NewBridge(t media.TrunkMedia, c media.ConsumerMedia, tap media.RecorderTap, cfg media.BridgeConfig) Bridge {
	b := p.fakeBridges.NewBridge(t, c, tap, cfg).(*fakeBridge)
	if p.next.CompareAndSwap(true, false) {
		return panickingBridge{b}
	}
	return b
}

// panicSockets panics in the socket dial goroutine for the next dial.
type panicSockets struct {
	*fakeSockets
	next atomic.Bool
}

func (p *panicSockets) Dial(ctx context.Context, url string, opts ws.Options) (MediaSocket, error) {
	if p.next.CompareAndSwap(true, false) {
		panic("injected panic dialling the media socket")
	}
	return p.fakeSockets.Dial(ctx, url, opts)
}

// errStream is a fake RTP stream that closed itself after a panic (rtp.Stream.Err).
type errStream struct {
	*fakeStream
	err atomic.Pointer[core.PanicError]
}

func (s *errStream) Err() error {
	if pe := s.err.Load(); pe != nil {
		return pe
	}
	return nil
}

type errStreams struct {
	*fakeAlloc
	mu  sync.Mutex
	all []*errStream
}

func (a *errStreams) Allocate() (MediaStream, error) {
	s, err := a.fakeAlloc.Allocate()
	if err != nil {
		return nil, err
	}
	es := &errStream{fakeStream: s.(*fakeStream)}
	a.mu.Lock()
	a.all = append(a.all, es)
	a.mu.Unlock()
	return es, nil
}

func (a *errStreams) latest() *errStream {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.all[len(a.all)-1]
}

// panicRig is a rig with every panic hook installed and real metrics.
type panicRig struct {
	*rig
	cbs     *panicCallbacks
	bridges *panicBridges
	socks   *panicSockets
	streams *errStreams
	metrics *telemetry.Metrics
}

func newPanicRig(t *testing.T, mods ...func(*Config, *Deps)) *panicRig {
	t.Helper()
	p := &panicRig{}
	var mt *telemetry.Metrics
	mods = append(mods, withMetrics(t, &mt), func(_ *Config, d *Deps) {
		p.cbs = &panicCallbacks{fakeCallbacks: d.Callbacks.(*fakeCallbacks)}
		p.bridges = &panicBridges{fakeBridges: d.Bridges.(*fakeBridges)}
		p.socks = &panicSockets{fakeSockets: d.Sockets.(*fakeSockets)}
		p.streams = &errStreams{fakeAlloc: d.Streams.(*fakeAlloc)}
		d.Callbacks, d.Bridges, d.Sockets, d.Streams = p.cbs, p.bridges, p.socks, p.streams
	})
	p.rig = newRig(t, mods...)
	p.metrics = mt
	return p
}

func (p *panicRig) panics(component string) float64 {
	return counterSum(p.t, p.metrics, "sip_panics_total", map[string]string{"consumer": string(agency), "component": component})
}

// bystander is a second call, answered and bridged, that must carry on untouched.
func (p *panicRig) bystander() (string, *fakeDialog, *fakeBridge) {
	p.t.Helper()
	req := baseReq()
	req.To = "+919800000001"
	id, d := p.connect(req)
	return id, d, p.answer(d)
}

// endBystander checks the bystander is still up, then hangs it up from the trunk.
func (p *panicRig) endBystander(id string, d *fakeDialog) {
	p.t.Helper()
	v, ok := p.m.Get(agency, id)
	if !ok || v.State != core.StateAnswered {
		p.t.Fatalf("bystander %s: %+v", id, v)
	}
	d.push(dialog.RemoteBye{})
	if v := p.waitEnded(id); v.Status != core.StatusCompleted || v.Reason != "" || v.EndedBy != core.EndedByRemote {
		p.t.Fatalf("bystander ended %s/%q/%s", v.Status, v.Reason, v.EndedBy)
	}
}

// expectInternalError checks the victim ended status/internal_error/system with exactly
// one hangup, a Q.850 41 internal_error CANCEL or BYE, and nothing leaked.
func (p *panicRig) expectInternalError(id string, d *fakeDialog, answered bool, component string) {
	p.t.Helper()
	var sent []string
	if answered {
		r := wantBye(p.rig, d)
		sent = append(sent, r.Text)
		if r.Cause != 41 {
			p.t.Fatalf("BYE reason %+v", r)
		}
		d.push(dialog.ByeCompleted{Code: 200})
	} else {
		r := wantCancel(p.rig, d)
		sent = append(sent, r.Text)
		if r.Cause != 41 {
			p.t.Fatalf("CANCEL reason %+v", r)
		}
		d.push(dialog.Canceled{Code: 487})
	}
	if sent[0] != "internal_error" {
		p.t.Fatalf("Reason text %q", sent[0])
	}
	want := core.StatusFailed
	if answered {
		want = core.StatusCompleted
	}
	eventually(p.t, "victim ended", func() bool { v, ok := p.m.Get(agency, id); return ok && v.Ended() })
	v, _ := p.m.Get(agency, id)
	if v.Status != want || v.Reason != core.ReasonInternalError || v.EndedBy != core.EndedBySystem || v.Answered != answered {
		p.t.Fatalf("victim ended %s/%q/%s answered=%v", v.Status, v.Reason, v.EndedBy, v.Answered)
	}
	h := p.oneHangup(id)
	if h.Status != want || h.Reason != core.ReasonInternalError {
		p.t.Fatalf("hangup %s/%q", h.Status, h.Reason)
	}
	if n := p.panics(component); n != 1 {
		p.t.Fatalf("sip_panics_total{component=%q} = %v, want 1", component, n)
	}
}

func victimReq() DialRequest {
	req := baseReq()
	req.To = victimTo
	return req
}

func isVictim(ev callbacks.Event, name callbacks.EventName) bool {
	if ev.Name() != name {
		return false
	}
	switch e := ev.(type) {
	case *callbacks.Answer:
		return e.To == victimTo
	case *callbacks.Hangup:
		return e.To == victimTo
	}
	return false
}

// A panic on the call actor ends only that call with internal_error (failure-mapping
// rule 1: BYE after answer, CANCEL before), releases its resources, counts
// sip_panics_total{component="session"} once, and leaves another call running
// (readiness review S3).
func TestActorPanicEndsOnlyThatCall(t *testing.T) {
	t.Run("after_answer", func(t *testing.T) {
		p := newPanicRig(t)
		bid, bd, _ := p.bystander()
		p.cbs.mu.Lock()
		p.cbs.panicOn, p.cbs.left = func(ev callbacks.Event) bool { return isVictim(ev, callbacks.EventAnswer) }, 1
		p.cbs.mu.Unlock()
		id, d := p.connect(victimReq())
		d.push(answered(sdp.PCMA, false))
		p.expectInternalError(id, d, true, core.ComponentSession)
		p.endBystander(bid, bd)
		p.checkReleased()
	})
	t.Run("before_answer_before_dial_returns", func(t *testing.T) {
		p := newPanicRig(t)
		bid, bd, _ := p.bystander()
		p.cbs.mu.Lock()
		p.cbs.beginP = 1 // the victim's first 1xx: Dial has no answer yet
		p.cbs.mu.Unlock()
		d, out := p.startDial(victimReq())
		d.push(dialog.Provisional{Code: 180})
		o := waitOutcome(t, out)
		if o.err != nil {
			t.Fatalf("Dial after a panic at the first 1xx: %v (want the call, ending)", o.err)
		}
		p.expectInternalError(o.view.ID, d, false, core.ComponentSession)
		p.endBystander(bid, bd)
		p.checkReleased()
	})
	t.Run("again_while_ending", func(t *testing.T) {
		// Every answer and hangup of the victim panics: the call cannot end cleanly and
		// is aborted, but it still ends, Dial and the actor return and nothing leaks.
		p := newPanicRig(t)
		bid, bd, _ := p.bystander()
		p.cbs.mu.Lock()
		p.cbs.panicOn, p.cbs.left = func(ev callbacks.Event) bool {
			return isVictim(ev, callbacks.EventAnswer) || isVictim(ev, callbacks.EventHangup)
		}, -1
		p.cbs.mu.Unlock()
		id, d := p.connect(victimReq())
		d.push(answered(sdp.PCMA, false))
		if r := wantBye(p.rig, d); r.Cause != 41 || r.Text != "internal_error" {
			t.Fatalf("BYE reason %+v", r)
		}
		d.push(dialog.ByeCompleted{Code: 200})
		eventually(t, "victim ended", func() bool { v, ok := p.m.Get(agency, id); return ok && v.Ended() })
		if v, _ := p.m.Get(agency, id); v.Reason != core.ReasonInternalError {
			t.Fatalf("victim %+v", v)
		}
		if n := p.panics(core.ComponentSession); n != 2 {
			t.Fatalf("sip_panics_total = %v, want 2", n)
		}
		p.endBystander(bid, bd)
		p.checkReleased()
	})
}

// A panic in a goroutine the call owns (media bridge, socket dial, RTP stream, media
// socket) ends that call with internal_error and counts it under its component; another
// call carries on (readiness review S3).
func TestCallGoroutinePanicEndsOnlyThatCall(t *testing.T) {
	pe := func(component string) *core.PanicError {
		return core.NewPanicError(component, "injected panic")
	}
	cases := []struct {
		name      string
		component string
		mods      []func(*Config, *Deps)
		// run answers the victim and makes its goroutine panic.
		run func(p *panicRig, d *fakeDialog)
	}{
		{"media_bridge", core.ComponentMedia, nil, func(p *panicRig, d *fakeDialog) {
			p.bridges.next.Store(true)
			p.answer(d)
		}},
		{"socket_dial", core.ComponentWS, nil, func(p *panicRig, d *fakeDialog) {
			p.socks.next.Store(true)
			d.push(answered(sdp.PCMA, false))
		}},
		{"rtp_stream", core.ComponentRTP, nil, func(p *panicRig, d *fakeDialog) {
			b := p.answer(d)
			p.streams.latest().err.Store(pe(core.ComponentRTP))
			b.result <- media.ErrTrunkClosed
		}},
		{"media_socket", core.ComponentWS, nil, func(p *panicRig, d *fakeDialog) {
			b := p.answer(d)
			b.result <- fmt.Errorf("%w: %w", media.ErrStreamLost, pe(core.ComponentWS))
		}},
		{"media_socket_with_reconnect", core.ComponentWS, []func(*Config, *Deps){withReconnect(10*time.Second, 3)}, func(p *panicRig, d *fakeDialog) {
			b := p.answer(d)
			b.lost <- pe(core.ComponentWS) // no reconnect: the socket broke, not the network
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newPanicRig(t, tc.mods...)
			bid, bd, _ := p.bystander()
			id, d := p.connect(victimReq())
			tc.run(p, d)
			p.expectInternalError(id, d, true, tc.component)
			if tc.name == "media_socket_with_reconnect" && p.socks.dials() != 2 {
				t.Fatalf("dials %d: the call reconnected after a panic", p.socks.dials())
			}
			p.endBystander(bid, bd)
			p.checkReleased()
		})
	}
}

// panicOffers panics in the inbound offer goroutine.
type panicOffers struct{}

func (panicOffers) Offer(context.Context, callbacks.Consumer, string, *callbacks.InboundOffer) (callbacks.OfferAnswer, callbacks.OfferStats, error) {
	panic("injected panic posting the inbound offer")
}

// A panic in an inbound call's offer goroutine refuses that call with 500 and
// failed/internal_error, counted under component inbound (readiness review S3).
func TestInboundOfferPanicRejectsThatCall(t *testing.T) {
	var mt *telemetry.Metrics
	r := newInRig(t, withMetrics(t, &mt), func(_ *Config, d *Deps) { d.Offers = panicOffers{} })
	d := newFakeInDialog()
	tgt, _ := r.trunks.Target(core.TrunkKey{Consumer: agency, ID: trunkID})
	r.m.AcceptInbound(d, InboundRoute{DID: testDID(""), Trunk: tgt, To: testDID("").Number, From: "+919812345678"})
	eventually(t, "500", func() bool { rj := d.rejected(); return len(rj) == 1 && rj[0] == 500 })
	var st *callbacks.InboundStatus
	eventually(t, "inbound-status", func() bool {
		r.cbs.mu.Lock()
		defer r.cbs.mu.Unlock()
		for _, e := range r.cbs.events {
			if ev, ok := e.(*callbacks.InboundStatus); ok {
				st = ev
			}
		}
		return st != nil
	})
	if st.Status != core.StatusFailed || st.Reason != core.ReasonInternalError || st.EndedBy != core.EndedBySystem {
		t.Fatalf("inbound-status %s/%q/%s", st.Status, st.Reason, st.EndedBy)
	}
	if v, ok := r.m.Get(agency, st.CallID); !ok || v.Reason != core.ReasonInternalError {
		t.Fatalf("view %+v", v)
	}
	if n := counterSum(t, mt, "sip_panics_total", map[string]string{"component": core.ComponentInbound}); n != 1 {
		t.Fatalf("sip_panics_total = %v", n)
	}
	r.checkReleased()
}

// A panic in the call's SIP dialog reaches the session as a terminal TransportError
// carrying the panic: the call ends internal_error (not transport_error), counted under
// component dialog, and another call carries on (readiness review S3).
func TestDialogPanicEndsOnlyThatCall(t *testing.T) {
	pe := func() error { return core.NewPanicError(core.ComponentDialog, "injected panic") }
	t.Run("after_answer", func(t *testing.T) {
		p := newPanicRig(t)
		bid, bd, _ := p.bystander()
		id, d := p.connect(victimReq())
		p.answer(d)
		d.push(dialog.TransportError{Err: pe(), Answered: true})
		p.expectInternalError(id, d, true, core.ComponentDialog)
		p.endBystander(bid, bd)
		p.checkReleased()
	})
	t.Run("before_answer", func(t *testing.T) {
		p := newPanicRig(t)
		bid, bd, _ := p.bystander()
		id, d := p.connect(victimReq())
		d.push(dialog.TransportError{Err: pe()})
		p.expectInternalError(id, d, false, core.ComponentDialog)
		p.endBystander(bid, bd)
		p.checkReleased()
	})
	t.Run("before_dial_returns", func(t *testing.T) {
		p := newPanicRig(t)
		d, out := p.startDial(victimReq())
		d.push(dialog.TransportError{Err: pe()})
		o := waitOutcome(t, out)
		if o.err != nil {
			t.Fatalf("Dial after a dialog panic before any 1xx: %v (want the call, ending)", o.err)
		}
		p.expectInternalError(o.view.ID, d, false, core.ComponentDialog)
		p.checkReleased()
	})
}

// panicInfoDialog is an inbound dialog whose Info panics: it stands for a bug in
// AcceptInbound after the channel lease and the RTP ports were taken, before the call owns
// them.
type panicInfoDialog struct{ *fakeInDialog }

func (panicInfoDialog) Info() dialog.IncomingCall { panic("injected panic reading the dialog") }

// A panic in AcceptInbound after the channel lease and the RTP port pair were taken, but
// before the call owns them, releases both (review D5): the panic is contained by the
// router (the trunk gets 500), and a crafted INVITE that trips such a bug at line rate must
// not use up the channel pool and the inbound unconfirmed-call cap.
func TestInboundPanicBeforeOwnershipReleasesLeaseAndPorts(t *testing.T) {
	r := newInRig(t)
	tgt, _ := r.trunks.Target(core.TrunkKey{Consumer: agency, ID: trunkID})
	for range 3 {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("injected panic did not reach the caller")
				}
			}()
			r.m.AcceptInbound(panicInfoDialog{newFakeInDialog()}, InboundRoute{DID: testDID(""), Trunk: tgt, To: testDID("").Number, From: "+919812345678"})
		}()
	}
	if got := r.alloc.allocated.Load(); got != 3 {
		t.Fatalf("%d port pairs allocated, want 3", got)
	}
	r.checkReleased()
}

type panicAllocator struct{}

func (panicAllocator) Allocate() (MediaStream, error) {
	panic("injected panic allocating the RTP ports")
}

// TestPanicBeforeTheActorReleasesTheChannel: a panic in Dial between the channel lease and the
// start of the call's actor (contained by the control server, which answers 500) gives back
// what was taken so far, or each one costs a channel until the edge restarts.
func TestPanicBeforeTheActorReleasesTheChannel(t *testing.T) {
	r := newRig(t, func(_ *Config, d *Deps) { d.Streams = panicAllocator{} })
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("injected panic did not reach the caller")
			}
		}()
		_, _ = r.m.Dial(context.Background(), agency, baseReq())
	}()
	r.checkReleased()

	// Registered, but not started.
	tgt, _ := r.trunks.Target(core.TrunkKey{Consumer: agency, ID: trunkID})
	lease, err := r.lim.AcquireOutbound(context.Background(), agency, tgt.Limits())
	if err != nil {
		t.Fatal(err)
	}
	stream, err := r.alloc.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	c := r.m.newCall(context.Background(), core.DirectionOutbound, r.m.cfg.Consumers[agency], baseReq(), tgt, lease, stream)
	if err := r.m.register(c.e); err != nil {
		t.Fatal(err)
	}
	u := unstarted{m: r.m, lease: lease, stream: stream, call: c, registered: true}
	u.release()
	r.checkReleased()
	if v, ok := r.m.Get(agency, c.e.id); ok {
		t.Errorf("a call that never started is kept as %s", v.State)
	}
}
