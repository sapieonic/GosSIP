package session

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/limits"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/rtp"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/ws"
)

// gatedLimits blocks AcquireOutbound until released, so a test can act between the
// pre-INVITE checks and the registration of the call.
type gatedLimits struct {
	*fakeLimits
	entered chan struct{}
	release chan struct{}
}

func (g *gatedLimits) AcquireOutbound(ctx context.Context, c core.ConsumerID, t limits.Trunk) (limits.Lease, error) {
	g.entered <- struct{}{}
	<-g.release
	return g.fakeLimits.AcquireOutbound(ctx, c, t)
}

// TestDrainStartsWhileDialling: drain starts after a dial passed the draining check but
// before its call is registered. The dial is refused with draining, no INVITE is sent, and
// the channel lease and RTP ports it already held are released.
func TestDrainStartsWhileDialling(t *testing.T) {
	g := &gatedLimits{fakeLimits: &fakeLimits{}, entered: make(chan struct{}), release: make(chan struct{})}
	r := newRig(t, func(_ *Config, d *Deps) { d.Limits = g })
	errc := make(chan error, 1)
	go func() {
		_, err := r.m.Dial(context.Background(), agency, baseReq())
		errc <- err
	}()
	<-g.entered
	r.m.Drain(r.clock.Now().Add(time.Minute))
	close(g.release)
	select {
	case err := <-errc:
		if codeOf(err) != core.ErrDraining {
			t.Fatalf("dial = %v, want draining", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("dial hung")
	}
	if len(r.uac.dlgs) != 0 {
		t.Fatal("INVITE sent while draining")
	}
	if r.alloc.allocated.Load() != 1 {
		t.Fatalf("allocated %d port pairs, want 1 (the test needs the late path)", r.alloc.allocated.Load())
	}
	r.checkReleased()
}

type otherErrTrunks struct{ *fakeTrunks }

func (otherErrTrunks) Dialable(core.TrunkKey) error { return errors.New("registry broken") }

// TestDialInternalFailuresBeforeInvite: failures that are not the caller's fault (an
// unknown consumer, a trunk check or limiter error that is not a refusal) are
// internal_error, with nothing held afterwards and no INVITE.
func TestDialInternalFailuresBeforeInvite(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mod      func(*Config, *Deps)
		consumer core.ConsumerID
	}{
		{"unknown consumer", nil, "ghost"},
		{"trunk check error", func(_ *Config, d *Deps) { d.Trunks = otherErrTrunks{d.Trunks.(*fakeTrunks)} }, agency},
		{"limiter error", func(_ *Config, d *Deps) { d.Limits.(*fakeLimits).err = errors.New("limiter broken") }, agency},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mods []func(*Config, *Deps)
			if tc.mod != nil {
				mods = append(mods, tc.mod)
			}
			r := newRig(t, mods...)
			_, err := r.m.Dial(context.Background(), tc.consumer, baseReq())
			var e *Error
			if !errors.As(err, &e) || e.Code != core.ErrInternalError || e.Error() != "internal error" {
				t.Fatalf("Dial = %#v", err)
			}
			if tc.name != "unknown consumer" && e.Unwrap() == nil {
				t.Error("cause dropped")
			}
			if len(r.uac.dlgs) != 0 {
				t.Fatal("INVITE sent")
			}
			r.checkReleased()
		})
	}
}

type failingPresigner struct{}

func (failingPresigner) Presign(context.Context, recording.Location) (string, error) {
	return "", errors.New("credentials expired")
}

// TestRecordingURLEveryState: GET recording for every recording status, and a store that
// cannot presign.
func TestRecordingURLEveryState(t *testing.T) {
	setStatus := func(r *rig, id string, st RecordingStatus) {
		t.Helper()
		r.m.mu.Lock()
		defer r.m.mu.Unlock()
		ec, ok := r.m.ended.get(agency, id)
		if !ok || ec.view.Recording == nil {
			t.Fatal("no ended recorded call")
		}
		ec.view.Recording.Status = st
		ec.view.Recording.Key = "gossip/" + id + ".wav"
	}
	recorded := func(t *testing.T, mods ...func(*Config, *Deps)) (*rig, string) {
		r := newRig(t, mods...)
		req := baseReq()
		req.Record = true
		id, d := r.connect(req)
		r.answer(d)
		d.push(dialog.RemoteBye{})
		r.waitEnded(id)
		return r, id
	}
	t.Run("uploading", func(t *testing.T) {
		r, id := recorded(t)
		_, err := r.m.RecordingURL(context.Background(), agency, id)
		var e *Error
		if !errors.As(err, &e) || e.Code != core.ErrConflict || e.RetryAfterS != 10 {
			t.Fatalf("%#v", err)
		}
	})
	t.Run("failed", func(t *testing.T) {
		r, id := recorded(t)
		setStatus(r, id, RecordingFailed)
		_, err := r.m.RecordingURL(context.Background(), agency, id)
		var e *Error
		if !errors.As(err, &e) || e.Code != core.ErrConflict || e.RetryAfterS != 0 || e.Details["recording_status"] != "failed" {
			t.Fatalf("%#v", err)
		}
	})
	t.Run("uploaded", func(t *testing.T) {
		r, id := recorded(t)
		setStatus(r, id, RecordingUploaded)
		u, err := r.m.RecordingURL(context.Background(), agency, id)
		if err != nil || u == "" {
			t.Fatalf("%q %v", u, err)
		}
		if _, err := r.m.RecordingURL(context.Background(), voiceCore, id); codeOf(err) != core.ErrNotFound {
			t.Errorf("another consumer: %v", err)
		}
	})
	t.Run("presign fails", func(t *testing.T) {
		r, id := recorded(t, func(_ *Config, d *Deps) { d.Presigner = failingPresigner{} })
		setStatus(r, id, RecordingUploaded)
		_, err := r.m.RecordingURL(context.Background(), agency, id)
		if codeOf(err) != core.ErrInternalError || !errors.Is(err, err) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("no presigner", func(t *testing.T) {
		r, id := recorded(t, func(_ *Config, d *Deps) { d.Presigner = nil })
		setStatus(r, id, RecordingUploaded)
		if _, err := r.m.RecordingURL(context.Background(), agency, id); codeOf(err) != core.ErrInternalError {
			t.Fatalf("%v", err)
		}
	})
	t.Run("never recorded", func(t *testing.T) {
		r := newRig(t)
		id, d := r.connect(baseReq())
		if _, err := r.m.RecordingURL(context.Background(), agency, id); codeOf(err) != core.ErrNotFound {
			t.Fatalf("%v", err)
		}
		d.push(dialog.Failed{Code: 486})
		r.waitEnded(id)
	})
}

// TestStartRecordingRacesHangup: recording is requested while the call is being hung up,
// many times over. Whatever wins, the call ends once, every recorder that was started is
// closed and handed to the uploader exactly once, and a start that lost is refused.
func TestStartRecordingRacesHangup(t *testing.T) {
	for i := range 40 {
		r := newRig(t)
		id, d := r.connect(baseReq())
		r.answer(d)
		var (
			wg      sync.WaitGroup
			started bool
			recErr  error
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, started, recErr = r.m.StartRecording(agency, id)
		}()
		go func() {
			defer wg.Done()
			if _, err := r.m.Hangup(agency, id); err != nil {
				t.Errorf("hangup: %v", err)
			}
		}()
		wg.Wait()
		wantBye(r, d)
		d.push(dialog.ByeCompleted{Code: 200})
		v := r.waitEnded(id)
		recs := r.recs.all()
		switch {
		case recErr == nil && started:
			if len(recs) != 1 || recs[0].closed.Load() != 1 || len(r.ups.all()) != 1 || v.Recording == nil {
				t.Fatalf("run %d: started recording: %d recorders, %d uploads, view %+v", i, len(recs), len(r.ups.all()), v.Recording)
			}
		case recErr != nil:
			if codeOf(recErr) != core.ErrConflict || len(recs) != 0 {
				t.Fatalf("run %d: refused start %v with %d recorders", i, recErr, len(recs))
			}
		default:
			t.Fatalf("run %d: started=false without error", i)
		}
		r.oneHangup(id)
		r.checkReleased()
	}
}

// TestSameTickEndings: two endings due at the very same instant (fake clock) end the call
// once: one CANCEL or BYE, one hangup callback, resources released.
func TestSameTickEndings(t *testing.T) {
	t.Run("max_duration and drain deadline", func(t *testing.T) {
		r := newRig(t)
		req := baseReq()
		req.MaxDuration = 10 * time.Second
		id, d := r.connect(req)
		r.answer(d)
		r.m.Drain(r.clock.Now().Add(10 * time.Second))
		r.clock.Advance(10 * time.Second)
		wantBye(r, d)
		time.Sleep(20 * time.Millisecond)
		if n := len(d.byeReasons()); n != 1 {
			t.Fatalf("%d BYEs", n)
		}
		d.push(dialog.ByeCompleted{Code: 200})
		v := r.waitEnded(id)
		if v.Reason != core.ReasonMaxDuration && v.Reason != core.ReasonSystemShutdown {
			t.Fatalf("reason %s", v.Reason)
		}
		if h := r.oneHangup(id); h.Reason != v.Reason {
			t.Errorf("hangup reason %v, view %s", h.Reason, v.Reason)
		}
		r.checkReleased()
	})
	t.Run("ring timeout and drain deadline", func(t *testing.T) {
		r := newRig(t)
		req := baseReq()
		req.RingTimeout = 10 * time.Second
		id, d := r.connect(req)
		r.m.Drain(r.clock.Now().Add(10 * time.Second))
		r.clock.Advance(10 * time.Second)
		wantCancel(r, d)
		time.Sleep(20 * time.Millisecond)
		if n := len(d.cancelReasons()); n != 1 {
			t.Fatalf("%d CANCELs", n)
		}
		d.push(dialog.Canceled{Code: 487})
		v := r.waitEnded(id)
		if v.Reason != core.ReasonRingTimeout && v.Reason != core.ReasonSystemShutdown {
			t.Fatalf("reason %s", v.Reason)
		}
		r.oneHangup(id)
		r.checkReleased()
	})
	t.Run("max_duration and remote BYE", func(t *testing.T) {
		r := newRig(t)
		req := baseReq()
		req.MaxDuration = 10 * time.Second
		id, d := r.connect(req)
		r.answer(d)
		d.push(dialog.RemoteBye{})
		r.clock.Advance(10 * time.Second)
		v := r.waitEnded(id)
		if v.EndedBy != core.EndedByRemote && v.Reason != core.ReasonMaxDuration {
			t.Fatalf("view %+v", v)
		}
		if v.EndedBy == core.EndedByRemote && len(d.byeReasons()) != 0 {
			t.Error("BYE sent for a call the trunk already hung up")
		}
		if v.Reason == core.ReasonMaxDuration {
			d.push(dialog.ByeCompleted{Code: 200})
		}
		r.oneHangup(id)
		r.checkReleased()
	})
}

// TestHangupAndStartRecordingAfterTheActorEnds: requests for a call whose actor has
// finished are answered as gone (Hangup not found, StartRecording conflict), never hang.
func TestHangupAndStartRecordingAfterTheActorEnds(t *testing.T) {
	r := newRig(t)
	id, d := r.connect(baseReq())
	_, act, _ := r.m.lookup(agency, id)
	d.push(dialog.Failed{Code: 486})
	r.waitEnded(id)
	<-act.done
	if act.post(hangupReq{reply: make(chan CallView, 1)}) {
		t.Error("an ended actor accepted a request")
	}
	if _, err := r.m.Hangup(agency, id); codeOf(err) != core.ErrNotFound {
		t.Errorf("hangup: %v", err)
	}
	if _, _, err := r.m.StartRecording(agency, id); codeOf(err) != core.ErrConflict {
		t.Errorf("start recording: %v", err)
	}
}

func TestErrorContract(t *testing.T) {
	cause := errors.New("disk")
	e := &Error{Code: core.ErrConflict, RetryAfterS: 3, Details: map[string]any{"a": 1}, Err: cause}
	if e.Error() != "conflict" || e.ErrorCode() != core.ErrConflict || e.RetryAfterSeconds() != 3 ||
		e.ErrorDetails()["a"] != 1 || !errors.Is(e, cause) {
		t.Errorf("%+v", e)
	}
	e.Message = "custom"
	if e.Error() != "custom" {
		t.Error(e.Error())
	}
	pf := &Pre1xxFailure{CallID: "call_x", Pre1xx: Pre1xx{Transport: TransportResponse, SIPStatus: 429}}
	if pf.ErrorCode() != core.ErrRateLimited || pf.Error() != "call call_x failed before any 1xx: rate_limited" {
		t.Errorf("%s %s", pf.ErrorCode(), pf.Error())
	}
	ie := internalError("presigning", cause)
	if !errors.Is(ie, cause) || ie.Err.Error() != "presigning: disk" {
		t.Errorf("%v", ie.Err)
	}
	if internalError("plain", nil).Err.Error() != "plain" {
		t.Error("message-only cause")
	}
}

func TestConsumersFromConfig(t *testing.T) {
	got := ConsumersFromConfig(map[core.ConsumerID]config.Consumer{
		"agency": {ID: "agency", CallbackSecrets: []core.Secret{"s"}, InboundOfferURL: "https://a/offer",
			RecordingBucket: "b", RecordingPrefix: "p/", RecordingRegion: "r", RecordingBucketOwner: "111122223333"},
	})
	c := got["agency"]
	if len(got) != 1 || c.ID != "agency" || len(c.Secrets) != 1 || c.InboundOfferURL != "https://a/offer" ||
		c.RecordingBucket != "b" || c.RecordingPrefix != "p/" || c.RecordingRegion != "r" ||
		c.RecordingBucketOwner != "111122223333" {
		t.Errorf("%+v", got)
	}
}

// TestViewTimingsUnset: timings that do not apply are absent, not zero.
func TestViewTimingsUnset(t *testing.T) {
	var v CallView
	if _, ok := v.RingMS(); ok {
		t.Error("ring_ms without ringing")
	}
	if _, ok := v.DurationS(); ok {
		t.Error("duration_s of a live call")
	}
	if _, ok := v.TalkMS(); ok {
		t.Error("talk_ms without answer")
	}
	v.CreatedAt = time.Unix(100, 0)
	v.AnsweredAt = time.Unix(102, 0)
	if ms, ok := v.RingMS(); !ok || ms != 2000 {
		t.Errorf("ring_ms %d", ms)
	}
	// Clock skew never gives negative durations.
	v.State, v.EndedAt = core.StateEnded, time.Unix(101, 0)
	if ms, ok := v.TalkMS(); !ok || ms != 0 {
		t.Errorf("talk_ms with the end before the answer: %d", ms)
	}
	v.AnsweredAt = time.Time{}
	v.CreatedAt = time.Unix(105, 0)
	if ms, ok := v.RingMS(); !ok || ms != 0 {
		t.Errorf("ring_ms with the end before the creation: %d", ms)
	}
	if s, ok := v.DurationS(); !ok || s != 0 {
		t.Errorf("duration_s %d", s)
	}
}

// TestManyConsumersCallsAtTheLimitBoundary: with a limiter that admits exactly n calls,
// n concurrent dials succeed, the n+1th is refused unsent, and when one ends the next is
// admitted.
func TestManyConsumersCallsAtTheLimitBoundary(t *testing.T) {
	lim, err := limits.New(limits.Config{GlobalChannels: 3, Consumers: map[core.ConsumerID]limits.ConsumerQuota{
		agency: {Max: 3, CPS: 1000},
	}})
	if err != nil {
		t.Fatal(err)
	}
	r := newRig(t, func(_ *Config, d *Deps) { d.Limits = lim })
	var ids []string
	var dlgs []*fakeDialog
	for range 3 {
		id, d := r.connect(baseReq())
		ids, dlgs = append(ids, id), append(dlgs, d)
	}
	_, err = r.m.Dial(context.Background(), agency, baseReq())
	var qe *limits.QuotaError
	if !errors.As(err, &qe) || qe.Limit != limits.LimitConsumerChannels {
		t.Fatalf("4th call: %v", err)
	}
	if len(r.uac.dlgs) != 0 {
		t.Fatal("INVITE sent for the refused call")
	}
	dlgs[0].push(dialog.Failed{Code: 486})
	r.waitEndedNotIdle(ids[0])
	id, d := r.connect(baseReq())
	for _, x := range append(dlgs[1:], d) {
		x.push(dialog.Failed{Code: 486})
	}
	for _, x := range append(ids[1:], id) {
		r.waitEndedNotIdle(x)
	}
	eventually(t, "channels released", func() bool { return lim.ConsumerActive(agency) == 0 })
}

func (r *rig) waitEndedNotIdle(id string) {
	r.t.Helper()
	eventually(r.t, "call "+id+" ended", func() bool {
		v, ok := r.m.Get(agency, id)
		return ok && v.Ended()
	})
}

// TestRealAdaptersReturnNilOnError: the adapters over the real components return a nil
// interface (never a typed nil the caller would use) with the error, and the RTP allocator
// skips a port pair it cannot bind.
func TestRealAdaptersReturnNilOnError(t *testing.T) {
	sock, err := WSDialer{}.Dial(context.Background(), "ws://127.0.0.1:1/x", ws.Options{})
	if err == nil || sock != nil {
		t.Errorf("WSDialer to a closed port: %v, %v", sock, err)
	}
	sp, err := recording.NewSpool(recording.SpoolOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := SpoolRecorders{Spool: sp}.Start(recording.Meta{CallID: "bad"})
	if err == nil || rec != nil {
		t.Errorf("SpoolRecorders with an invalid call id: %v, %v", rec, err)
	}
	if _, err := (StorePresigner{}).Presign(context.Background(), recording.Location{}); err == nil {
		t.Error("presign without a store")
	}
	u, err := StorePresigner{Store: recording.NewMemStore()}.Presign(context.Background(), recording.Location{Region: "r", Bucket: "b", Key: "k"})
	if err != nil || u == "" {
		t.Errorf("presign: %q %v", u, err)
	}

	// The first pair of the pool is taken by someone else: the allocator moves on.
	var (
		busy net.PacketConn
		port int
	)
	for range 100 { // RTP pairs start on an even port
		c, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		if p := c.LocalAddr().(*net.UDPAddr).Port; p%2 == 0 && p < 65530 {
			busy, port = c, p
			break
		}
		_ = c.Close()
	}
	if busy == nil {
		t.Skip("no even ephemeral port")
	}
	defer func() { _ = busy.Close() }()
	pool, err := rtp.NewPortPool(port, port+3)
	if err != nil {
		t.Fatal(err)
	}
	a := &RTPAllocator{Pool: pool, Config: rtp.Config{BindIP: netip.MustParseAddr("127.0.0.1")}}
	s, err := a.Allocate()
	if err != nil {
		t.Skipf("next pair not bindable either: %v", err)
	}
	if got := s.LocalAddr().Port(); int(got) == port {
		t.Errorf("allocated the busy port %d", got)
	}
	if pool.Free() != 1 {
		t.Errorf("free pairs %d, want 1 (busy pair returned, one in use)", pool.Free())
	}
	_ = s.Close()
	_ = s.Close() // idempotent: the pair is released once
	if pool.Free() != 2 {
		t.Errorf("free pairs after close %d", pool.Free())
	}
	// Every pair busy: the attempts give up with the bind error.
	one, err := rtp.NewPortPool(port, port+1)
	if err != nil {
		t.Fatal(err)
	}
	if s, err := (&RTPAllocator{Pool: one, Config: rtp.Config{BindIP: netip.MustParseAddr("127.0.0.1")}, Attempts: 2}).Allocate(); err == nil || s != nil {
		t.Errorf("allocating only busy pairs: %v %v", s, err)
	}
	if one.Free() != 1 {
		t.Errorf("busy pair not returned to the pool: %d free", one.Free())
	}
}

// TestInboundRefusedWithoutLeaks: an inbound INVITE that cannot be taken (unknown
// consumer, no RTP ports, drain starting between the checks and the registration) gets a
// final refusal at once and holds nothing afterwards.
func TestInboundRefusedWithoutLeaks(t *testing.T) {
	t.Run("unknown consumer", func(t *testing.T) {
		r := newInRig(t)
		d := newFakeInDialog()
		did := testDID("")
		did.Consumer = "ghost"
		r.m.AcceptInbound(d, InboundRoute{DID: did})
		if got := d.rejected(); len(got) != 1 || got[0] != 480 {
			t.Fatalf("rejects %v", got)
		}
		r.checkReleased()
	})
	t.Run("no RTP ports", func(t *testing.T) {
		r := newInRig(t)
		r.alloc.err = rtp.ErrPoolExhausted
		d := newFakeInDialog()
		r.m.AcceptInbound(d, InboundRoute{DID: testDID("")})
		if got := d.rejected(); len(got) != 1 || got[0] != 503 || d.extra[0][0].Value() != "1" {
			t.Fatalf("rejects %v", got)
		}
		r.checkReleased()
	})
	t.Run("drain starts during admission", func(t *testing.T) {
		g := &gatedInLimits{fakeLimits: &fakeLimits{}, entered: make(chan struct{}), release: make(chan struct{})}
		r := newInRig(t, func(_ *Config, d *Deps) { d.Limits = g })
		d := newFakeInDialog()
		done := make(chan struct{})
		go func() { defer close(done); r.m.AcceptInbound(d, InboundRoute{DID: testDID("")}) }()
		<-g.entered
		r.m.Drain(r.clock.Now().Add(time.Minute))
		close(g.release)
		<-done
		if got := d.rejected(); len(got) != 1 || got[0] != 503 {
			t.Fatalf("rejects %v", got)
		}
		if len(r.offers.calls) != 0 {
			t.Fatal("offer sent")
		}
		eventually(t, "released", func() bool { return g.active.Load() == 0 && r.alloc.closed.Load() == r.alloc.allocated.Load() })
	})
}

type gatedInLimits struct {
	*fakeLimits
	entered chan struct{}
	release chan struct{}
}

func (g *gatedInLimits) AcquireInbound(c core.ConsumerID, t limits.Trunk) (limits.InboundLease, error) {
	g.entered <- struct{}{}
	<-g.release
	return g.fakeLimits.AcquireInbound(c, t)
}
