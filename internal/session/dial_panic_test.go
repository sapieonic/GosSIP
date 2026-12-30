package session

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
)

// panicClock panics on the call actor's readings numbered from..from+n-1 since it was armed.
// The actor reads the time all over its code, so this puts a panic at many different lines. The
// reading in Manager.retire, the actor's last act, after the answer, is left alone.
type panicClock struct {
	Clock
	mu      sync.Mutex
	from, n int // from 0: not armed
	calls   int
	fired   int
}

func (c *panicClock) arm(from, n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.from, c.n, c.calls, c.fired = from, n, 0, 0
}

func (c *panicClock) Now() time.Time {
	if st := string(debug.Stack()); !strings.Contains(st, "(*call).") || strings.Contains(st, ").retire(") {
		return c.Clock.Now()
	}
	c.mu.Lock()
	c.calls++
	fire := c.from > 0 && c.calls >= c.from && c.calls < c.from+c.n
	if fire {
		c.fired++
	}
	c.mu.Unlock()
	if fire {
		panic("injected panic reading the clock")
	}
	return c.Clock.Now()
}

func (c *panicClock) panicked() int { c.mu.Lock(); defer c.mu.Unlock(); return c.fired }

func newPanicClockRig(t *testing.T) (*panicRig, *panicClock) {
	pc := &panicClock{}
	return newPanicRig(t, func(_ *Config, d *Deps) { pc.Clock, d.Clock = d.Clock, pc }), pc
}

// waitDial waits for Dial's answer, which must come whatever panicked.
func waitDial(t *testing.T, out <-chan dialOutcome) dialOutcome {
	t.Helper()
	select {
	case o := <-out:
		return o
	case <-time.After(5 * time.Second):
		t.Fatal("Dial never answered: the request hangs and its Idempotency-Key stays in progress")
		return dialOutcome{}
	}
}

// TestDialAlwaysAnswers: whatever line of the actor panics around the first response to the
// INVITE, once or several times in a row, Dial gets an answer, the answer does not deny an
// INVITE that was sent, the trunk leg is ended and the call leaves nothing behind.
func TestDialAlwaysAnswers(t *testing.T) {
	first := map[string]dialog.Event{
		"ringing":     dialog.Provisional{Code: 180},
		"answered":    answered(sdp.PCMA, false),
		"busy":        dialog.Failed{Code: 486, Q850: 17},
		"lost":        dialog.TransportError{Err: dialog.ErrTimeout},
		"no response": nil, // the dial response timer
	}
	for name, ev := range first {
		for _, panics := range []int{1, 2, 3} {
			t.Run(fmt.Sprintf("%s/%d", name, panics), func(t *testing.T) {
				fired := 0
				for from := 1; from <= 8; from++ { // more readings than any of these calls makes
					p, pc := newPanicClockRig(t)
					d, out := p.startDial(victimReq())
					pc.arm(from, panics)
					if ev == nil {
						p.clock.Advance(DefaultDialResponseTimeout)
					} else {
						d.push(ev)
					}
					o := waitDial(t, out)
					id := checkDialOutcome(t, o, from)
					switch ev.(type) {
					case dialog.Provisional, dialog.Answered: // the trunk leg is up
						_, _ = p.m.Hangup(agency, id) // for the panics that come too late to end it
						eventually(t, "a CANCEL or BYE", func() bool { return len(d.cancelReasons())+len(d.byeReasons()) > 0 })
						if name == "answered" {
							d.push(dialog.ByeCompleted{Code: 200})
						} else {
							d.push(dialog.Canceled{Code: 487})
						}
					}
					eventually(t, "the call to leave", func() bool { return p.m.Active() == 0 })
					if v, ok := p.m.Get(agency, id); !ok || !v.Ended() {
						t.Fatalf("panic at reading %d: call %+v, %v", from, v, ok)
					}
					fired += pc.panicked()
				}
				if fired == 0 {
					t.Fatal("no panic was injected")
				}
			})
		}
	}
}

// checkDialOutcome returns the call id of an outcome that a panic changed: the call, the
// failure it was going to be, or an internal_error that says the INVITE may have been sent.
func checkDialOutcome(t *testing.T, o dialOutcome, at int) string {
	t.Helper()
	if o.err == nil {
		return o.view.ID
	}
	var pf *Pre1xxFailure
	if errors.As(o.err, &pf) {
		return pf.CallID
	}
	var e *Error
	if !errors.As(o.err, &e) || e.Code != core.ErrInternalError || !e.InviteMaybeSent() || e.Details["call_id"] == nil {
		t.Fatalf("panic at reading %d: Dial = %#v", at, o.err)
	}
	return e.Details["call_id"].(string)
}

// TestDialFailureAfterInviteEndsTheCall: when the call cannot even be handed to the consumer,
// Dial fails with an internal_error that names the call; the trunk gets a CANCEL and the
// consumer the call's one hangup callback, at the call's own URLs.
func TestDialFailureAfterInviteEndsTheCall(t *testing.T) {
	p := newPanicRig(t)
	p.cbs.mu.Lock()
	p.cbs.beginP = 2 // at the first 1xx, and again when the call is ended for that
	p.cbs.mu.Unlock()
	d, out := p.startDial(victimReq())
	d.push(dialog.Provisional{Code: 180})
	o := waitDial(t, out)
	var e *Error
	if !errors.As(o.err, &e) || e.Code != core.ErrInternalError || !e.InviteMaybeSent() {
		t.Fatalf("Dial = %#v", o.err)
	}
	id, _ := e.Details["call_id"].(string)
	if r := wantCancel(p.rig, d); r != sip.Q850Reason(41, "internal_error") {
		t.Errorf("CANCEL reason %+v", r)
	}
	v := p.waitEnded(id)
	if v.Status != core.StatusFailed || v.Reason != core.ReasonInternalError || v.EndedBy != core.EndedBySystem {
		t.Errorf("call ended %s/%q/%s", v.Status, v.Reason, v.EndedBy)
	}
	if h := p.oneHangup(id); h.Reason != core.ReasonInternalError {
		t.Errorf("hangup %+v", h)
	}
	if !p.cbs.began(id) {
		t.Error("the hangup callback had no routing")
	}
	p.checkReleased()
}

// TestDialFailureBeforeInviteSaysSo: a panic before the INVITE is handed over is not_sent, or
// an internal_error without the mark: the same key may dial again.
func TestDialFailureBeforeInviteSaysSo(t *testing.T) {
	c := &call{e: &entry{id: "call_X"}}
	if e := c.dialFailed(nil); e.InviteMaybeSent() || len(e.Details) != 0 {
		t.Errorf("before the INVITE: %+v", e)
	}
	c.inviteTried = true
	if e := c.dialFailed(nil); !e.InviteMaybeSent() || e.Details["call_id"] != "call_X" {
		t.Errorf("after the INVITE: %+v", e)
	}
}

type panicUAC struct{}

func (panicUAC) Invite(context.Context, dialog.Target, dialog.InviteParams) (Dialog, error) {
	panic("injected panic sending the INVITE")
}

// TestInvitePanicIsNotNotSent: a panic out of UAC.Invite may have come after the INVITE left,
// so it is never reported as not_sent, which the consumer takes for "safe to dial again".
func TestInvitePanicIsNotNotSent(t *testing.T) {
	p := newPanicRig(t, func(_ *Config, d *Deps) { d.UAC = panicUAC{} })
	_, err := p.m.Dial(context.Background(), agency, victimReq())
	var e *Error
	if !errors.As(err, &e) || e.Code != core.ErrInternalError || !e.InviteMaybeSent() {
		t.Fatalf("Dial = %#v", err)
	}
	id := e.Details["call_id"].(string)
	p.waitEnded(id)
	if h := p.oneHangup(id); h.Reason != core.ReasonInternalError {
		t.Errorf("hangup %+v", h)
	}
	p.checkReleased()
}

// TestPanicBetweenDecisionAndByeStillEndsTheLeg: a panic after the end of a call was decided
// but before its BYE left must not leave the trunk leg up with nobody to end it.
func TestPanicBetweenDecisionAndByeStillEndsTheLeg(t *testing.T) {
	p, pc := newPanicClockRig(t)
	id, d := p.connect(victimReq())
	p.answer(d)
	pc.arm(1, 1) // the hang-up reads the clock right after it decides the ending
	_, _ = p.m.Hangup(agency, id)
	if pc.panicked() != 1 {
		t.Fatal("no panic was injected")
	}
	wantBye(p.rig, d)
	p.waitEnded(id)
	p.oneHangup(id)
	p.checkReleased()
}

// TestEndFailed: a call that the edge could not hand over ends with internal_error, not as if
// the consumer had hung up.
func TestEndFailed(t *testing.T) {
	for _, up := range []bool{false, true} {
		t.Run(fmt.Sprintf("answered=%v", up), func(t *testing.T) {
			p := newPanicRig(t)
			id, d := p.connect(baseReq())
			want := core.StatusFailed
			if up {
				p.answer(d)
				want = core.StatusCompleted
			}
			if err := p.m.EndFailed(agency, id); err != nil {
				t.Fatal(err)
			}
			if up {
				wantBye(p.rig, d)
				d.push(dialog.ByeCompleted{Code: 200})
			} else {
				wantCancel(p.rig, d)
				d.push(dialog.Canceled{Code: 487})
			}
			p.waitEnded(id)
			if h := p.oneHangup(id); h.Status != want || h.Reason != core.ReasonInternalError || h.EndedBy != core.EndedBySystem {
				t.Errorf("hangup %s/%q/%s", h.Status, h.Reason, h.EndedBy)
			}
			var e *Error
			if err := p.m.EndFailed(agency, id); !errors.As(err, &e) || e.Code != core.ErrNotFound {
				t.Errorf("a second time: %v", err)
			}
		})
	}
}
