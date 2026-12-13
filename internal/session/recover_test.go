package session

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/journal"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/urlpolicy"
	"github.com/sapieonic/gossip/internal/ws"
)

// ---- fakes ----

type journalOp struct {
	del   bool
	entry journal.Entry
	id    string
	// finals is the number of hangup / inbound-status callbacks already emitted for the
	// call when the operation was made.
	finals int
}

type fakeJournal struct {
	cbs *fakeCallbacks
	mu  sync.Mutex
	ops []journalOp
}

func (j *fakeJournal) finals(id string) int {
	if j.cbs == nil {
		return 0
	}
	n := 0
	for _, e := range j.cbs.forCall(id) {
		if e.Name() == callbacks.EventHangup || e.Name() == callbacks.EventInboundStatus {
			n++
		}
	}
	return n
}

func (j *fakeJournal) Save(e journal.Entry) {
	f := j.finals(e.CallID)
	j.mu.Lock()
	defer j.mu.Unlock()
	j.ops = append(j.ops, journalOp{entry: e, id: e.CallID, finals: f})
}

func (j *fakeJournal) Delete(id string) {
	f := j.finals(id)
	j.mu.Lock()
	defer j.mu.Unlock()
	j.ops = append(j.ops, journalOp{del: true, id: id, finals: f})
}

func (j *fakeJournal) opsFor(id string) []journalOp {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []journalOp
	for _, o := range j.ops {
		if o.id == id {
			out = append(out, o)
		}
	}
	return out
}

func (j *fakeJournal) waitSaved(t *testing.T, id string) journal.Entry {
	t.Helper()
	var e journal.Entry
	eventually(t, "journal entry", func() bool {
		for _, o := range j.opsFor(id) {
			if !o.del {
				e = o.entry
				return true
			}
		}
		return false
	})
	return e
}

func withJournal(j DialogJournal) func(*Config, *Deps) {
	return func(_ *Config, d *Deps) { d.Journal = j }
}

type fakeByer struct {
	mu      sync.Mutex
	recs    []dialog.Record
	reasons []sip.Reason
	// script answers each attempt in turn (nil: 200); past its end every attempt gets 200.
	script []error
	block  chan struct{} // if set, each attempt waits for it or ctx
	cur    atomic.Int32
	peak   atomic.Int32
}

func (b *fakeByer) ByeFromRecord(ctx context.Context, r dialog.Record, reason sip.Reason) error {
	n := b.cur.Add(1)
	defer b.cur.Add(-1)
	for {
		p := b.peak.Load()
		if n <= p || b.peak.CompareAndSwap(p, n) {
			break
		}
	}
	b.mu.Lock()
	i := len(b.recs)
	b.recs = append(b.recs, r)
	b.reasons = append(b.reasons, reason)
	var err error
	if i < len(b.script) {
		err = b.script[i]
	}
	b.mu.Unlock()
	if b.block != nil {
		select {
		case <-b.block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

func (b *fakeByer) attempts() []dialog.Record {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.recs)
}

type fakeSequencer struct {
	mu    sync.Mutex
	items map[string]*recording.SpoolItem
	calls int
}

func (s *fakeSequencer) RaiseNextSequence(id string, seq int64) (recording.SpoolItem, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	it, ok := s.items[id]
	if !ok {
		return recording.SpoolItem{}, false, nil
	}
	it.NextSequence = max(it.NextSequence, seq)
	return *it, true, nil
}

func (s *fakeSequencer) seq(id string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.items[id].NextSequence
}

// crashedCall runs an answered call on a separate "process" (its own manager) with a
// journal and returns the entry it journaled. That call then ends cleanly; only the entry
// matters, as if the process had died right after writing it.
func crashedCall(t *testing.T, req DialRequest) journal.Entry {
	t.Helper()
	j := &fakeJournal{}
	old := newRig(t, withJournal(j))
	id, d := old.connect(req)
	old.answer(d)
	e := old.waitEntry(j, id)
	d.push(dialog.RemoteBye{})
	old.waitEnded(id)
	return e
}

func (r *rig) waitEntry(j *fakeJournal, id string) journal.Entry {
	r.t.Helper()
	return j.waitSaved(r.t, id)
}

func recoverCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// The failure-mapping rows edge_restart / in_edge_restart run through the outcome tables
// (TestCallOutcomes, TestInboundOutcomes): a call answered on a "crashed" manager is
// recovered from its journal entry on the rig's manager.
func init() {
	wantSent[EndEdgeRestart] = `Q.850;cause=41;text="edge_restart"`
	scenarios[EndEdgeRestart] = func(r *rig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		e := crashedCall(r.t, baseReq())
		b := &fakeByer{}
		rep := r.m.RecoverDialogs(recoverCtx(r.t), []journal.Entry{e}, RecoverOptions{Byer: b})
		if rep.Calls != 1 || rep.ByeOK != 1 {
			r.t.Fatalf("report %+v", rep)
		}
		reason := b.reasons[0]
		return e.CallID, &reason, ""
	}
	inScenarios[EndEdgeRestart] = func(r *inRig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		j := &fakeJournal{}
		old := newInRig(r.t, withJournal(j))
		d, oc := old.arrive(testDID(""))
		old.stream(d, oc, streamAnswer())
		e := j.waitSaved(r.t, oc.ev.CallID)
		d.push(dialog.RemoteBye{})
		old.waitEnded(oc.ev.CallID)
		b := &fakeByer{}
		r.m.RecoverDialogs(recoverCtx(r.t), []journal.Entry{e}, RecoverOptions{Byer: b})
		reason := b.reasons[0]
		return e.CallID, &reason, ""
	}
}

// ---- the actor side ----

// TestJournalLifecycle: an answered call is journaled once, after its answer callback,
// with everything recovery needs; it is removed from the journal before its hangup is
// emitted (so a crash in between cannot end it twice).
func TestJournalLifecycle(t *testing.T) {
	cbs := newFakeCallbacks()
	j := &fakeJournal{cbs: cbs}
	r := newRig(t, withJournal(j), func(_ *Config, d *Deps) { d.Callbacks = cbs })
	r.cbs = cbs
	req := baseReq()
	req.Record = true
	req.CallbackURLs = callbacks.CallbackURLs{Hangup: "https://agency.internal/hangup"}
	id, d := r.connect(req)
	if ops := j.opsFor(id); len(ops) != 0 {
		t.Fatalf("journaled before answer: %+v", ops)
	}
	r.answer(d)
	e := j.waitSaved(t, id)
	v, _ := r.m.Get(agency, id)
	if e.CallID != id || e.Consumer != agency || e.Direction != core.DirectionOutbound || e.TrunkID != trunkID ||
		e.To != req.To || e.From != req.From || *e.ClientRef != "lead-1" || e.Codec != "pcma" ||
		e.CallbackURLs != req.CallbackURLs || e.SIPCallID != v.SIPCallID || e.SIPCallID == "" {
		t.Fatalf("entry %+v", e)
	}
	if !e.CreatedAt.Equal(v.CreatedAt) || !e.RingingAt.Equal(v.RingingAt) || !e.AnsweredAt.Equal(v.AnsweredAt) {
		t.Fatalf("entry timings %v %v %v, view %v %v %v", e.CreatedAt, e.RingingAt, e.AnsweredAt, v.CreatedAt, v.RingingAt, v.AnsweredAt)
	}
	// ringing (1) and answer (2) are out: the hangup will be 3.
	if e.NextSequence != 3 || len(cbs.forCall(id)) != 2 {
		t.Fatalf("next_sequence %d after %v", e.NextSequence, cbs.names(id))
	}
	if e.Dialog.CallID != testRecord().CallID || e.Offer != nil {
		t.Fatalf("entry dialog %+v offer %v", e.Dialog, e.Offer)
	}
	if err := (journal.Entry{Version: 1}).Validate(); err == nil {
		t.Fatal("empty entry valid")
	}
	e.Version = 1
	if err := e.Validate(); err != nil {
		t.Fatalf("journaled entry invalid: %v", err)
	}

	if _, err := r.m.Hangup(agency, id); err != nil {
		t.Fatal(err)
	}
	eventually(t, "BYE", func() bool { return len(d.byeReasons()) == 1 })
	d.push(dialog.ByeCompleted{Code: 200})
	r.waitEnded(id)
	ops := j.opsFor(id)
	if len(ops) != 2 || ops[0].del || !ops[1].del || ops[1].finals != 0 {
		t.Fatalf("journal ops %+v (want save, then delete before the hangup)", ops)
	}
	r.oneHangup(id)
}

// TestJournalSkips: no entry for a call that never connected, for an answer that crossed
// our CANCEL, or for an Answered without a usable record; and no journal at all is fine.
func TestJournalSkips(t *testing.T) {
	j := &fakeJournal{}
	r := newRig(t, withJournal(j))

	id, d := r.connect(baseReq()) // rejected
	d.push(dialog.Failed{Code: 486})
	r.waitEnded(id)

	id2, d2 := r.connect(baseReq()) // DELETE before answer, then a crossing 200
	if _, err := r.m.Hangup(agency, id2); err != nil {
		t.Fatal(err)
	}
	eventually(t, "CANCEL", func() bool { return len(d2.cancelReasons()) == 1 })
	d2.push(answered(sdp.PCMA, false))
	d2.push(dialog.Canceled{Code: 200, Crossed: true})
	r.waitEnded(id2)

	id3, d3 := r.connect(baseReq()) // a record the layer could not fill
	a := answered(sdp.PCMA, false)
	a.Record = dialog.Record{}
	d3.push(a)
	r.waitBridge()
	d3.push(dialog.RemoteBye{})
	r.waitEnded(id3)

	for _, id := range []string{id, id2, id3} {
		if ops := j.opsFor(id); len(ops) != 0 {
			t.Errorf("%s journaled: %+v", id, ops)
		}
	}

	plain := newRig(t) // Deps.Journal nil
	id4, d4 := plain.connect(baseReq())
	plain.answer(d4)
	d4.push(dialog.RemoteBye{})
	plain.waitEnded(id4)
}

// TestJournalInbound: an inbound call is journaled at the caller's ACK with its DID, the
// offer summary and next sequence 2 (the offer was 1; no answer callback inbound).
func TestJournalInbound(t *testing.T) {
	j := &fakeJournal{}
	r := newInRig(t, withJournal(j))
	d, oc := r.arrive(testDID(""))
	r.stream(d, oc, streamAnswer())
	e := j.waitSaved(t, oc.ev.CallID)
	if e.Direction != core.DirectionInbound || e.DID != "+918000000001" || e.NextSequence != 2 ||
		e.Offer == nil || e.Offer.HTTPStatus == nil || *e.Offer.HTTPStatus != 200 || *e.ClientRef != "in-ref" {
		t.Fatalf("entry %+v offer %+v", e, e.Offer)
	}
	d.push(dialog.RemoteBye{})
	r.waitEnded(oc.ev.CallID)
	if ops := j.opsFor(oc.ev.CallID); len(ops) != 2 || !ops[1].del {
		t.Fatalf("ops %+v", ops)
	}
}

// TestJournalInboundAtOur200: the caller's dialog is up from our 200, so the entry is
// saved then, not at the ACK (up to 64*T1 later): a crash in between still finds it. The
// ACK does not save it again; a call whose ACK never comes ends (TransportError) and its
// entry goes before its inbound-status.
func TestJournalInboundAtOur200(t *testing.T) {
	t.Run("ack", func(t *testing.T) {
		j := &fakeJournal{}
		r := newInRig(t, withJournal(j))
		d, oc := r.arrive(testDID(""))
		oc.reply <- offerResult{ans: streamAnswer(), stats: okStats()}
		eventually(t, "200 OK", func() bool { return d.acceptCount() == 1 })
		// The crash window: our 200 is out, no ACK yet.
		e := j.waitSaved(t, oc.ev.CallID)
		if e.Dialog.CallID != testRecord().CallID || !e.Dialog.Valid() || e.AnsweredAt.IsZero() || e.NextSequence != 2 || e.Offer == nil {
			t.Fatalf("entry at our 200 %+v", e)
		}
		d.push(answered(sdp.PCMA, false))
		r.waitBridge()
		d.push(dialog.RemoteBye{})
		r.waitEnded(oc.ev.CallID)
		if ops := j.opsFor(oc.ev.CallID); len(ops) != 2 || ops[0].del || !ops[1].del {
			t.Fatalf("ops %+v (want one save at the 200, one delete)", ops)
		}
	})
	t.Run("no_ack", func(t *testing.T) {
		cbs := newFakeCallbacks()
		j := &fakeJournal{cbs: cbs}
		r := newInRig(t, withJournal(j), func(_ *Config, d *Deps) { d.Callbacks = cbs })
		r.cbs = cbs
		d, oc := r.arrive(testDID(""))
		oc.reply <- offerResult{ans: streamAnswer(), stats: okStats()}
		eventually(t, "200 OK", func() bool { return d.acceptCount() == 1 })
		j.waitSaved(t, oc.ev.CallID)
		d.push(dialog.TransportError{Err: dialog.ErrTimeout, Answered: true}) // no ACK in 64*T1
		r.waitEnded(oc.ev.CallID)
		ops := j.opsFor(oc.ev.CallID)
		if len(ops) != 2 || !ops[1].del || ops[1].finals != 0 {
			t.Fatalf("ops %+v (want the entry dropped before the inbound-status)", ops)
		}
	})
}

// ---- recovery ----

// TestRecoverDialogs: BYE with cause 41 from the record, one hangup with edge_restart,
// ended_at the restart time, recording_pending and the recording's sequence moved after
// the hangup, an ended view for GET, and Done after both.
func TestRecoverDialogs(t *testing.T) {
	e := crashedCall(t, baseReq())
	e.Version = 1
	r := newRig(t)
	r.clock.Advance(10 * time.Minute) // the edge was down a while
	seqs := &fakeSequencer{items: map[string]*recording.SpoolItem{
		e.CallID: {CallID: e.CallID, NextSequence: 3, StartedAt: e.AnsweredAt},
	}}
	b := &fakeByer{}
	var done []string
	rep := r.m.RecoverDialogs(recoverCtx(t), []journal.Entry{e}, RecoverOptions{
		Byer: b, Recordings: seqs, Done: func(id string) {
			if len(r.cbs.hangups(id)) != 1 {
				t.Errorf("Done before the hangup was queued")
			}
			done = append(done, id)
		},
	})
	if rep != (RecoverReport{Calls: 1, ByeOK: 1, RecordingsPending: 1}) {
		t.Fatalf("report %+v", rep)
	}
	at := b.attempts()
	if len(at) != 1 || at[0].CallID != e.Dialog.CallID || at[0].CSeq != e.Dialog.CSeq || b.reasons[0] != RestartReason {
		t.Fatalf("BYEs %+v %v", at, b.reasons)
	}
	h := r.oneHangup(e.CallID)
	if h.Status != core.StatusCompleted || h.Reason != core.ReasonEdgeRestart || h.EndedBy != core.EndedBySystem ||
		!h.Answered || !h.RecordingPending || h.Q850 != nil || h.SIPStatus != 0 {
		t.Fatalf("hangup %+v", h.Outcome)
	}
	if !h.Timings.EndedAt.Equal(r.clock.Now()) || h.TalkMS != r.clock.Now().Sub(e.AnsweredAt).Milliseconds() {
		t.Fatalf("ended_at %v talk %d, restart %v", h.Timings.EndedAt, h.TalkMS, r.clock.Now())
	}
	if cfg := r.cbs.begun[e.CallID]; cfg.NextSequence != 3 {
		t.Fatalf("BeginCall %+v", cfg)
	}
	if got := seqs.seq(e.CallID); got != 4 {
		t.Fatalf("recording next_sequence %d, want 4 (after the hangup's 3)", got)
	}
	v, ok := r.m.Get(agency, e.CallID)
	if !ok || v.Reason != core.ReasonEdgeRestart || v.Recording == nil || v.Recording.Status != RecordingUploading {
		t.Fatalf("view %+v", v)
	}
	if _, ok := r.m.Get(voiceCore, e.CallID); ok {
		t.Fatal("another consumer sees the recovered call")
	}
	if !slices.Equal(done, []string{e.CallID}) {
		t.Fatalf("done %v", done)
	}
	validateEvents(t, r.cbs.forCall(e.CallID))
}

func TestRecoverByeAttempts(t *testing.T) {
	base := crashedCall(t, baseReq())
	refused := &dialog.ByeError{Code: 481}
	for name, tc := range map[string]struct {
		script   []error
		attempts int
		want     RecoverReport
	}{
		"retry then ok": {[]error{context.DeadlineExceeded, errors.New("send failed")}, 3, RecoverReport{Calls: 1, ByeOK: 1}},
		"481 no retry":  {[]error{refused}, 1, RecoverReport{Calls: 1, ByeRefused: 1}},
		// A digest trunk challenging the BYE: no credentials after a restart, no retry, and
		// not reported as a trunk that had already ended the leg.
		"401 challenged": {[]error{&dialog.ByeError{Code: 401}}, 1, RecoverReport{Calls: 1, ByeChallenged: 1}},
		"407 challenged": {[]error{&dialog.ByeError{Code: 407}}, 1, RecoverReport{Calls: 1, ByeChallenged: 1}},
		"never answered": {[]error{context.DeadlineExceeded, context.DeadlineExceeded, context.DeadlineExceeded, nil}, 3, RecoverReport{Calls: 1, ByeFailed: 1}},
		"bad record":     {[]error{dialog.ErrInvalidRecord}, 1, RecoverReport{Calls: 1, ByeFailed: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			b := &fakeByer{script: tc.script}
			rep := r.m.RecoverDialogs(recoverCtx(t), []journal.Entry{base}, RecoverOptions{Byer: b, ByeTimeout: 50 * time.Millisecond})
			if rep != tc.want {
				t.Fatalf("report %+v, want %+v", rep, tc.want)
			}
			at := b.attempts()
			if len(at) != tc.attempts {
				t.Fatalf("%d attempts, want %d", len(at), tc.attempts)
			}
			for i, rec := range at {
				if rec.CSeq != base.Dialog.CSeq+uint32(i) {
					t.Errorf("attempt %d CSeq %d", i, rec.CSeq)
				}
			}
			// Whatever the BYE did, the consumer gets its hangup.
			r.oneHangup(base.CallID)
		})
	}
	t.Run("no byer", func(t *testing.T) {
		r := newRig(t)
		if rep := r.m.RecoverDialogs(recoverCtx(t), []journal.Entry{base}, RecoverOptions{}); rep.ByeFailed != 1 {
			t.Fatalf("report %+v", rep)
		}
		r.oneHangup(base.CallID)
	})
}

// TestRecoverParallel: entries are recovered concurrently up to Parallel, and a slow
// trunk (no BYE answer) costs ByeTimeout×attempts, not more.
func TestRecoverParallel(t *testing.T) {
	base := crashedCall(t, baseReq())
	r := newRig(t)
	var es []journal.Entry
	for range 10 {
		e := base
		e.CallID = newCallID()
		es = append(es, e)
	}
	b := &fakeByer{block: make(chan struct{})} // never answers
	start := time.Now()
	rep := r.m.RecoverDialogs(recoverCtx(t), es, RecoverOptions{Byer: b, Parallel: 4, ByeTimeout: 100 * time.Millisecond, ByeAttempts: 2})
	if rep.Calls != 10 || rep.ByeFailed != 10 {
		t.Fatalf("report %+v", rep)
	}
	if p := b.peak.Load(); p > 4 || p < 2 {
		t.Fatalf("peak concurrency %d, want 4 at most (and some)", p)
	}
	// 10 calls, 4 at a time, 2×100 ms each: 3 rounds, about 600 ms.
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("took %v", el)
	}
	for _, e := range es {
		r.oneHangup(e.CallID)
	}
}

// TestRecoverCancelled: entries not reached when ctx ends stay in the journal (no Done).
func TestRecoverCancelled(t *testing.T) {
	base := crashedCall(t, baseReq())
	r := newRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var done atomic.Int32
	rep := r.m.RecoverDialogs(ctx, []journal.Entry{base, base}, RecoverOptions{Byer: &fakeByer{}, Done: func(string) { done.Add(1) }})
	if rep.Calls != 0 || done.Load() != 0 {
		t.Fatalf("report %+v done %d", rep, done.Load())
	}
}

// panicByer panics on every BYE (audit DOS-7).
type panicByer struct{}

func (panicByer) ByeFromRecord(context.Context, dialog.Record, sip.Reason) error {
	panic("injected BYE panic")
}

// A panic while recovering one crashed call (it reads the journal record and parses the
// trunk's answer) is contained: that BYE counts as failed, the call's final callback still
// goes out and recovery finishes (audit DOS-7).
func TestRecoverPanicIsAFailedBye(t *testing.T) {
	var n atomic.Int32
	core.SetPanicCounter(func(c string) {
		if c == core.ComponentRecovery {
			n.Add(1)
		}
	})
	t.Cleanup(func() { core.SetPanicCounter(nil) })
	e := crashedCall(t, baseReq())
	r := newRig(t)
	var done []string
	rep := r.m.RecoverDialogs(recoverCtx(t), []journal.Entry{e}, RecoverOptions{
		Byer: panicByer{}, Done: func(id string) { done = append(done, id) },
	})
	if rep.Calls != 1 || rep.ByeFailed != 1 || n.Load() != 1 {
		t.Fatalf("report %+v, %d panics counted", rep, n.Load())
	}
	if h := r.oneHangup(e.CallID); h.Reason != core.ReasonEdgeRestart {
		t.Fatalf("hangup %+v", h.Outcome)
	}
	if !slices.Equal(done, []string{e.CallID}) {
		t.Fatalf("done %v", done)
	}
}

// TestRecoverChecksJournalDestinations (audit COV-1): a journal entry's BYE destination is
// checked as a trunk address is at call time. A refused Dest skips the BYE (the final
// callback still goes out); a refused Redial is dropped and the BYE goes to Dest. A valid
// destination gets its BYE even though no trunk is configured and the consumer is gone:
// ending the carrier leg is the point of the journal.
func TestRecoverChecksJournalDestinations(t *testing.T) {
	base := crashedCall(t, baseReq())
	refused := netip.MustParseAddr("192.0.2.66")
	problem := func(a netip.Addr) string {
		if a == refused {
			return "reserved"
		}
		return ""
	}

	r := newRig(t)
	bad := base
	bad.Dialog.Dest = netip.AddrPortFrom(refused, 5060)
	b := &fakeByer{}
	rep := r.m.RecoverDialogs(recoverCtx(t), []journal.Entry{bad}, RecoverOptions{Byer: b, DestProblem: problem})
	if rep != (RecoverReport{Calls: 1, ByeSkipped: 1}) || len(b.attempts()) != 0 {
		t.Fatalf("refused dest: report %+v, BYEs %+v", rep, b.attempts())
	}
	if h := r.oneHangup(bad.CallID); h.Reason != core.ReasonEdgeRestart {
		t.Fatalf("hangup %+v", h.Outcome)
	}

	r = newRig(t)
	redial := base
	redial.Consumer = "gone"
	redial.Dialog.Redial = netip.AddrPortFrom(refused, 5070)
	b = &fakeByer{}
	rep = r.m.RecoverDialogs(recoverCtx(t), []journal.Entry{redial}, RecoverOptions{Byer: b, DestProblem: problem})
	at := b.attempts()
	if rep.ByeOK != 1 || len(at) != 1 || at[0].Dest != base.Dialog.Dest || at[0].Redial.IsValid() {
		t.Fatalf("valid dest, refused redial, consumer gone: report %+v, BYEs %+v", rep, at)
	}
}

// allowOnly is a URLChecker that accepts URLs starting with one prefix, for one consumer.
type allowOnly struct {
	consumer core.ConsumerID
	prefix   string
}

func (a allowOnly) Allowed(c core.ConsumerID, raw string, _ urlpolicy.Kind) bool {
	return c == a.consumer && strings.HasPrefix(raw, a.prefix)
}

// TestRecoverDropsCallbackURLsNoLongerAllowed (audit COV-1): the per-call callback URLs
// stored in a journal entry must pass the consumer's allowed prefixes as they are at the
// restart. One that does not is dropped (its events go to the consumer's configured URL);
// the others are kept.
func TestRecoverDropsCallbackURLsNoLongerAllowed(t *testing.T) {
	e := crashedCall(t, baseReq())
	e.CallbackURLs = callbacks.CallbackURLs{
		Hangup:    "https://agency.internal/hangup",
		Recording: "https://old.agency.example/recording",
	}
	r := newRig(t, func(_ *Config, d *Deps) { d.URLs = allowOnly{agency, "https://agency.internal/"} })
	r.m.RecoverDialogs(recoverCtx(t), []journal.Entry{e}, RecoverOptions{Byer: &fakeByer{}})
	r.oneHangup(e.CallID)
	want := callbacks.CallbackURLs{Hangup: "https://agency.internal/hangup"}
	if got := r.cbs.begun[e.CallID].URLs; got != want {
		t.Fatalf("recovered callback URLs %+v, want %+v", got, want)
	}
}
