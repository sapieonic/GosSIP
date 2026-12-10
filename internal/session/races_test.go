package session

import (
	"context"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/ws"
)

// The actor handles one input at a time, so each race resolves in the order the actor saw
// the inputs. These tests pin both orders.

func TestRaceDeleteVs200(t *testing.T) {
	t.Run("DELETE first, 200 crosses the CANCEL", func(t *testing.T) {
		r := newRig(t)
		id, d := r.connect(baseReq())
		v, err := r.m.Hangup(agency, id)
		if err != nil || v.State != core.StateEnding {
			t.Fatalf("%v %s", err, v.State)
		}
		d.push(answered(sdp.PCMA, false))
		d.push(dialog.Canceled{Code: 200, Crossed: true})
		v = r.waitEnded(id)
		if v.Status != core.StatusCanceled || v.Answered || v.EndedBy != core.EndedByLocal || !v.AnsweredAt.IsZero() {
			t.Fatalf("view %+v", v)
		}
		for _, n := range r.cbs.names(id) {
			if n == "answer" {
				t.Fatal("answer callback after DELETE")
			}
		}
		if len(r.socks.all()) != 0 || len(r.bridges.made) != 0 {
			t.Fatal("media socket opened for a cancelled call")
		}
		r.oneHangup(id)
		r.checkReleased()
	})
	t.Run("200 first, then DELETE", func(t *testing.T) {
		r := newRig(t)
		id, d := r.connect(baseReq())
		r.answer(d)
		if _, err := r.m.Hangup(agency, id); err != nil {
			t.Fatal(err)
		}
		if len(d.cancelReasons()) != 0 || len(d.byeReasons()) != 1 {
			t.Fatalf("cancel %v bye %v", d.cancelReasons(), d.byeReasons())
		}
		d.push(dialog.ByeCompleted{Code: 200})
		v := r.waitEnded(id)
		if v.Status != core.StatusCompleted || !v.Answered || v.EndedBy != core.EndedByLocal {
			t.Fatalf("view %+v", v)
		}
		if got := r.lastStop(); got != ws.StopConsumerHangup {
			t.Fatalf("stop %s", got)
		}
		r.oneHangup(id)
		r.checkReleased()
	})
	t.Run("repeated DELETE while ending", func(t *testing.T) {
		r := newRig(t)
		id, d := r.connect(baseReq())
		r.answer(d)
		for range 3 {
			v, err := r.m.Hangup(agency, id)
			if err != nil || v.State != core.StateEnding {
				t.Fatalf("%v %s", err, v.State)
			}
		}
		if n := len(d.byeReasons()); n != 1 {
			t.Fatalf("%d BYEs", n)
		}
		d.push(dialog.ByeCompleted{Code: 200})
		r.waitEnded(id)
		r.oneHangup(id)
	})
	t.Run("DELETE before the first 1xx is applied at the 1xx", func(t *testing.T) {
		r := newRig(t)
		d, out := r.startDial(baseReq())
		// The id is not known to the consumer yet; find the call through the registry.
		var id string
		eventually(t, "registered", func() bool {
			r.m.mu.RLock()
			defer r.m.mu.RUnlock()
			for k := range r.m.calls {
				id = k
			}
			return id != ""
		})
		if _, err := r.m.Hangup(agency, id); err != nil {
			t.Fatal(err)
		}
		d.push(dialog.Provisional{Code: 100})
		if o := waitOutcome(t, out); o.err != nil {
			t.Fatal(o.err)
		}
		wantCancel(r, d)
		d.push(dialog.Canceled{Code: 487})
		v := r.waitEnded(id)
		if v.Status != core.StatusCanceled || v.EndedBy != core.EndedByLocal {
			t.Fatalf("view %+v", v)
		}
	})
}

func TestRaceRingTimeoutVs200(t *testing.T) {
	t.Run("ring timeout first, 200 crosses", func(t *testing.T) {
		r := newRig(t)
		req := baseReq()
		req.RingTimeout = 10 * time.Second
		id, d := r.connect(req)
		r.clock.Advance(10 * time.Second)
		wantCancel(r, d)
		d.push(answered(sdp.PCMA, false))
		d.push(dialog.Canceled{Code: 200, Crossed: true})
		v := r.waitEnded(id)
		if v.Status != core.StatusNoAnswer || v.Reason != core.ReasonRingTimeout || v.Answered {
			t.Fatalf("view %+v", v)
		}
		if len(r.socks.all()) != 0 {
			t.Fatal("socket opened")
		}
		r.oneHangup(id)
		r.checkReleased()
	})
	t.Run("200 first, ring timer fires later and is ignored", func(t *testing.T) {
		r := newRig(t)
		req := baseReq()
		req.RingTimeout = 10 * time.Second
		id, d := r.connect(req)
		r.answer(d)
		r.clock.Advance(10 * time.Second)
		time.Sleep(20 * time.Millisecond)
		if len(d.cancelReasons()) != 0 || len(d.byeReasons()) != 0 {
			t.Fatal("ring timeout acted on an answered call")
		}
		d.push(dialog.RemoteBye{})
		v := r.waitEnded(id)
		if v.Status != core.StatusCompleted || v.EndedBy != core.EndedByRemote {
			t.Fatalf("view %+v", v)
		}
	})
	t.Run("ring timeout before the first 1xx", func(t *testing.T) {
		// A dial response timeout above the ring timeout: the ring timeout is applied at
		// the first 1xx.
		r := newRig(t, func(c *Config, _ *Deps) { c.DialResponseTimeout = 20 * time.Second })
		req := baseReq()
		req.RingTimeout = 5 * time.Second
		d, out := r.startDial(req)
		r.clock.Advance(6 * time.Second)
		time.Sleep(10 * time.Millisecond)
		d.push(dialog.Provisional{Code: 180})
		o := waitOutcome(t, out)
		wantCancel(r, d)
		d.push(dialog.Canceled{Code: 487})
		v := r.waitEnded(o.view.ID)
		if v.Reason != core.ReasonRingTimeout {
			t.Fatalf("view %+v", v)
		}
	})
}

func TestMaxDurationRunsFromAnswer(t *testing.T) {
	r := newRig(t)
	req := baseReq()
	req.MaxDuration = 60 * time.Second
	req.RingTimeout = 30 * time.Second
	id, d := r.connect(req)
	r.clock.Advance(20 * time.Second)
	r.answer(d)
	r.clock.Advance(50 * time.Second) // 70 s since the INVITE, 50 s of talk
	time.Sleep(20 * time.Millisecond)
	if len(d.byeReasons()) != 0 {
		t.Fatal("max_duration counted from the INVITE")
	}
	r.clock.Advance(10 * time.Second)
	wantBye(r, d)
	d.push(dialog.ByeCompleted{Code: 200})
	v := r.waitEnded(id)
	if v.Reason != core.ReasonMaxDuration {
		t.Fatalf("view %+v", v)
	}
	if ms, _ := v.TalkMS(); ms != 60_000 {
		t.Fatalf("talk_ms %d", ms)
	}
}

// TestLateInputsAfterEnd: timers and requests that arrive after the end change nothing.
func TestLateInputsAfterEnd(t *testing.T) {
	r := newRig(t)
	id, d := r.connect(baseReq())
	r.answer(d)
	d.push(dialog.RemoteBye{})
	r.waitEnded(id)
	r.clock.Advance(2 * time.Hour)
	r.m.Drain(r.clock.Now())
	if _, err := r.m.Hangup(agency, id); codeOf(err) != core.ErrNotFound {
		t.Fatalf("hangup: %v", err)
	}
	r.oneHangup(id)
	if n := r.cbs.ended[id]; n != 1 {
		t.Fatalf("EndCall %d times", n)
	}
}

// TestManyConcurrentCalls stresses the registry and actors under -race.
func TestManyConcurrentCalls(t *testing.T) {
	r := newRig(t)
	const n = 20
	outs := make(chan dialOutcome, n)
	for range n {
		go func() {
			v, err := r.m.Dial(context.Background(), agency, baseReq())
			outs <- dialOutcome{v, err}
		}()
	}
	var dlgs []*fakeDialog
	for range n {
		d := <-r.uac.dlgs
		dlgs = append(dlgs, d)
		d.push(dialog.Provisional{Code: 180})
	}
	ids := map[string]bool{}
	for range n {
		o := waitOutcome(t, outs)
		if o.err != nil {
			t.Fatal(o.err)
		}
		ids[o.view.ID] = true
	}
	for i, d := range dlgs {
		if i%2 == 0 {
			d.push(dialog.Failed{Code: 486})
		} else {
			d.push(answered(sdp.PCMA, false))
			go d.push(dialog.RemoteBye{})
		}
	}
	eventually(t, "all ended", func() bool { return r.m.Active() == 0 })
	for id := range ids {
		r.waitEnded(id)
		r.oneHangup(id)
	}
	r.checkReleased()
}
