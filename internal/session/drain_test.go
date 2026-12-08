package session

import (
	"context"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/ws"
)

func TestDrain(t *testing.T) {
	r := newRig(t)
	if _, ok := r.m.DrainStatus(); ok || r.m.Draining() {
		t.Fatal("draining at start")
	}
	req := baseReq()
	req.RingTimeout = 180 * time.Second
	answeredID, d1 := r.connect(req)
	r.answer(d1)
	ringingID, d2 := r.connect(req)
	finishingID, d3 := r.connect(req)

	start := r.clock.Now()
	st := r.m.Drain(start.Add(10 * time.Minute))
	if !st.StartedAt.Equal(start) || st.ActiveCalls != 3 || !r.m.Draining() {
		t.Fatalf("status %+v", st)
	}
	// Replacing the deadline keeps started_at.
	r.clock.Advance(time.Minute)
	st = r.m.Drain(start.Add(2 * time.Minute))
	if !st.StartedAt.Equal(start) || !st.DeadlineAt.Equal(start.Add(2*time.Minute)) {
		t.Fatalf("status %+v", st)
	}
	if _, err := r.m.Dial(context.Background(), agency, baseReq()); codeOf(err) != core.ErrDraining {
		t.Fatalf("dial while draining: %v", err)
	}

	// One call ends by itself before the deadline.
	d3.push(dialog.Failed{Code: 486})
	r.waitState(finishingID, core.StateEnded)
	if got, _ := r.m.DrainStatus(); got.ActiveCalls != 2 {
		t.Fatalf("active %d", got.ActiveCalls)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	if err := r.m.WaitIdle(ctx); err == nil {
		t.Fatal("idle with live calls")
	}
	cancel()

	// The old 10-minute timer must not fire; the 2-minute one does.
	r.clock.Advance(time.Minute)
	if got := wantBye(r, d1); got != sip.Q850Reason(41, "system_shutdown") {
		t.Fatalf("bye %v", got)
	}
	if got := wantCancel(r, d2); got != sip.Q850Reason(41, "system_shutdown") {
		t.Fatalf("cancel %v", got)
	}
	if got := r.lastStop(); got != ws.StopSystemShutdown {
		t.Fatalf("stop %s", got)
	}
	d1.push(dialog.ByeCompleted{Code: 200})
	d2.push(dialog.Canceled{Code: 487})
	if err := r.m.WaitIdle(context.Background()); err != nil {
		t.Fatal(err)
	}
	a, _ := r.m.Get(agency, answeredID)
	u, _ := r.m.Get(agency, ringingID)
	if a.Status != core.StatusCompleted || a.Reason != core.ReasonSystemShutdown || !a.Answered {
		t.Fatalf("answered call %+v", a)
	}
	if u.Status != core.StatusCanceled || u.Reason != core.ReasonSystemShutdown || u.Answered {
		t.Fatalf("ringing call %+v", u)
	}
	for _, id := range []string{answeredID, ringingID, finishingID} {
		r.oneHangup(id)
	}
	r.clock.Advance(10 * time.Minute) // the replaced deadline is dead
	r.checkReleased()
	if st, ok := r.m.DrainStatus(); !ok || st.ActiveCalls != 0 {
		t.Fatalf("status %+v %v", st, ok)
	}
}

func TestDrainPastDeadlineEndsAtOnce(t *testing.T) {
	r := newRig(t)
	id, d := r.connect(baseReq())
	r.m.Drain(r.clock.Now().Add(-time.Second))
	wantCancel(r, d)
	d.push(dialog.Canceled{Code: 487})
	v := r.waitEnded(id)
	if v.Reason != core.ReasonSystemShutdown {
		t.Fatalf("view %+v", v)
	}
	if _, err := r.m.Dial(context.Background(), agency, baseReq()); codeOf(err) != core.ErrDraining {
		t.Fatalf("dial: %v", err)
	}
	_, err := r.m.Dial(context.Background(), agency, baseReq())
	e := asErr(t, err)
	if e.RetryAfterS != 1 {
		t.Fatalf("retry_after_s %d, want at least 1", e.RetryAfterS)
	}
}
