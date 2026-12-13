package session

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/journal"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/urlpolicy"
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
		Dialog: r, TraceParent: c.traceParent(),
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
	// DestProblem, if set, checks each entry's BYE destination (Dest, and Redial when
	// set) as a trunk address is checked at call time: "" allows it, anything else is
	// the reason it is refused (trunks.HostGuard.DestinationProblem). A refused Dest skips
	// the BYE; a refused Redial is dropped. nil checks nothing (tests).
	DestProblem func(netip.Addr) string
	// Done, if set, is called for each entry once its BYE was attempted and its callback
	// queued (the journal removes the entry there).
	Done func(callID string)
	// Link is the span covering the whole recovery (journal.recover): each entry's
	// call.recover span, a child of the crashed call's span (Entry.TraceParent), links to
	// it. An entry without a stored traceparent gets a child of ctx's span instead.
	Link trace.SpanContext
}

// RecoverReport counts what RecoverDialogs did.
type RecoverReport struct {
	Calls int
	// ByeOK: a 2xx; ByeRefused: another final response (481: the trunk had already ended
	// the dialog); ByeChallenged: 401/407, which a restart cannot answer (the trunk's
	// credentials come back only when its consumer re-pushes it, after recovery, and the
	// journal never stores them): the leg may stay up until the carrier's timers end it;
	// ByeFailed: no response, a transport error or an unusable record; ByeSkipped: the
	// entry's destination is not an address a trunk can have (DestProblem), so no BYE
	// was sent.
	ByeOK, ByeRefused, ByeChallenged, ByeFailed, ByeSkipped int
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
			defer core.Contain(m.log, core.ComponentRecovery, "panic recovering a crashed call") // audit DOS-7
			span := m.startRecoverSpan(ctx, e, o.Link)
			bye := m.safeRecoverBye(ctx, e, o, span.SpanContext())
			pending := m.recoverCallback(e, restart, o.Recordings, span.SpanContext())
			if span.IsRecording() {
				span.SetAttributes(attribute.String("bye", bye.String()), attribute.Bool("recording_pending", pending))
			}
			span.End()
			mu.Lock()
			rep.Calls++
			switch bye {
			case byeOK:
				rep.ByeOK++
			case byeRefused:
				rep.ByeRefused++
			case byeChallenged:
				rep.ByeChallenged++
			case byeSkipped:
				rep.ByeSkipped++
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

// startRecoverSpan starts an entry's call.recover span: a child of the crashed call's span
// when the entry stored it (so that trace gets its ending), else of ctx's, linked to the
// recovery's span.
func (m *Manager) startRecoverSpan(ctx context.Context, e journal.Entry, link trace.SpanContext) trace.Span {
	ctx, _ = telemetry.ContextWithTraceParent(ctx, e.TraceParent)
	opts := []trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindInternal)}
	if link.IsValid() {
		opts = append(opts, trace.WithLinks(trace.Link{SpanContext: link}))
	}
	_, span := m.tracer.Start(ctx, spanRecover, opts...)
	if span.IsRecording() {
		span.SetAttributes(
			attribute.String(attrCallID, e.CallID),
			attribute.String(attrConsumer, string(e.Consumer)),
			attribute.String(attrDirection, string(e.Direction)))
	}
	return span
}

type byeOutcome int

const (
	byeFailed byeOutcome = iota
	byeOK
	byeRefused
	byeChallenged
	byeSkipped
)

// String is the bye attribute of call.recover.
func (b byeOutcome) String() string {
	switch b {
	case byeOK:
		return "ok"
	case byeRefused:
		return "refused"
	case byeChallenged:
		return "challenged"
	case byeSkipped:
		return "skipped"
	}
	return "failed"
}

// safeRecoverBye is recoverBye with a panic (in the journal record or the trunk's answer)
// logged, counted (sip_panics_total{component="recovery"}) and taken as a failed BYE, so
// the call's final callback still goes out (audit DOS-7, ADR 0042).
func (m *Manager) safeRecoverBye(ctx context.Context, e journal.Entry, o RecoverOptions, sc trace.SpanContext) (out byeOutcome) {
	defer func() {
		if core.Contained(m.log, core.ComponentRecovery, "panic sending the BYE of a crashed call", recover()) != nil {
			out = byeFailed
		}
	}()
	return m.recoverBye(ctx, e, o, sc)
}

func (m *Manager) recoverBye(ctx context.Context, e journal.Entry, o RecoverOptions, sc trace.SpanContext) byeOutcome {
	if o.Byer == nil {
		return byeFailed
	}
	log := telemetry.LoggerWithSpan(m.log, sc).With("call_id", e.CallID, "consumer", string(e.Consumer), "sip_call_id", e.Dialog.CallID)
	r := e.Dialog
	if o.DestProblem != nil { // guard:M59
		if p := o.DestProblem(r.Dest.Addr()); p != "" {
			log.Warn("recovered call: journal BYE destination is not an address a trunk can have; no BYE sent",
				"dest", r.Dest.String(), "problem", p)
			return byeSkipped
		}
		if r.Redial.IsValid() {
			if p := o.DestProblem(r.Redial.Addr()); p != "" {
				log.Warn("recovered call: journal redial address is not an address a trunk can have; dropped",
					"redial", r.Redial.String(), "problem", p)
				r.Redial = netip.AddrPort{}
			}
		}
	}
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

// recoveredURLs returns the per-call callback URLs of a journal entry that the consumer's
// current allowed prefixes still accept (ADR 0022): an entry outlives configuration
// changes, and the journal is trusted for its shape only (audit COV-1). A refused URL is
// dropped, so its event goes to the consumer's configured URL instead. An unknown consumer
// keeps none; the dispatcher drops its events anyway.
func (m *Manager) recoveredURLs(e journal.Entry, log *slog.Logger) callbacks.CallbackURLs {
	u := e.CallbackURLs
	for _, f := range []*string{&u.Default, &u.Ringing, &u.Answer, &u.Hangup, &u.Recording, &u.InboundStatus} {
		if *f == "" {
			continue
		}
		if m.d.URLs == nil || !m.d.URLs.Allowed(e.Consumer, *f, urlpolicy.HTTP) { // guard:M66
			log.Warn("recovered call: stored callback URL outside the consumer's allowed prefixes; dropped",
				"call_id", e.CallID, "consumer", string(e.Consumer), "url", urlpolicy.Redact(*f))
			*f = ""
		}
	}
	return u
}

// recoverCallback emits the final callback of a recovered call and stores its ended view.
// It reports whether a recording callback follows.
func (m *Manager) recoverCallback(e journal.Entry, restart time.Time, recs RecordingSequencer, sc trace.SpanContext) bool {
	log := telemetry.LoggerWithSpan(m.log, sc)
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
			log.Error("recovered call: recording spool", "call_id", e.CallID, "error", err)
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
	m.d.Callbacks.BeginCall(e.CallID, callbacks.CallConfig{URLs: m.recoveredURLs(e, log), NextSequence: max(e.NextSequence, 1), Trace: sc})
	m.d.Callbacks.Emit(ev)
	next := m.d.Callbacks.EndCall(e.CallID)
	if pending && next > e.NextSequence+1 {
		// The dispatcher's sequence was further on (events restored from the outbox).
		if _, _, err := recs.RaiseNextSequence(e.CallID, next); err != nil {
			log.Error("recovered call: recording spool", "call_id", e.CallID, "error", err)
		}
	}
	m.mu.Lock()
	if _, live := m.calls[e.CallID]; !live {
		m.ended.add(v, m.clock.Now())
	}
	m.mu.Unlock()
	log.Warn("recovered call after a restart: final callback queued", "call_id", e.CallID,
		"consumer", string(e.Consumer), "direction", string(e.Direction), "event", string(ev.Name()),
		"answered_at", e.AnsweredAt, "recording_pending", pending)
	return pending
}
