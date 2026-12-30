package session

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/limits"
	"github.com/sapieonic/gossip/internal/rtp"
	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
)

// TestPre1xxErrors runs every pre_1xx_errors row: Dial fails with the typed error, the call
// keeps its outcome for GET, no callback is sent, nothing leaks.
func TestDialPre1xxErrors(t *testing.T) {
	f := loadFixture(t)
	for _, row := range f.Pre1xxErrors {
		t.Run(row.ID, func(t *testing.T) {
			var r *rig
			var o dialOutcome
			var d *fakeDialog
			switch row.TransportResult {
			case TransportDNSFailure, TransportConnectFailure:
				r = newRig(t, func(_ *Config, d *Deps) {})
				r.uac.err = errors.New("dial tcp: connection refused")
				v, err := r.m.Dial(context.Background(), agency, baseReq())
				o = dialOutcome{v, err}
			default:
				r = newRig(t)
				var out <-chan dialOutcome
				d, out = r.startDial(baseReq())
				switch row.TransportResult {
				case TransportNoResponse:
					r.clock.Advance(DefaultDialResponseTimeout)
				case TransportError:
					d.push(dialog.TransportError{Err: dialog.ErrTimeout})
				case TransportResponse:
					ev := dialog.Failed{Code: *row.SIPStatus}
					if row.Q850 != nil {
						ev.Q850 = *row.Q850
					}
					if row.RetryAfterHeader != nil {
						ev.RetryAfter, ev.HasRetryAfter = time.Duration(*row.RetryAfterHeader)*time.Second, true
					}
					d.push(ev)
				}
				o = waitOutcome(t, out)
			}
			var pf *Pre1xxFailure
			if !errors.As(o.err, &pf) {
				t.Fatalf("error %v, want *Pre1xxFailure", o.err)
			}
			res := Pre1xxError(pf.Pre1xx)
			if res.Code != row.ExpectErrorCode || res.HTTPStatus != row.ExpectHTTPStatus {
				t.Fatalf("code %s/%d, want %s/%d", res.Code, res.HTTPStatus, row.ExpectErrorCode, row.ExpectHTTPStatus)
			}
			if pf.ErrorCode() != row.ExpectErrorCode {
				t.Fatalf("ErrorCode %s", pf.ErrorCode())
			}
			if (row.ExpectRetryAfterS == nil) != (res.RetryAfterS == 0) || (row.ExpectRetryAfterS != nil && *row.ExpectRetryAfterS != res.RetryAfterS) {
				t.Fatalf("retry_after_s %d, want %v", res.RetryAfterS, row.ExpectRetryAfterS)
			}
			v, ok := r.m.Get(agency, pf.CallID)
			if !ok || !v.Ended() {
				t.Fatalf("GET after pre-1xx failure: %v %+v", ok, v)
			}
			wantReason := core.ReasonNone
			if row.ExpectCallReason != nil {
				wantReason = *row.ExpectCallReason
			}
			if v.Status != row.ExpectCallStatus || v.Reason != wantReason || v.Answered {
				t.Fatalf("call %s/%q, want %s/%q", v.Status, v.Reason, row.ExpectCallStatus, wantReason)
			}
			if row.ExpectErrorSIPStatus != nil && v.SIPStatus != *row.ExpectErrorSIPStatus {
				t.Fatalf("view sip_status %d", v.SIPStatus)
			}
			if row.TransportResult == TransportNoResponse && !d.wasAbandoned() {
				t.Fatal("no Abandon after the dial response timeout")
			}
			if n := len(r.cbs.forCall(pf.CallID)); n != 0 || r.cbs.began(pf.CallID) {
				t.Fatalf("%d callbacks for a pre-1xx failure", n)
			}
			r.checkReleased()
		})
	}
}

func TestDialFirstResponse(t *testing.T) {
	t.Run("100 Trying keeps the first state", func(t *testing.T) {
		r := newRig(t)
		d, out := r.startDial(baseReq())
		d.push(dialog.Provisional{Code: 100})
		o := waitOutcome(t, out)
		if o.err != nil || o.view.State != core.StateDialing || !o.view.RingingAt.IsZero() {
			t.Fatalf("%v %+v", o.err, o.view)
		}
		if len(r.cbs.forCall(o.view.ID)) != 0 {
			t.Fatal("100 must not emit ringing")
		}
		d.push(dialog.Provisional{Code: 183})
		eventually(t, "ringing", func() bool { return len(r.cbs.forCall(o.view.ID)) == 1 })
		d.push(dialog.Provisional{Code: 180}) // ringing is sent once
		d.push(dialog.Failed{Code: 486})
		r.waitEnded(o.view.ID)
		names := r.cbs.names(o.view.ID)
		if len(names) != 2 || names[0] != "ringing" || names[1] != "hangup" {
			t.Fatalf("events %v", names)
		}
	})
	t.Run("unusable 2xx before any 1xx", func(t *testing.T) {
		// The 200 counts as the first 1xx: the call exists (201), then ends at once as
		// failed/media_not_acceptable without a sip_status (it is not a 488 refusal).
		r := newRig(t)
		d, out := r.startDial(baseReq())
		d.push(dialog.AnswerUnusable{Err: dialog.ErrAnswerSDP})
		o := waitOutcome(t, out)
		if o.err != nil {
			t.Fatalf("dial: %v", o.err)
		}
		v := r.waitEnded(o.view.ID)
		if v.Status != core.StatusFailed || v.Reason != core.ReasonMediaNotAcceptable || v.EndedBy != core.EndedBySystem || v.Answered || v.SIPStatus != 0 {
			t.Fatalf("view %+v", v)
		}
		if names := r.cbs.names(o.view.ID); len(names) != 1 || names[0] != "hangup" {
			t.Fatalf("events %v", names)
		}
	})
	t.Run("2xx before any 1xx", func(t *testing.T) {
		r := newRig(t)
		d, out := r.startDial(baseReq())
		d.push(answered(sdp.PCMU, false))
		o := waitOutcome(t, out)
		if o.err != nil || o.view.State != core.StateDialing {
			t.Fatalf("%v %s", o.err, o.view.State)
		}
		b := r.waitBridge()
		if b.cfg.Start == nil || string(b.cfg.Start.Codec) != "pcmu" {
			t.Fatalf("start frame %+v", b.cfg.Start)
		}
		names := r.cbs.names(o.view.ID)
		if len(names) != 1 || names[0] != "answer" {
			t.Fatalf("events %v", names)
		}
		if rem := r.alloc.last().remoteList(); len(rem) != 1 || rem[0].Encoding != rtp.ULaw || rem[0].PT != 0 {
			t.Fatalf("remote %+v", rem)
		}
	})
	t.Run("INVITE parameters", func(t *testing.T) {
		r := newRig(t)
		d, out := r.startDial(baseReq())
		d.push(dialog.Provisional{Code: 100})
		o := waitOutcome(t, out)
		if d.params.To != "+919812345678" || d.params.From != "+918045671234" || d.params.CallID != o.view.SIPCallID {
			t.Fatalf("params %+v", d.params)
		}
		if d.target.Auth == nil || d.target.Auth.Username != "u" || d.target.Host != "sip.carrier.test" || len(d.target.Addrs) != 1 {
			t.Fatalf("target %+v", d.target)
		}
		if len(d.params.Codecs) != 2 || d.params.Codecs[0] != sdp.PCMA {
			t.Fatalf("codecs %v", d.params.Codecs)
		}
		offer := string(d.params.Media.Offer(nil))
		if !contains(offer, "c=IN IP4 198.51.100.7") || !contains(offer, "m=audio 40000 ") {
			t.Fatalf("offer:\n%s", offer)
		}
	})
}

func contains(s, sub string) bool { return len(s) >= len(sub) && (s == sub || indexOf(s, sub) >= 0) }

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func asErr(t *testing.T, err error) *Error {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("error %v is not a *Error", err)
	}
	return e
}

func codeOf(err error) core.ErrorCode {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func TestDialRefusedBeforeInvite(t *testing.T) {
	tests := []struct {
		name  string
		setup func(r *rig, req *DialRequest)
		code  core.ErrorCode
		check func(t *testing.T, err error)
	}{
		{name: "unknown trunk", code: core.ErrNotFound,
			setup: func(_ *rig, req *DialRequest) { req.TrunkID = "nope" },
			check: func(t *testing.T, err error) {
				if d := asErr(t, err).Details; d["resource"] != "trunk" || d["id"] != "nope" {
					t.Fatalf("details %v", d)
				}
			}},
		{name: "destination not allowed", code: core.ErrDestinationNotAllowed,
			setup: func(_ *rig, req *DialRequest) { req.To = "+447700900123" }},
		{name: "draining", code: core.ErrDraining,
			setup: func(r *rig, _ *DialRequest) { r.m.Drain(r.clock.Now().Add(90 * time.Second)) },
			check: func(t *testing.T, err error) {
				if s := asErr(t, err).RetryAfterS; s != 90 {
					t.Fatalf("retry_after_s %d", s)
				}
			}},
		{name: "trunk down", code: core.ErrTrunkDown,
			setup: func(r *rig, _ *DialRequest) { r.trunks.down, r.trunks.interval = true, 15 },
			check: func(t *testing.T, err error) {
				if s := asErr(t, err).RetryAfterS; s != 15 {
					t.Fatalf("retry_after_s %d", s)
				}
			}},
		// A national-format trunk writes +91 0… as "00…" (national_0) and +91 00… as "00…"
		// (national): the carrier reads the international prefix and dials abroad although
		// the number matched +91. Such numbers are refused before any INVITE (ADR 0037).
		{name: "to that leaves the allowlist on a national_0 trunk", code: core.ErrInvalidRequest,
			setup: func(r *rig, req *DialRequest) { r.nationalTrunk(sip.FormatNational0); req.To = "+910441234567" },
			check: notDialable("to")},
		{name: "to that leaves the allowlist on a national trunk", code: core.ErrInvalidRequest,
			setup: func(r *rig, req *DialRequest) { r.nationalTrunk(sip.FormatNational); req.To = "+9100441234567" },
			check: notDialable("to")},
		{name: "from that reads as a foreign caller id", code: core.ErrInvalidRequest,
			setup: func(r *rig, req *DialRequest) { r.nationalTrunk(sip.FormatNational0); req.From = "+910447700900123" },
			check: notDialable("from")},
		{name: "destination checked before trunk down", code: core.ErrDestinationNotAllowed,
			setup: func(r *rig, req *DialRequest) { r.trunks.down = true; req.To = "+447700900123" }},
		{name: "record without bucket", code: core.ErrInvalidRequest,
			setup: func(r *rig, req *DialRequest) {
				c := r.m.cfg.Consumers[agency]
				c.RecordingBucket = ""
				r.m.cfg.Consumers[agency] = c
				req.Record = true
			}},
		{name: "RTP ports exhausted", code: core.ErrCapacityExceeded,
			setup: func(r *rig, _ *DialRequest) { r.alloc.err = rtp.ErrPoolExhausted }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			req := baseReq()
			tt.setup(r, &req)
			// A dial that is not refused waits for a 1xx that the fake trunk never sends.
			res := make(chan error, 1)
			go func() { _, err := r.m.Dial(context.Background(), agency, req); res <- err }()
			var err error
			select {
			case err = <-res:
			case <-time.After(5 * time.Second):
				t.Fatalf("Dial not refused: %d INVITE(s) sent", len(r.uac.dlgs))
			}
			if codeOf(err) != tt.code {
				t.Fatalf("error %v, want %s", err, tt.code)
			}
			if tt.check != nil {
				tt.check(t, err)
			}
			if len(r.uac.dlgs) != 0 {
				t.Fatal("INVITE sent")
			}
			r.checkReleased()
		})
	}
	t.Run("limits errors pass through", func(t *testing.T) {
		for _, lerr := range []error{&limits.QuotaError{Limit: limits.LimitConsumerChannels}, &limits.CapacityError{Limit: limits.LimitTrunkCPS}} {
			r := newRig(t)
			r.lim.err = lerr
			_, err := r.m.Dial(context.Background(), agency, baseReq())
			if !errors.Is(err, lerr) {
				t.Fatalf("error %v, want %v", err, lerr)
			}
			if r.alloc.allocated.Load() != 0 {
				t.Fatal("ports allocated after a limits refusal")
			}
		}
	})
	t.Run("another consumer's trunk is not found", func(t *testing.T) {
		r := newRig(t)
		_, err := r.m.Dial(context.Background(), voiceCore, baseReq())
		if codeOf(err) != core.ErrNotFound {
			t.Fatalf("error %v", err)
		}
	})
}

// nationalTrunk switches the rig's trunk to a national number format with country code 91.
func (r *rig) nationalTrunk(f sip.NumberFormat) {
	key := core.TrunkKey{Consumer: agency, ID: trunkID}
	tgt := r.trunks.targets[key]
	tgt.NumberFormat, tgt.CountryCode = f, "91"
	r.trunks.targets[key] = tgt
}

// notDialable checks the details of a number the trunk cannot carry unchanged.
func notDialable(field string) func(t *testing.T, err error) {
	return func(t *testing.T, err error) {
		t.Helper()
		if d := asErr(t, err).Details; d["field"] != field || d["problem"] != "number_not_dialable_on_trunk" {
			t.Fatalf("details %v", d)
		}
	}
}

func TestIsolationAndRetention(t *testing.T) {
	r := newRig(t)
	id, d := r.connect(baseReq())
	if _, ok := r.m.Get(voiceCore, id); ok {
		t.Fatal("another consumer sees the call")
	}
	if _, err := r.m.Hangup(voiceCore, id); codeOf(err) != core.ErrNotFound {
		t.Fatalf("hangup by another consumer: %v", err)
	}
	if _, _, err := r.m.StartRecording(voiceCore, id); codeOf(err) != core.ErrNotFound {
		t.Fatalf("record by another consumer: %v", err)
	}
	if _, err := r.m.RecordingURL(context.Background(), voiceCore, id); codeOf(err) != core.ErrNotFound {
		t.Fatalf("recording URL by another consumer: %v", err)
	}
	d.push(dialog.Failed{Code: 486})
	r.waitEnded(id)
	if _, err := r.m.Hangup(agency, id); codeOf(err) != core.ErrNotFound {
		t.Fatalf("DELETE on ended call: %v, want not_found", err)
	}
	if _, _, err := r.m.StartRecording(agency, id); codeOf(err) != core.ErrConflict {
		t.Fatalf("record on ended call: %v, want conflict", err)
	}
	r.clock.Advance(DefaultRetention - time.Minute)
	if _, ok := r.m.Get(agency, id); !ok {
		t.Fatal("ended call dropped before 24 h")
	}
	r.clock.Advance(2 * time.Minute)
	if _, ok := r.m.Get(agency, id); ok {
		t.Fatal("ended call kept after 24 h")
	}
}

func TestViewTimings(t *testing.T) {
	r := newRig(t)
	d, out := r.startDial(baseReq())
	r.clock.Advance(time.Second)
	d.push(dialog.Provisional{Code: 180})
	id := waitOutcome(t, out).view.ID
	r.clock.Advance(2 * time.Second)
	r.answer(d)
	v, _ := r.m.Get(agency, id)
	if ms, ok := v.RingMS(); !ok || ms != 3000 || v.Codec != "pcma" || v.State != core.StateAnswered {
		t.Fatalf("ring_ms %d %v codec %s state %s", ms, ok, v.Codec, v.State)
	}
	// GET /v1/calls/{id} on a live answered call reports answered: true (it reported
	// false until the call ended).
	if !v.Answered {
		t.Fatal("live answered call viewed with answered false")
	}
	if _, ok := v.TalkMS(); ok {
		t.Fatal("talk_ms before end")
	}
	r.clock.Advance(1500 * time.Millisecond)
	d.push(dialog.RemoteBye{Q850: 16})
	v = r.waitEnded(id)
	h := r.oneHangup(id)
	if h.RingMS != 3000 || h.TalkMS != 1500 || h.DurationS != 2 || v.Q850 != 16 || !v.HasQ850 {
		t.Fatalf("hangup %+v view q850 %d", h.Outcome, v.Q850)
	}
	ans := r.cbs.forCall(id)[1]
	if ans.Name() != "answer" {
		t.Fatalf("second event %s", ans.Name())
	}
	if !r.alloc.last().isStarted() {
		t.Fatal("RTP stream not started at answer")
	}
	if r.socks.opts[0].CallID != id || r.socks.opts[0].Consumer != "agency" || r.socks.urls[0] != "wss://agency.internal/stream" {
		t.Fatalf("socket dial %+v", r.socks.opts[0])
	}
}

func TestStartFrame(t *testing.T) {
	r := newRig(t)
	id, d := r.connect(baseReq())
	b := r.answer(d)
	s := b.cfg.Start
	if s == nil || s.CallID != id || s.Consumer != "agency" || s.Direction != core.DirectionOutbound ||
		s.From != "+918045671234" || s.To != "+919812345678" || s.TrunkID != trunkID || s.ClientRef == nil ||
		*s.ClientRef != "lead-1" || s.Codec != "pcma" || s.StreamParams["agent"] != "a1" || s.Record || len(s.StreamID) != 30 {
		t.Fatalf("start %+v", s)
	}
}

func TestHoldAndReinvite(t *testing.T) {
	r := newRig(t)
	id, d := r.connect(baseReq())
	d.push(answered(sdp.PCMA, true)) // answered on hold
	b := r.waitBridge()
	eventually(t, "hold", func() bool { h := b.holdList(); return len(h) == 1 && h[0] })
	n := answered(sdp.PCMA, false).Negotiated
	d.push(dialog.MediaUpdate{Method: "INVITE", Negotiated: n})
	eventually(t, "unhold", func() bool { h := b.holdList(); return len(h) == 2 && !h[1] })
	eventually(t, "remote updated", func() bool { return len(r.alloc.last().remoteList()) == 2 })
	d.push(dialog.RemoteBye{})
	r.waitEnded(id)
	r.checkReleased()
}

// TestSocketOpeningWhenCallEnds: the far end hangs up while the media socket is still
// opening; the socket is stopped when it comes up, and nothing leaks.
func TestSocketOpeningWhenCallEnds(t *testing.T) {
	r := newRig(t)
	gate := make(chan struct{})
	r.socks.gate = gate
	id, d := r.connect(baseReq())
	d.push(answered(sdp.PCMA, false))
	eventually(t, "socket dial", func() bool { r.socks.mu.Lock(); defer r.socks.mu.Unlock(); return len(r.socks.opts) == 1 })
	d.push(dialog.RemoteBye{})
	v := r.waitEnded(id)
	if v.Status != core.StatusCompleted || v.EndedBy != core.EndedByRemote {
		t.Fatalf("view %+v", v)
	}
	close(gate)
	r.checkReleased()
	if len(r.bridges.made) != 0 {
		t.Fatal("bridge started for an ended call")
	}
}

func TestByeReasonOnDialogError(t *testing.T) {
	// Bye failing (the dialog already ended on its own) keeps the decided outcome.
	r := newRig(t)
	id, d := r.connect(baseReq())
	r.answer(d)
	d.mu.Lock()
	d.byeErr = dialog.ErrTerminated
	d.mu.Unlock()
	if _, err := r.m.Hangup(agency, id); err != nil {
		t.Fatal(err)
	}
	d.push(dialog.RemoteBye{Q850: 16})
	v := r.waitEnded(id)
	if v.EndedBy != core.EndedByLocal || v.HasQ850 {
		t.Fatalf("view %+v", v)
	}
	r.oneHangup(id)
	if got := wantBye(r, d); got != sip.Q850Reason(16, "consumer_hangup") {
		t.Fatalf("bye %v", got)
	}
}
