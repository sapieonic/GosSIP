package session

import (
	"context"
	"errors"
	"net/netip"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/journal"
	"github.com/sapieonic/gossip/internal/limits"
	"github.com/sapieonic/gossip/internal/rtp"
	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
)

// faults decides which use of a dependency by a call's actor panics: the at-th one, or the
// next ones named in plan, in that order.
type faults struct {
	mu    sync.Mutex
	n, at int
	plan  []string
	fired []string
}

func (f *faults) hit(name string) {
	f.mu.Lock()
	f.n++
	fire := f.n == f.at
	if len(f.plan) > 0 && f.plan[0] == name {
		f.plan, fire = f.plan[1:], true
	}
	if fire {
		f.fired = append(f.fired, name)
	}
	f.mu.Unlock()
	if fire {
		panic("injected panic in " + name)
	}
}

func (f *faults) set(plan ...string) { f.mu.Lock(); f.plan = plan; f.mu.Unlock() }

func (f *faults) hits() int { f.mu.Lock(); defer f.mu.Unlock(); return f.n }

func (f *faults) panicked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.fired...)
}

// The wrappers below put a fault in front of what the actor calls.

type faultClock struct {
	Clock
	f *faults
}

// onActor: the clock is also read by others. The reading in Manager.retire, the actor's last
// act, is left alone.
func onActor() bool {
	st := string(debug.Stack())
	return strings.Contains(st, "(*call).") && !strings.Contains(st, ").retire(")
}

func (c faultClock) Now() time.Time {
	if onActor() {
		c.f.hit("clock.Now")
	}
	return c.Clock.Now()
}

func (c faultClock) AfterFunc(d time.Duration, f func()) Timer {
	if onActor() {
		c.f.hit("clock.AfterFunc")
	}
	return c.Clock.AfterFunc(d, f)
}

// faultDialog also ends as the trunk would: a CANCEL or BYE brings the dialog's last event.
type faultDialog struct {
	*fakeDialog
	f *faults
}

func (d faultDialog) Events() <-chan dialog.Event {
	d.f.hit("dialog.Events")
	return d.fakeDialog.Events()
}
func (d faultDialog) Cancel(r sip.Reason) {
	d.f.hit("dialog.Cancel")
	d.fakeDialog.Cancel(r)
	d.push(dialog.Canceled{Code: 487})
}
func (d faultDialog) Abandon() { d.f.hit("dialog.Abandon"); d.fakeDialog.Abandon() }
func (d faultDialog) Bye(r sip.Reason) error {
	d.f.hit("dialog.Bye")
	err := d.fakeDialog.Bye(r)
	d.push(dialog.ByeCompleted{Code: 200})
	return err
}

type faultUAC struct {
	UAC
	f *faults
}

func (u faultUAC) Invite(ctx context.Context, t dialog.Target, p dialog.InviteParams) (Dialog, error) {
	u.f.hit("uac.Invite")
	d, err := u.UAC.Invite(ctx, t, p)
	if err != nil {
		return nil, err
	}
	return faultDialog{d.(*fakeDialog), u.f}, nil
}

// faultInDialog refuses a BYE before the 200, and a second final response, as the SIP layer does.
type faultInDialog struct {
	*fakeInDialog
	f *faults
}

func (d faultInDialog) Ringing() error { d.f.hit("inbound.Ringing"); return d.fakeInDialog.Ringing() }
func (d faultInDialog) Record() dialog.Record {
	d.f.hit("inbound.Record")
	return d.fakeInDialog.Record()
}
func (d faultInDialog) Accept(m *sdp.Session, c []sdp.Codec) (sdp.Negotiated, error) {
	d.f.hit("inbound.Accept")
	return d.fakeInDialog.Accept(m, c)
}
func (d faultInDialog) Reject(code int, r sip.Reason, extra ...siplib.Header) error {
	d.f.hit("inbound.Reject")
	if d.acceptCount() > 0 || len(d.rejected()) > 0 {
		return dialog.ErrTerminated
	}
	return d.fakeInDialog.Reject(code, r, extra...)
}
func (d faultInDialog) Bye(r sip.Reason) error {
	d.f.hit("inbound.Bye")
	if d.acceptCount() == 0 {
		return dialog.ErrNotAnswered
	}
	err := d.fakeInDialog.Bye(r)
	d.push(dialog.ByeCompleted{Code: 200})
	return err
}

type faultStream struct {
	MediaStream
	f *faults
}

func (s faultStream) SetSource(src rtp.FrameSource) {
	s.f.hit("stream.SetSource")
	s.MediaStream.SetSource(src)
}
func (s faultStream) Stats() rtp.Stats { s.f.hit("stream.Stats"); return s.MediaStream.Stats() }
func (s faultStream) LocalAddr() netip.AddrPort {
	s.f.hit("stream.LocalAddr")
	return s.MediaStream.LocalAddr()
}
func (s faultStream) SetRemote(r rtp.Remote) {
	s.f.hit("stream.SetRemote")
	s.MediaStream.SetRemote(r)
}
func (s faultStream) Start()       { s.f.hit("stream.Start"); s.MediaStream.Start() }
func (s faultStream) Close() error { s.f.hit("stream.Close"); return s.MediaStream.Close() }

type faultAlloc struct {
	StreamAllocator
	f *faults
}

func (a faultAlloc) Allocate() (MediaStream, error) {
	a.f.hit("allocate")
	s, err := a.StreamAllocator.Allocate()
	return faultStream{s, a.f}, err
}

type faultLease struct {
	limits.InboundLease
	f *faults
}

func (l faultLease) Release() { l.f.hit("lease.Release"); l.InboundLease.Release() }
func (l faultLease) Confirm() { l.f.hit("lease.Confirm"); l.InboundLease.Confirm() }

type outLease struct{ limits.Lease }

func (outLease) Confirm() {}

type faultLimits struct {
	Limiter
	f *faults
}

func (l faultLimits) AcquireOutbound(ctx context.Context, c core.ConsumerID, t limits.Trunk) (limits.Lease, error) {
	x, err := l.Limiter.AcquireOutbound(ctx, c, t)
	return faultLease{outLease{x}, l.f}, err
}
func (l faultLimits) AcquireInbound(c core.ConsumerID, t limits.Trunk) (limits.InboundLease, error) {
	x, err := l.Limiter.AcquireInbound(c, t)
	return faultLease{x, l.f}, err
}

type faultCallbacks struct {
	*fakeCallbacks
	f *faults
}

func (c faultCallbacks) BeginCall(id string, cfg callbacks.CallConfig) {
	c.f.hit("callbacks.BeginCall")
	c.fakeCallbacks.BeginCall(id, cfg)
}

// Emit panics before or after it has taken the event.
func (c faultCallbacks) Emit(ev callbacks.Event) {
	name := "callbacks.Emit " + string(ev.Name())
	c.f.hit(name)
	c.fakeCallbacks.Emit(ev)
	c.f.hit(name + " (late)")
}
func (c faultCallbacks) EndCall(id string) int64 {
	c.f.hit("callbacks.EndCall")
	return c.fakeCallbacks.EndCall(id)
}

type faultJournal struct {
	f    *faults
	mu   sync.Mutex
	kept map[string]bool
}

func (j *faultJournal) Save(e journal.Entry) {
	j.f.hit("journal.Save")
	j.mu.Lock()
	defer j.mu.Unlock()
	j.kept[e.CallID] = true
}
func (j *faultJournal) Delete(id string) {
	j.f.hit("journal.Delete")
	j.mu.Lock()
	defer j.mu.Unlock()
	delete(j.kept, id)
}
func (j *faultJournal) left() int { j.mu.Lock(); defer j.mu.Unlock(); return len(j.kept) }

// faultRig is a rig in which any dependency the actor uses can panic.
type faultRig struct {
	*inRig
	f       *faults
	journal *faultJournal
}

func newFaultRig(t *testing.T) *faultRig {
	t.Helper()
	f := &faults{}
	r := &faultRig{f: f, journal: &faultJournal{f: f, kept: map[string]bool{}}}
	r.inRig = newInRig(t, func(_ *Config, d *Deps) {
		d.Clock = faultClock{d.Clock, f}
		d.UAC = faultUAC{d.UAC, f}
		d.Streams = faultAlloc{d.Streams, f}
		d.Limits = faultLimits{d.Limits, f}
		d.Callbacks = faultCallbacks{d.Callbacks.(*fakeCallbacks), f}
		d.Journal = r.journal
	})
	return r
}

// reach waits until the call is in state st or has ended, and settles.
func (r *faultRig) reach(st core.CallState) {
	r.t.Helper()
	eventually(r.t, "state "+string(st), func() bool {
		for _, c := range r.m.liveCalls() {
			if v, _ := c.e.snapshot(); v.State != st {
				return false
			}
		}
		return true
	})
	r.settle()
}

// settle gives the actors time to stop using their dependencies. On a busy machine it can return
// early, so no result may depend on it.
func (r *faultRig) settle() {
	last, same := -1, 0
	for same < 3 {
		time.Sleep(300 * time.Microsecond)
		if n := r.f.hits(); n != last {
			last, same = n, 0
			continue
		}
		same++
	}
}

func (r *faultRig) hangUpAll() {
	for _, c := range r.m.liveCalls() {
		_, _ = r.m.Hangup(agency, c.e.id)
	}
}

// dial starts a dial; a panic that leaves Dial (contained by the control server) is an error.
func (r *faultRig) dial() (*fakeDialog, <-chan dialOutcome) {
	r.t.Helper()
	out := make(chan dialOutcome, 1)
	go func() {
		var o dialOutcome
		defer func() {
			if v := recover(); v != nil {
				o.err = core.NewPanicError("control", v)
			}
			out <- o
		}()
		o.view, o.err = r.m.Dial(context.Background(), agency, baseReq())
	}()
	select {
	case d := <-r.uac.dlgs:
		r.settle()
		return d, out
	case o := <-out:
		out <- o
		return nil, out
	case <-time.After(5 * time.Second):
		r.t.Fatal("neither an INVITE nor an answer from Dial")
		return nil, nil
	}
}

func (r *faultRig) finals(id string) (evs []callbacks.Event) {
	r.cbs.mu.Lock()
	defer r.cbs.mu.Unlock()
	for _, e := range r.cbs.events {
		if n := e.Name(); (n == callbacks.EventHangup || n == callbacks.EventInboundStatus) && (id == "" || e.Header().CallID == id) {
			evs = append(evs, e)
		}
	}
	return evs
}

// distinct counts events as a consumer does: a repeat of one has its event_id.
func distinct(evs []callbacks.Event) int {
	seen := map[callbacks.Event]bool{}
	for _, e := range evs {
		seen[e] = true
	}
	return len(seen)
}

// checkClean: no call, lease, port or journal entry is left.
func (r *faultRig) checkClean() {
	r.t.Helper()
	r.checkReleased()
	if n := r.journal.left(); n != 0 {
		r.t.Errorf("%d journal entries left: a restart would end the call a second time", n)
	}
}

// TestOnePanicAnywhereOutbound puts one panic into every use of a dependency by an outbound
// call's actor, one run per use. Whatever it hits, Dial answers, the call ends and gives
// everything back, the trunk leg is ended, and the consumer gets one hangup callback for a
// call it was told of and none for one it was not.
func TestOnePanicAnywhereOutbound(t *testing.T) {
	ring := dialog.Provisional{Code: 180}
	scenarios := map[string]func(r *faultRig, d *fakeDialog){
		"answered, trunk hangs up": func(r *faultRig, d *fakeDialog) {
			d.push(ring)
			r.reach(core.StateRinging)
			d.push(answered(sdp.PCMA, false))
			r.reach(core.StateAnswered)
			d.push(dialog.RemoteBye{})
		},
		"answered, consumer hangs up": func(r *faultRig, d *fakeDialog) {
			d.push(answered(sdp.PCMA, false))
			r.reach(core.StateAnswered)
			r.hangUpAll()
		},
		"cancelled while ringing": func(r *faultRig, d *fakeDialog) { d.push(ring); r.reach(core.StateRinging); r.hangUpAll() },
		"busy":                    func(_ *faultRig, d *fakeDialog) { d.push(dialog.Failed{Code: 486, Q850: 17}) },
		"ringing, then busy": func(r *faultRig, d *fakeDialog) {
			d.push(ring)
			r.reach(core.StateRinging)
			d.push(dialog.Failed{Code: 486, Q850: 17})
		},
		"no response": func(r *faultRig, _ *fakeDialog) { r.clock.Advance(DefaultDialResponseTimeout) },
	}
	for name, run := range scenarios {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			at := 1
			for ; outboundPanic(t, at, run); at++ { //nolint:revive // the work is in the condition
			}
			if at < 10 {
				t.Fatalf("only %d uses of a dependency", at-1)
			}
		})
	}
}

// outboundPanic runs one call with a panic in the at-th use; false when there were fewer.
func outboundPanic(t *testing.T, at int, run func(*faultRig, *fakeDialog)) bool {
	t.Helper()
	r := newFaultRig(t)
	r.f.at = at
	d, out := r.dial()
	if d != nil {
		run(r, d)
		r.settle()
	}
	r.hangUpAll() // for a panic that came after the call had connected
	o := waitDial(t, out)
	r.checkClean()
	fired := r.f.panicked()
	if len(fired) == 0 {
		return false
	}
	var (
		pf    *Pre1xxFailure
		e     *Error
		known = o.view.ID
	)
	if errors.As(o.err, &e) && e.Details["call_id"] != nil {
		known = e.Details["call_id"].(string)
	}
	if n := distinct(r.finals("")); (known == "" && n != 0) || (known != "" && (n != 1 || distinct(r.finals(known)) != 1)) {
		t.Errorf("use %d, %v: %d hangup callbacks for call %q (Dial: %v)", at, fired, n, known, o.err)
	}
	if d == nil {
		return true // no INVITE
	}
	if known == "" && !errors.As(o.err, &pf) {
		t.Errorf("use %d, %v: Dial = %v, which denies the INVITE", at, fired, o.err)
	}
	if !d.ended() {
		t.Errorf("use %d, %v: the trunk leg is still up", at, fired)
	}
	return true
}

// TestOnePanicAnywhereInbound is the same for an inbound call: the caller always gets a final
// response, and the consumer one inbound-status callback.
func TestOnePanicAnywhereInbound(t *testing.T) {
	timeout := &callbacks.OfferError{Kind: callbacks.OfferTimeout, Err: errors.New("no answer")}
	scenarios := map[string]struct {
		clip  string
		offer offerResult
	}{
		"answered":        {offer: offerResult{ans: streamAnswer(), stats: okStats()}},
		"rejected":        {offer: offerResult{ans: callbacks.OfferAnswer{Action: callbacks.ActionReject, SIPStatus: 603}}},
		"no offer answer": {offer: offerResult{err: timeout}},
		"fallback":        {clip: "closed", offer: offerResult{err: timeout}},
	}
	for name, sc := range scenarios {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			at := 1
			for ; inboundPanic(t, at, sc.clip, sc.offer); at++ { //nolint:revive // the work is in the condition
			}
			if at < 10 {
				t.Fatalf("only %d uses of a dependency", at-1)
			}
		})
	}
}

func inboundPanic(t *testing.T, at int, clip string, offer offerResult) bool {
	t.Helper()
	r := newFaultRig(t)
	r.f.at = at
	d, refused := r.incoming(clip)
	if !refused {
		gone := func() bool { return r.m.Active() == 0 }
		eventually(t, "an offer", func() bool { return len(r.offers.calls) > 0 || gone() })
		if len(r.offers.calls) > 0 {
			(<-r.offers.calls).reply <- offer
		}
		eventually(t, "a final response", func() bool { return d.acceptCount() > 0 || gone() })
		if d.acceptCount() > 0 {
			d.push(answered(sdp.PCMA, false))
			r.reach(core.StateAnswered)
			d.push(dialog.RemoteBye{})
			r.settle()
		}
		r.hangUpAll()
	}
	r.checkClean()
	fired := r.f.panicked()
	if len(fired) == 0 {
		return false
	}
	if refused {
		return true // the panic left AcceptInbound: the router answers 500
	}
	if n := distinct(r.finals("")); n != 1 {
		t.Errorf("use %d, %v: %d inbound-status callbacks", at, fired, n)
	}
	if d.acceptCount() == 0 && len(d.rejected()) == 0 {
		t.Errorf("use %d, %v: the INVITE has no final response", at, fired)
	}
	return true
}

// incoming delivers an inbound call; refused reports a panic that left AcceptInbound.
func (r *faultRig) incoming(clip string) (d *fakeInDialog, refused bool) {
	d = newFakeInDialog()
	defer func() { refused = recover() != nil }()
	tgt, _ := r.trunks.Target(core.TrunkKey{Consumer: agency, ID: trunkID})
	did := testDID(clip)
	r.m.AcceptInbound(faultInDialog{d, r.f}, InboundRoute{DID: did, Trunk: tgt, To: did.Number, From: "+919812345678"})
	return d, false
}

func (d *fakeDialog) ended() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.closed || d.abandoned || len(d.cancels)+len(d.byes) > 0
}

// TestInboundPanicTwiceStillAnswers: when rejecting an inbound call after a panic panics as
// well, the caller still gets a final response. A BYE would be refused, because the INVITE has
// none yet, and the caller would hear ringing until its own timer ends the call.
func TestInboundPanicTwiceStillAnswers(t *testing.T) {
	r := newFaultRig(t)
	r.f.set("callbacks.BeginCall", "clock.Now")
	d, _ := r.incoming("")
	r.checkClean()
	if got := d.rejected(); len(got) != 1 || got[0] != 500 {
		t.Fatalf("final responses %v, want one 500", got)
	}
	evs := r.finals("")
	if len(evs) != 1 {
		t.Fatalf("%d inbound-status callbacks", len(evs))
	}
	if st := evs[0].(*callbacks.InboundStatus); st.Status != core.StatusFailed || st.Reason != core.ReasonInternalError || st.SIPStatus != 500 {
		t.Errorf("inbound-status %s/%q sip %d", st.Status, st.Reason, st.SIPStatus)
	}
}

// TestFinalCallbackAfterPanic: a panic after the final callback does not send a second one; a
// panic inside Emit does not lose it. If Emit had taken the event already, the repeat is the
// same event, so it has the same event_id and the consumer drops it.
func TestFinalCallbackAfterPanic(t *testing.T) {
	for _, tc := range []struct {
		at   string
		want int
	}{
		{"callbacks.EndCall", 1},
		{"callbacks.Emit hangup", 1},
		{"callbacks.Emit hangup (late)", 2},
	} {
		t.Run(tc.at, func(t *testing.T) {
			r := newFaultRig(t)
			d, out := r.dial()
			d.push(answered(sdp.PCMA, false))
			o := waitDial(t, out)
			r.reach(core.StateAnswered)
			r.f.set(tc.at)
			d.push(dialog.RemoteBye{})
			r.checkClean()
			if got := r.f.panicked(); len(got) != 1 {
				t.Fatalf("panics %v", got)
			}
			evs := r.finals(o.view.ID)
			if len(evs) != tc.want {
				t.Fatalf("%d hangup callbacks, want %d", len(evs), tc.want)
			}
			if evs[0] != evs[len(evs)-1] {
				t.Error("the repeat is another event, so it has another event_id")
			}
			if h := evs[0].(*callbacks.Hangup); h.Status != core.StatusCompleted || h.EndedBy != core.EndedByRemote {
				t.Errorf("hangup %s/%q/%s", h.Status, h.Reason, h.EndedBy)
			}
		})
	}
}

// TestJournalDeleteAlwaysPanics: a journal that cannot remove entries does not cost the consumer
// the final callback, nor the edge the call's resources.
func TestJournalDeleteAlwaysPanics(t *testing.T) {
	always := slices.Repeat([]string{"journal.Delete"}, 50)
	final := func(t *testing.T, r *faultRig, id string) callbacks.Event {
		t.Helper()
		r.checkReleased()
		if n := len(r.f.panicked()); n < 2 {
			t.Fatalf("%d panics: Delete did not panic in both finish and abort", n)
		}
		evs := r.finals(id)
		if len(evs) != 1 {
			t.Fatalf("%d final callbacks, want 1", len(evs))
		}
		return evs[0]
	}
	t.Run("outbound", func(t *testing.T) {
		r := newFaultRig(t)
		d, out := r.dial()
		d.push(answered(sdp.PCMA, false))
		o := waitDial(t, out)
		r.reach(core.StateAnswered)
		r.f.set(always...)
		d.push(dialog.RemoteBye{})
		if h := final(t, r, o.view.ID).(*callbacks.Hangup); h.Status != core.StatusCompleted || h.EndedBy != core.EndedByRemote {
			t.Errorf("hangup %s/%q/%s", h.Status, h.Reason, h.EndedBy)
		}
	})
	t.Run("inbound", func(t *testing.T) {
		r := newFaultRig(t)
		d, _ := r.incoming("")
		(<-r.offers.calls).reply <- offerResult{ans: streamAnswer(), stats: okStats()}
		eventually(t, "our 200", func() bool { return r.journal.left() == 1 })
		d.push(answered(sdp.PCMA, false))
		r.reach(core.StateAnswered)
		r.f.set(always...)
		d.push(dialog.RemoteBye{})
		if h := final(t, r, "").(*callbacks.InboundStatus); h.Status != core.StatusCompleted || h.EndedBy != core.EndedByRemote {
			t.Errorf("inbound-status %s/%q/%s", h.Status, h.Reason, h.EndedBy)
		}
	})
}

// TestPanicBeforeInvite: a panic before the INVITE is not_sent. If ending the call for that
// panics too, the answer is an internal_error that allows another dial with the same key. It
// names no call, so no callback is sent about one.
func TestPanicBeforeInvite(t *testing.T) {
	r := newFaultRig(t)
	r.f.set("stream.LocalAddr")
	d, out := r.dial()
	o := waitDial(t, out)
	var pf *Pre1xxFailure
	if d != nil || !errors.As(o.err, &pf) || pf.Pre1xx.Transport != TransportError {
		t.Errorf("one panic: INVITE %v, Dial = %v, want not_sent", d != nil, o.err)
	}
	r.checkClean()

	r2 := newFaultRig(t)
	r2.f.set("stream.LocalAddr", "clock.Now")
	d, out = r2.dial()
	o = waitDial(t, out)
	var e *Error
	if d != nil || !errors.As(o.err, &e) || e.Code != core.ErrInternalError || e.InviteMaybeSent() || len(e.Details) != 0 {
		t.Errorf("two panics: INVITE %v, Dial = %#v", d != nil, o.err)
	}
	r2.checkClean()
	if n := len(r.finals("")) + len(r2.finals("")); n != 0 {
		t.Errorf("%d hangup callbacks for calls the consumer was not told of", n)
	}
}

// TestPanicEndingAFailedAttempt: the trunk refused the call and recording that panics. The
// refusal is known, so it is still the outcome; if it cannot be reported, the call failed in
// the edge and nothing of the refusal is left in its hangup callback.
func TestPanicEndingAFailedAttempt(t *testing.T) {
	busy := dialog.Failed{Code: 486, Q850: 17}
	r := newFaultRig(t)
	d, out := r.dial()
	r.f.set("clock.Now")
	d.push(busy)
	o := waitDial(t, out)
	var pf *Pre1xxFailure
	if !errors.As(o.err, &pf) || pf.Pre1xx.SIPStatus != 486 || pf.Pre1xx.Q850 != 17 {
		t.Errorf("one panic: Dial = %v, want the refusal", o.err)
	}
	r.checkClean()
	if n := len(r.finals("")); n != 0 {
		t.Errorf("one panic: %d hangup callbacks for an attempt without a 1xx", n)
	}

	r = newFaultRig(t)
	d, out = r.dial()
	r.f.set("clock.Now", "clock.Now")
	d.push(busy)
	o = waitDial(t, out)
	var e *Error
	if !errors.As(o.err, &e) || !e.InviteMaybeSent() {
		t.Fatalf("two panics: Dial = %v", o.err)
	}
	r.checkClean()
	evs := r.finals(e.Details["call_id"].(string))
	if len(evs) != 1 {
		t.Fatalf("two panics: %d hangup callbacks", len(evs))
	}
	if h := evs[0].(*callbacks.Hangup); h.Status != core.StatusFailed || h.Reason != core.ReasonInternalError || h.EndedBy != core.EndedBySystem || h.Q850 != nil {
		t.Errorf("two panics: hangup %+v", h.Outcome)
	}
}

// stoppingUAC stops the actor without an answer to Dial, as a bug in its ending would.
type stoppingUAC struct{ m **Manager }

func (u stoppingUAC) Invite(context.Context, dialog.Target, dialog.InviteParams) (Dialog, error) {
	c := (*u.m).liveCalls()[0]
	c.finishResources()
	c.retire()
	panic("injected panic after the call was retired")
}

// TestStoppedActorAnswersDial: run answers Dial when no ending did.
func TestStoppedActorAnswersDial(t *testing.T) {
	var m *Manager
	r := newRig(t, func(_ *Config, d *Deps) { d.UAC = stoppingUAC{&m} })
	m = r.m
	out := make(chan dialOutcome, 1)
	go func() {
		v, err := r.m.Dial(context.Background(), agency, baseReq())
		out <- dialOutcome{v, err}
	}()
	var e *Error
	if o := waitDial(t, out); !errors.As(o.err, &e) || !e.InviteMaybeSent() {
		t.Fatalf("Dial = %v", o.err)
	}
	r.checkReleased()
}
