package session

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/trunks"
)

// endPre1xx ends an attempt that failed before any 1xx: Dial gets the typed error, the
// call keeps its outcome for GET, and no callback is sent (failure-mapping §4).
func (c *call) endPre1xx(p Pre1xx) {
	c.pre1xx = &p
	c.recView = nil // nothing was recorded
	r := Pre1xxError(p)
	c.result = r.Call
	c.sipFinal = r.SIPStatus
	if p.Transport == TransportResponse && p.HasQ850 {
		c.q850 = p.Q850
	}
	c.decided = true
	c.endedAt = c.now()
	c.m.d.Metrics.Invite(string(c.cons.ID), string(c.dir), c.req.TrunkID, string(r.Code))
	c.m.d.Metrics.CallEnded(string(c.cons.ID), string(c.dir), string(r.Call.Status), string(r.Call.Reason))
	c.log.Info("call failed before any provisional response", "code", string(r.Code), "sip_status", r.SIPStatus,
		"q850", c.q850, "status", string(r.Call.Status), "reason", string(r.Call.Reason), "transport", string(p.Transport))
	c.finishResources()
	c.state = core.StateEnded
	v := c.publishFinal()
	failure := ""
	if p.Transport != TransportResponse {
		failure = string(p.Transport)
	}
	c.endInvite(c.sipFinal, c.q850, failure)
	var fields []slog.Attr // logged by finish only, so needed only for a span that records
	if c.spanRec {
		fields = c.endFields(c.mediaSummary())
	}
	c.endTrace(v, fields)
	c.replyDial(dialResult{err: &Pre1xxFailure{CallID: c.e.id, Pre1xx: p}})
	c.retire()
}

// finish ends a call that was created (201): classify, publish the final view, emit the
// hangup callback exactly once, hand the recording to the uploader, release everything.
func (c *call) finish() {
	if c.finished {
		return
	}
	// The journal entry goes first: a crash from here on must not end the call twice (a
	// second BYE and a second final callback at the next start).
	c.unjournal()
	if !c.decided {
		if c.answered {
			c.decideRemote(EndInternalErrorAfterAnswer, "")
		} else {
			c.decideRemote(EndInternalErrorBeforeAnswer, "")
		}
	}
	c.result = Classify(Outcome{Direction: c.dir, Ending: c.ending, SIPStatus: c.sipFinal, Q850: c.q850, HasQ850: c.q850 != 0})
	if c.recView != nil && c.recView.Status == RecordingRequested {
		// Recording was asked for but the call never connected: nothing was recorded.
		c.recView = nil
	}
	c.finishResources()
	c.state = core.StateEnded
	v := c.publishFinal()
	c.emitHangup(v)
	seq := c.m.d.Callbacks.EndCall(c.e.id)
	if c.recItem != nil {
		it := *c.recItem
		it.NextSequence = max(it.NextSequence, seq)
		err := errNoUploader
		if c.m.d.Uploads != nil {
			err = c.m.d.Uploads.Enqueue(it)
		}
		if err != nil {
			c.log.Error("queueing recording upload", "error", err)
			c.recordingNotQueued(it)
		}
	}
	result := "answered"
	if !c.result.Answered {
		result = string(c.result.Status)
	}
	c.m.d.Metrics.Invite(string(c.cons.ID), string(c.dir), c.req.TrunkID, result)
	c.m.d.Metrics.CallEnded(string(c.cons.ID), string(c.dir), string(c.result.Status), string(c.result.Reason))
	ring, _ := v.RingMS()
	talk, _ := v.TalkMS()
	ms := c.mediaSummary()
	if c.result.Answered {
		c.m.d.Metrics.CallMedia(c.spanCtx, string(c.cons.ID), string(c.dir), c.req.TrunkID, ms)
	}
	fields := c.endFields(ms)
	// sip_status and q850 are what the trunk (or, inbound, the edge) sent, 0 for none,
	// whoever ended the call: they help find the call in the trunk's records. The
	// measurements follow (docs/telemetry-design.md §2.3); trace_id and span_id come with
	// the logger.
	attrs := append(make([]slog.Attr, 0, 11+len(fields)),
		slog.String("direction", string(c.dir)), slog.String("status", string(c.result.Status)),
		slog.String("reason", string(c.result.Reason)), slog.String("ended_by", string(c.result.EndedBy)),
		slog.Bool("answered", c.result.Answered), slog.String("ending", string(c.ending)),
		slog.Int("sip_status", c.sipFinal), slog.Int("q850", c.q850), slog.Int64("ring_ms", ring), slog.Int64("talk_ms", talk))
	attrs = append(attrs, fields...)
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "call ended", attrs...)
	c.endTrace(v, fields)
	c.retire()
}

var errNoUploader = errors.New("no recording uploader")

// recordingNotQueued gives up a recording the uploader could not take: the hangup said
// recording_pending, so the recording callback follows, with status failed (D1).
func (c *call) recordingNotQueued(it recording.SpoolItem) {
	c.m.setRecordingStatus(c.e.id, RecordingFailed, nil)
	c.m.d.Metrics.RecordingGiveUp(string(c.cons.ID))
	ev := it.FailedCallback(callbacks.RecordingSpoolError, c.now())
	ev.Direction = c.dir
	c.m.d.Callbacks.BeginCall(c.e.id, c.callbackConfig(it.CallbackURLs, it.NextSequence))
	c.m.d.Callbacks.Emit(ev)
	c.m.d.Callbacks.EndCall(c.e.id)
}

// finishResources stops the timers and media and releases the RTP stream, its ports and
// the channel lease.
func (c *call) finishResources() {
	stopTimer(&c.dialTimer)
	stopTimer(&c.ringTimer)
	stopTimer(&c.maxTimer)
	c.stopMedia()
	if c.socketDial {
		// The socket was still opening: wait (mediaCtx is cancelled) and stop it.
		r := <-c.sockets
		c.socketDial = false
		if r.err == nil {
			c.stopSocket(r.sock)
		}
	}
	if c.in2 != nil && c.in2.offerPending {
		// mediaCtx is cancelled: the offer request returns at once.
		<-c.in2.offers
		c.in2.offerPending = false
	}
	c.rtpFinal = c.stream.Stats()
	c.rtpReport.Report(c.rtpFinal)
	if err := c.stream.Close(); err != nil {
		c.log.Debug("closing RTP stream", "error", err)
	}
	c.lease.Release()
}

// retire marks the actor finished and the call no longer live.
func (c *call) retire() {
	c.finished = true
	c.m.retire(c.e)
	c.m.d.Metrics.CallsActive(string(c.cons.ID), string(c.dir), -1)
}

// snapshot builds the view of the call as it stands.
func (c *call) snapshot() CallView {
	v := CallView{
		ID: c.e.id, Consumer: c.cons.ID, Direction: c.dir, State: c.state, DID: c.did,
		To: c.req.To, From: c.req.From, TrunkID: c.req.TrunkID, SIPCallID: c.sipCallID,
		Codec: c.codec, ClientRef: c.req.ClientRef, Record: c.recordAsked,
		CreatedAt: c.createdAt, RingingAt: c.ringingAt, AnsweredAt: c.answeredAt,
		// A live call that has been answered says so (schema: "true if the call reached
		// the answered state"); the ended view takes the classified result below.
		Answered: c.answered,
	}
	if c.recView != nil {
		r := *c.recView
		v.Recording = &r
	}
	if c.state == core.StateEnded {
		v.Status, v.Reason, v.EndedBy, v.Answered = c.result.Status, c.result.Reason, c.result.EndedBy, c.result.Answered
		v.EndedAt = c.endedAt
		if !v.Answered {
			v.SIPStatus = c.sipFinal
		}
		if c.reportsQ850() {
			v.Q850, v.HasQ850 = c.q850, true
		}
	}
	return v
}

// reportsQ850: the cause is reported only when the trunk ended the call with it (hangup
// schema: always null when the edge or the consumer ended the call).
func (c *call) reportsQ850() bool {
	if c.q850 == 0 {
		return false
	}
	switch c.ending {
	case EndFinalResponse, EndRemoteBye, EndInboundCallerCancel, EndInboundFallbackRemoteBye:
		return true
	}
	return c.pre1xx != nil
}

// publish stores the current view for readers and returns it.
func (c *call) publish() CallView {
	v := c.snapshot()
	c.e.mu.Lock()
	c.e.view = v
	c.e.mu.Unlock()
	return v.clone()
}

// publishFinal publishes the ended view. Recording status changes after this point come
// only from the uploader (setRecordingStatus).
func (c *call) publishFinal() CallView { return c.publish() }

func (c *call) envelope() callbacks.Envelope {
	return callbacks.Envelope{CallID: c.e.id, Consumer: c.cons.ID, ClientRef: c.req.ClientRef,
		OccurredAt: callbacks.At(c.now())}
}

func (c *call) leg() callbacks.Leg {
	return callbacks.Leg{To: c.req.To, From: c.req.From, TrunkID: c.req.TrunkID, SIPCallID: c.sipCallID}
}

func (c *call) emit(ev callbacks.Event) {
	c.m.d.Callbacks.Emit(ev)
	c.emitted++
}

func (c *call) emitRinging(code int) {
	c.emit(&callbacks.Ringing{Envelope: c.envelope(), Leg: c.leg(), SIPStatus: code})
}

func (c *call) emitAnswer() {
	ring := millis(c.answeredAt.Sub(c.createdAt))
	c.emit(&callbacks.Answer{Envelope: c.envelope(), Leg: c.leg(), Codec: c.codec,
		AnsweredAt: callbacks.At(c.answeredAt), RingMS: ring})
}

// emitHangup emits the call's final callback. finish runs again when it panicked, so the
// callback counts as sent only once Emit has returned: a panic inside Emit repeats it rather
// than lose it, because a consumer that hears of no end keeps the call open for ever. The
// repeat is the same event, and consumers drop a second one with the same event_id.
func (c *call) emitHangup(v CallView) {
	if c.finalSent { // guard:M72 a panic later in finish does not send a second final callback
		return
	}
	if c.final == nil {
		if c.in2 != nil {
			c.final = &callbacks.InboundStatus{Envelope: c.envelope(), DID: c.did, Leg: c.leg(), Outcome: c.outcome(v),
				Offer: c.in2.stats.Summary(c.in2.ans)}
		} else {
			c.final = &callbacks.Hangup{Envelope: c.envelope(), Leg: c.leg(), Outcome: c.outcome(v)}
		}
	}
	c.emit(c.final)
	c.finalSent = true
}

// outcome is the end-of-call part of hangup and inbound-status.
func (c *call) outcome(v CallView) callbacks.Outcome { return viewOutcome(v, c.recItem != nil) }

// viewOutcome is the end-of-call part of hangup and inbound-status for an ended view.
func viewOutcome(v CallView, recordingPending bool) callbacks.Outcome {
	out := callbacks.Outcome{
		Status: v.Status, Reason: v.Reason, SIPStatus: v.SIPStatus, EndedBy: v.EndedBy, Answered: v.Answered,
		Timings: callbacks.Timings{
			CreatedAt: callbacks.At(v.CreatedAt), RingingAt: callbacks.At(v.RingingAt),
			AnsweredAt: callbacks.At(v.AnsweredAt), EndedAt: callbacks.At(v.EndedAt),
		},
		RecordingPending: recordingPending,
	}
	if v.HasQ850 {
		q := v.Q850
		out.Q850 = &q
	}
	out.RingMS, _ = v.RingMS()
	out.TalkMS, _ = v.TalkMS()
	out.DurationS, _ = v.DurationS()
	return out
}

// countFinal records a final INVITE response in the metrics: outbound, one the trunk sent;
// inbound, one we sent.
func (c *call) countFinal(code int, err error) {
	c.m.d.Metrics.FinalResponse(string(c.cons.ID), string(c.dir), c.req.TrunkID, code)
	if code == 488 || code == 606 || errors.Is(err, dialog.ErrAnswerSDP) {
		c.m.d.Metrics.CodecReject(string(c.cons.ID), string(c.dir))
	}
}

func dialogTarget(t trunks.Target) dialog.Target {
	dt := dialog.Target{
		Host: t.Host, Port: t.Port, Addrs: t.Addresses, Transport: t.Transport,
		NumberFormat: t.NumberFormat, CountryCode: t.CountryCode, CallerIDHeader: t.CallerIDHeader,
	}
	if t.Auth.Digest() {
		dt.Auth = &dialog.Digest{Username: t.Auth.Username, Password: t.Auth.Password, Realm: t.Auth.Realm}
	}
	return dt
}

func sdpCodecs(cs []trunks.Codec) []sdp.Codec {
	if len(cs) == 0 {
		return nil
	}
	out := make([]sdp.Codec, 0, len(cs))
	for _, c := range cs {
		switch c {
		case trunks.CodecPCMA:
			out = append(out, sdp.PCMA)
		case trunks.CodecPCMU:
			out = append(out, sdp.PCMU)
		}
	}
	return out
}

func netipAddrPort(ip netip.Addr, port uint16) netip.AddrPort { return netip.AddrPortFrom(ip, port) }
