package session

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/journal"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
)

// journalDialog saves the call in the crash-recovery journal (ADR 0030) once its dialog
// exists at the trunk: outbound at the answer (our ACK), inbound when our 200 is out (the
// caller's dialog is up, and billable, before its ACK; a call whose ACK never comes ends,
// and its entry goes, like any other). It records the sequence the final callback will
// carry. The write happens on the journal's own goroutine.
func (c *call) journalDialog(r dialog.Record) {
	j := c.m.d.Journal
	if j == nil || c.decided || c.journaled || !r.Valid() {
		return
	}
	answeredAt := c.answeredAt
	if answeredAt.IsZero() {
		answeredAt = c.now() // inbound: our 200; the ACK follows within a round trip
	}
	e := journal.Entry{
		CallID: c.e.id, Consumer: c.cons.ID, Direction: c.dir, TrunkID: c.req.TrunkID, DID: c.did,
		To: c.req.To, From: c.req.From, SIPCallID: c.sipCallID, Codec: c.codec, ClientRef: c.req.ClientRef,
		CallbackURLs: c.req.CallbackURLs, NextSequence: c.emitted + 1,
		CreatedAt: c.createdAt, RingingAt: c.ringingAt, AnsweredAt: answeredAt, SavedAt: c.now(),
		Dialog: r,
	}
	if c.in2 != nil {
		s := c.in2.stats.Summary(c.in2.ans)
		e.Offer = &s
	}
	j.Save(e)
	c.journaled = true
}

// unjournal removes the call from the journal when it ends. It returns once the removal is
// on disk (Journal.Delete), so the final callback that follows can never be duplicated by
// the recovery of a crash.
func (c *call) unjournal() {
	if c.journaled {
		c.journaled = false
		c.m.d.Journal.Delete(c.e.id)
	}
}

// RestartReason is the Reason of the BYE that ends a journaled call after a restart.
var RestartReason = sip.Q850Reason(41, "edge_restart")

// Recovery defaults.
const (
	DefaultRecoverByeTimeout  = 2 * time.Second
	DefaultRecoverByeAttempts = 3
	DefaultRecoverParallel    = 32
)

// RecoverOptions configure RecoverDialogs.
type RecoverOptions struct {
	// Byer sends the BYEs; nil sends none (the callbacks still go out).
	Byer DialogByer
	// Recordings, if set, is asked whether the spool holds each call's recording and
	// moves its callback after the recovered one.
	Recordings RecordingSequencer
	// ByeTimeout bounds one BYE attempt (default 2 s); ByeAttempts is the number of
	// attempts when no final response arrives (default 3; each retry uses the next CSeq).
	ByeTimeout  time.Duration
	ByeAttempts int
	// Parallel caps the calls recovered at once (default 32).
	Parallel int
	// Done, if set, is called for each entry once its BYE was attempted and its callback
	// queued (the journal removes the entry there).
	Done func(callID string)
}

// RecoverReport counts what RecoverDialogs did.
type RecoverReport struct {
	Calls int
	// ByeOK: a 2xx; ByeRefused: another final response (481: the trunk had already ended
	// the dialog); ByeChallenged: 401/407, which a restart cannot answer (the trunk's
	// credentials come back only when its consumer re-pushes it, after recovery, and the
	// journal never stores them): the leg may stay up until the carrier's timers end it;
	// ByeFailed: no response, a transport error or an unusable record.
	ByeOK, ByeRefused, ByeChallenged, ByeFailed int
	// RecordingsPending counts calls whose recording callback follows.
	RecordingsPending int
}

// RecoverDialogs ends the calls a previous process left in the crash-recovery journal
// (ADR 0030). For each entry, in parallel up to Parallel: BYE with
// Q.850;cause=41;text="edge_restart" to the pinned destination (bounded attempts), then
// the consumer's final callback, hangup or inbound-status, with status completed, reason
// edge_restart, ended_by system and ended_at the restart time (now), and
// recording_pending when the spool holds the call's recording (whose callback sequence is
// raised above the hangup's). The call is then readable with Get as an ended call. Run it
// at start-up after the callback outbox is restored and before the recording uploader
// scans the spool and before traffic is served; it returns when every entry is done or
// ctx ends (entries not reached then are left in the journal for the next start).
func (m *Manager) RecoverDialogs(ctx context.Context, entries []journal.Entry, o RecoverOptions) RecoverReport {
	if o.ByeTimeout <= 0 {
		o.ByeTimeout = DefaultRecoverByeTimeout
	}
	if o.ByeAttempts <= 0 {
		o.ByeAttempts = DefaultRecoverByeAttempts
	}
	if o.Parallel <= 0 {
		o.Parallel = DefaultRecoverParallel
	}
	restart := m.clock.Now()
	var (
		mu  sync.Mutex
		rep RecoverReport
		wg  sync.WaitGroup
	)
	sem := make(chan struct{}, o.Parallel)
	for _, e := range entries {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			bye := m.recoverBye(ctx, e, o)
			pending := m.recoverCallback(e, restart, o.Recordings)
			mu.Lock()
			rep.Calls++
			switch bye {
			case byeOK:
				rep.ByeOK++
			case byeRefused:
				rep.ByeRefused++
			case byeChallenged:
				rep.ByeChallenged++
			default:
				rep.ByeFailed++
			}
			if pending {
				rep.RecordingsPending++
			}
			mu.Unlock()
			if o.Done != nil {
				o.Done(e.CallID)
			}
		}()
	}
	wg.Wait()
	return rep
}

type byeOutcome int

const (
	byeFailed byeOutcome = iota
	byeOK
	byeRefused
	byeChallenged
)

func (m *Manager) recoverBye(ctx context.Context, e journal.Entry, o RecoverOptions) byeOutcome {
	if o.Byer == nil {
		return byeFailed
	}
	log := m.log.With("call_id", e.CallID, "consumer", string(e.Consumer), "sip_call_id", e.Dialog.CallID)
	r := e.Dialog
	for attempt := 1; ; attempt++ {
		actx, cancel := context.WithTimeout(ctx, o.ByeTimeout)
		err := o.Byer.ByeFromRecord(actx, r, RestartReason)
		cancel()
		var be *dialog.ByeError
		switch {
		case err == nil:
			log.Info("recovered call: trunk leg ended", "dest", r.Dest.String())
			return byeOK
		case errors.As(err, &be) && (be.Code == 401 || be.Code == 407):
			log.Warn("recovered call: BYE challenged for digest credentials, which a restart does not have; "+
				"the trunk leg may stay up until the carrier's timers end it", "status", be.Code, "dest", r.Dest.String())
			return byeChallenged
		case errors.As(err, &be):
			log.Info("recovered call: BYE refused (the trunk had ended it)", "status", be.Code)
			return byeRefused
		case errors.Is(err, dialog.ErrInvalidRecord), attempt >= o.ByeAttempts, ctx.Err() != nil:
			log.Warn("recovered call: BYE got no answer; the trunk leg may stay up until the carrier's timers end it",
				"dest", r.Dest.String(), "attempts", attempt, "error", err)
			return byeFailed
		}
		r.CSeq++ // a new transaction
	}
}

// recoverCallback emits the final callback of a recovered call and stores its ended view.
// It reports whether a recording callback follows.
func (m *Manager) recoverCallback(e journal.Entry, restart time.Time, recs RecordingSequencer) bool {
	res := Classify(Outcome{Direction: e.Direction, Ending: EndEdgeRestart})
	v := CallView{
		ID: e.CallID, Consumer: e.Consumer, Direction: e.Direction, State: core.StateEnded, DID: e.DID,
		To: e.To, From: e.From, TrunkID: e.TrunkID, SIPCallID: e.SIPCallID, Codec: e.Codec, ClientRef: e.ClientRef,
		CreatedAt: e.CreatedAt, RingingAt: e.RingingAt, AnsweredAt: e.AnsweredAt, EndedAt: restart,
		Status: res.Status, Reason: res.Reason, EndedBy: res.EndedBy, Answered: res.Answered,
	}
	if restart.Before(e.AnsweredAt) {
		v.EndedAt = e.AnsweredAt // a clock step back: never a negative talk time
	}
	pending := false
	if recs != nil {
		it, ok, err := recs.RaiseNextSequence(e.CallID, e.NextSequence+1)
		if err != nil {
			m.log.Error("recovered call: recording spool", "call_id", e.CallID, "error", err)
		}
		if ok {
			pending = true
			v.Record = true
			v.Recording = &RecordingView{CallID: e.CallID, Status: RecordingUploading, StartedAt: it.StartedAt}
		}
	}
	env := callbacks.Envelope{CallID: e.CallID, Consumer: e.Consumer, ClientRef: e.ClientRef, OccurredAt: callbacks.At(restart)}
	leg := callbacks.Leg{To: e.To, From: e.From, TrunkID: e.TrunkID, SIPCallID: e.SIPCallID}
	out := viewOutcome(v, pending)
	var ev callbacks.Event
	if e.Direction == core.DirectionInbound {
		st := &callbacks.InboundStatus{Envelope: env, DID: e.DID, Leg: leg, Outcome: out}
		if e.Offer != nil {
			st.Offer = *e.Offer
		}
		ev = st
	} else {
		ev = &callbacks.Hangup{Envelope: env, Leg: leg, Outcome: out}
	}
	m.d.Callbacks.BeginCall(e.CallID, callbacks.CallConfig{URLs: e.CallbackURLs, NextSequence: max(e.NextSequence, 1)})
	m.d.Callbacks.Emit(ev)
	next := m.d.Callbacks.EndCall(e.CallID)
	if pending && next > e.NextSequence+1 {
		// The dispatcher's sequence was further on (events restored from the outbox).
		if _, _, err := recs.RaiseNextSequence(e.CallID, next); err != nil {
			m.log.Error("recovered call: recording spool", "call_id", e.CallID, "error", err)
		}
	}
	m.mu.Lock()
	if _, live := m.calls[e.CallID]; !live {
		m.ended.add(v, m.clock.Now())
	}
	m.mu.Unlock()
	m.log.Warn("recovered call after a restart: final callback queued", "call_id", e.CallID,
		"consumer", string(e.Consumer), "direction", string(e.Direction), "event", string(ev.Name()),
		"answered_at", e.AnsweredAt, "recording_pending", pending)
	return pending
}
