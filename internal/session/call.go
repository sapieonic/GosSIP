package session

import (
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/limits"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/rtp"
	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/telemetry/adapters"
	"github.com/sapieonic/gossip/internal/trunks"
	"github.com/sapieonic/gossip/internal/ws"
)

// Inputs posted to the actor's inbox.
type (
	timerKind  int
	timerFired struct{ kind timerKind }
	hangupReq  struct {
		reply  chan CallView
		failed bool // the edge could not hand the call over (EndFailed), not a DELETE
	}
	recordReq  struct{ reply chan recordResp }
	recordResp struct {
		view    RecordingView
		started bool
		err     error
	}
	dialResult struct {
		view CallView
		err  error
	}
	socketResult struct {
		sock MediaSocket
		err  error
	}
)

const (
	timerDialResponse timerKind = iota + 1
	timerRing
	timerMaxDuration
	timerDrain
	timerReconnectWindow
	timerRedial
)

// inboxSize bounds the actor's inbox. Posters block only while it is full and the actor
// is alive.
const inboxSize = 16

// call is the actor of one call (ADR 0020). Every field below is owned by run's goroutine;
// other goroutines talk to it through in, and read the published view in e.
type call struct {
	m       *Manager
	e       *entry
	log     *slog.Logger
	logBase *slog.Logger // log without sip_call_id
	cons    Consumer
	req     DialRequest
	target  trunks.Target
	lease   limits.Lease
	stream  MediaStream
	dlg     Dialog
	dir     core.Direction

	// Inbound only.
	in2 *inboundState
	did string

	in        chan any
	done      chan struct{}
	dialReply chan dialResult
	events    <-chan dialog.Event // the dialog's events; nil once closed
	panics    int                 // panics recovered in the actor (panics.go)

	ringTimeout, maxDuration time.Duration

	final     callbacks.Event // the final callback, kept for a repeat with the same event_id
	finalSent bool            // the final callback is out, or the call must have none

	// SIP state.
	sipCallID string
	// spanSIPCallID is the sip_call_id of the call's spans: the Call-ID's local part.
	spanSIPCallID string
	state         core.CallState
	inviteTried   bool // UAC.Invite was called: from here on an INVITE cannot be ruled out
	begun         bool // the callback queue has the call's routing (BeginCall)
	replied       bool // Dial has its answer (replyDial)
	sawRinging    bool
	answered      bool
	cancelled     bool // we sent (or asked for) CANCEL
	neg           sdp.Negotiated
	codec         string
	emitted       int64 // callbacks emitted so far

	createdAt, ringingAt, answeredAt, endedAt time.Time

	// pending is an ending asked for before the first 1xx; it is applied at the first 1xx.
	pending Ending

	// Outcome.
	decided  bool
	ending   Ending
	stop     ws.StopReason // stop frame reason for the ending
	sipFinal int           // final non-2xx status of the INVITE
	q850     int           // Q.850 cause received from the trunk (0: none)
	pre1xx   *Pre1xx
	result   Result
	finished bool

	ringTimer, maxTimer, dialTimer Timer

	// Media.
	mediaCtx     context.Context
	mediaCancel  context.CancelFunc
	sockets      chan socketResult // cap 1
	socketDial   bool              // a socket dial is in flight
	sock         MediaSocket
	bridge       Bridge
	bridgeRes    chan error // cap 1
	bridgeOn     bool       // bridge.Run is running
	mediaStopped bool
	rtpReport    *adapters.RTPReporter
	streamID     string // stream_id of the current (or last) socket

	// Reconnect (ADR 0027).
	reconnecting   bool   // the socket dropped; redialling within the window
	probation      bool   // resumed on a socket that has not answered yet; the window runs on
	reconnects     int    // reconnects started in this call
	redials        int    // failed dials in the current reconnect
	lostStreamID   string // stream_id of the socket that dropped
	reconnectTimer Timer  // the reconnect window
	redialTimer    Timer  // back-off before the next dial

	// Recording.
	recordAsked bool
	rec         Recorder
	recView     *RecordingView
	recItem     *recording.SpoolItem

	// journaled: the call's dialog is in the crash-recovery journal (ADR 0030).
	journaled bool

	// Tracing (trace.go): the call span, the context that carries it (parent of every
	// child span and exemplar), and the open sip.invite span.
	span         trace.Span
	spanRec      bool // span.IsRecording()
	spanCtx      context.Context
	inviteSpan   trace.Span
	provisionals []int // distinct 1xx codes on sip.invite

	// Measurements for the call span, the `call ended` line and the histograms.
	pdd, answerDelay       time.Duration
	hasPDD, hasAnswerDelay bool
	firstAudio             atomic.Int64 // time to the first trunk audio frame + 1 ns; 0: none (bridge goroutine)
	socketDialAt           time.Time    // start of the socket dial in flight
	wsLosses               int          // media sockets lost mid-call
	rtpFinal               rtp.Stats    // the RTP stream's counters at its close
}

// newCall creates the actor of a call in direction dir and starts its span: for an
// outbound call a child of ctx (the control API request), for an inbound one a root.
func (m *Manager) newCall(ctx context.Context, dir core.Direction, cons Consumer, req DialRequest, tgt trunks.Target, lease limits.Lease, stream MediaStream) *call {
	id := newCallID()
	now := m.clock.Now()
	c := &call{
		m: m, cons: cons, req: req, target: tgt, lease: lease, stream: stream,
		in:        make(chan any, inboxSize),
		done:      make(chan struct{}),
		dialReply: make(chan dialResult, 1),
		sockets:   make(chan socketResult, 1),
		bridgeRes: make(chan error, 1),
		state:     core.StateDialing,
		dir:       dir,
		createdAt: now,
		sipCallID: strings.ToLower(core.NewULID()) + "@" + m.cfg.ExternalIP.String(),
		rtpReport: adapters.NewRTPReporter(m.d.Metrics, cons.ID, req.TrunkID),
	}
	c.ringTimeout = req.RingTimeout
	if c.ringTimeout <= 0 {
		c.ringTimeout = m.cfg.DefaultRingTimeout
	}
	c.maxDuration = req.MaxDuration
	if c.maxDuration <= 0 {
		c.maxDuration = m.cfg.DefaultMaxDuration
	}
	if req.Record {
		c.recordAsked = true
		c.recView = &RecordingView{CallID: id, Status: RecordingRequested, RequestedAt: now}
	}
	c.e = &entry{id: id, consumer: cons.ID, actor: c}
	// sip_call_id is known from the start for outbound calls; AcceptInbound adds the
	// trunk's Call-ID for inbound ones (setSIPCallID).
	c.log = m.log.With("call_id", id, "consumer", string(cons.ID), "trunk_id", req.TrunkID)
	c.logBase = c.log
	c.startTrace(ctx)
	c.mediaCtx, c.mediaCancel = context.WithCancel(c.spanCtx)
	c.setSIPCallID(c.sipCallID)
	c.e.view = c.snapshot()
	return c
}

// setSIPCallID sets the SIP Call-ID and adds it to every later log line of the call. Its
// spans get the local part of our own Call-ID, or a fingerprint of the trunk's
// (spanCallID, ADR 0040).
func (c *call) setSIPCallID(id string) {
	c.sipCallID = id
	c.spanSIPCallID = spanCallID(id, c.dir)
	c.log = c.logBase.With("sip_call_id", id)
	if c.spanRec {
		c.span.SetAttributes(attribute.String(attrSIPCallID, c.spanSIPCallID))
	}
}

// releaseResources frees what a call took before its actor started (unstarted.release):
// result is why, on the call span that ends here.
func (c *call) releaseResources(result string) {
	if c.spanRec {
		c.span.SetAttributes(attribute.String(attrResult, result))
	}
	c.span.End()
	c.mediaCancel()
	_ = c.stream.Close()
	c.lease.Release()
}

// post delivers msg to the actor; false when the actor has finished.
func (c *call) post(msg any) bool {
	select {
	case <-c.done:
		return false
	default:
	}
	select {
	case c.in <- msg:
		return true
	case <-c.done:
		return false
	}
}

// after starts a timer that posts kind to the actor.
func (c *call) after(d time.Duration, kind timerKind) Timer {
	return c.m.clock.AfterFunc(d, func() { c.post(timerFired{kind: kind}) })
}

// run is the actor loop. Each step runs contained: a panic ends this call with
// internal_error and nothing else (panics.go).
func (c *call) run() {
	defer close(c.done)
	defer func() {
		// Whatever went wrong, Dial gets an answer: without one the request hangs and its
		// Idempotency-Key stays in progress for ever. Every ending above answers by itself.
		if !c.replied {
			c.replyDial(dialResult{err: c.dialFailed(nil)})
		}
	}()
	c.contained(c.begin)
	for !c.finished {
		c.contained(c.step)
	}
}

// begin sends the INVITE (outbound) or the offer (inbound).
func (c *call) begin() {
	if c.in2 != nil {
		c.events = c.dlg.Events()
		c.startOffer()
		return
	}
	c.dialTimer = c.after(c.m.cfg.DialResponseTimeout, timerDialResponse)
	c.ringTimer = c.after(c.ringTimeout, timerRing)
	if c.invite() {
		c.events = c.dlg.Events()
	}
}

// step handles one input of the actor.
func (c *call) step() {
	select {
	case ev, ok := <-c.events:
		if !ok {
			c.events = nil
			c.onEventsClosed()
			return
		}
		c.onEvent(ev)
	case msg := <-c.in:
		c.onInput(msg)
	case r := <-c.sockets:
		c.socketDial = false
		c.recordSocketDial(r)
		c.onSocket(r)
	case err := <-c.bridgeRes:
		c.bridgeOn = false
		c.onMedia(err)
	case err := <-c.lostSockets():
		c.onStreamLost(err)
	case <-c.probationAlive():
		c.onSocketAlive()
	case r := <-c.offerResults():
		c.in2.offerPending = false
		c.onOffer(r)
	case <-c.playDone():
		c.in2.playing = nil
		c.applyLocal(EndInboundOfferFallback)
	}
}

// invite sends the INVITE; false when it could not be sent (the call is finished).
func (c *call) invite() bool {
	local := c.stream.LocalAddr()
	sess := sdp.NewSession(netipAddrPort(c.m.cfg.ExternalIP, local.Port()), 0)
	ctx, cancel := context.WithTimeout(c.spanCtx, c.m.cfg.DialResponseTimeout)
	defer cancel()
	c.startInvite(trace.SpanKindClient)
	c.event("sip.invite.sent")
	c.inviteTried = true
	dlg, err := c.m.d.UAC.Invite(ctx, dialogTarget(c.target), dialog.InviteParams{
		To: c.req.To, From: c.req.From, Media: sess, Codecs: sdpCodecs(c.target.Codecs), CallID: c.sipCallID,
		OnChallenge: c.onChallenge(),
	})
	if err != nil {
		c.log.Info("INVITE not sent", "error", err)
		c.endPre1xx(Pre1xx{Transport: TransportError})
		return false
	}
	c.dlg = dlg
	return true
}

// onEvent handles one dialog event.
func (c *call) onEvent(ev dialog.Event) {
	if c.onDialogPanic(ev) {
		return
	}
	c.inviteEvent(ev)
	if _, ok := ev.(dialog.Answered); ok && c.in2 != nil {
		// The caller's ACK of our 200: the call is confirmed and no longer counts against
		// the unconfirmed inbound caps (ADR 0038).
		c.in2.lease.Confirm()
	}
	if _, ok := ev.(dialog.Answered); ok && c.dir == core.DirectionOutbound {
		// The trunk's 2xx (inbound: the caller's ACK of our 200, counted when sent). A 2xx
		// with an unusable answer is not counted (failure-mapping.md: answer_unusable).
		c.countFinal(200, nil)
	}
	if !c.replied {
		c.onEventPre1xx(ev)
		return
	}
	switch ev := ev.(type) {
	case dialog.Provisional:
		c.onProvisional(ev)
	case dialog.Answered:
		if c.cancelled || c.decided {
			// We cancelled: Canceled{Crossed} follows; the call was never connected.
			c.log.Debug("ignoring answer after CANCEL")
			return
		}
		c.onAnswered(ev)
	case dialog.MediaUpdate:
		c.onMediaUpdate(ev)
	case dialog.Failed:
		c.sipFinal, c.q850 = ev.Code, ev.Q850
		c.countFinal(ev.Code, ev.Err)
		c.decideRemote(EndFinalResponse, ws.StopRemoteHangup)
		c.finish()
	case dialog.AnswerUnusable:
		c.onAnswerUnusable()
	case dialog.Canceled:
		if ev.ByCaller {
			c.onCallerCancel(ev)
			return
		}
		c.onCanceled(ev)
	case dialog.RemoteBye:
		c.q850 = ev.Q850
		c.event("sip.bye.received", attribute.Int(attrQ850, ev.Q850))
		if c.in2 != nil && c.in2.fallback && c.answered {
			c.decideRemote(EndInboundFallbackRemoteBye, "")
		} else if c.in2 != nil && !c.answered {
			c.decideRemote(EndInboundCallerCancel, "")
		} else if c.answered {
			c.decideRemote(EndRemoteBye, ws.StopRemoteHangup)
		} else {
			c.decideRemote(EndInternalErrorBeforeAnswer, "")
		}
		c.finish()
	case dialog.SessionExpired:
		c.decideRemote(EndSessionExpired, "")
		c.finish()
	case dialog.TransportError:
		if c.answered {
			c.decideRemote(EndTransportErrorAfterAnswer, "")
		} else {
			c.decideRemote(EndTransportErrorBeforeAnswer, "")
		}
		c.finish()
	case dialog.ByeCompleted:
		c.finish()
	case dialog.Rejected:
		if !c.decided {
			c.sipFinal = ev.Code
			c.decideRemote(EndInternalErrorBeforeAnswer, "")
		}
		c.finish()
	}
}

// onAnswerUnusable ends a call answered without a usable SDP answer (the
// layer has sent BYE): failed / media_not_acceptable / system, answered
// false, sip_status null. It counts as a codec rejection, not as a final
// response (no 488 was received or sent).
func (c *call) onAnswerUnusable() {
	c.m.d.Metrics.CodecReject(string(c.cons.ID), string(c.dir))
	c.decideRemote(EndAnswerUnusable, "")
	c.finish()
}

// onEventPre1xx handles the first dialog event, before Dial has its answer.
func (c *call) onEventPre1xx(ev dialog.Event) {
	switch ev := ev.(type) {
	case dialog.Provisional:
		c.firstResponse(&ev)
	case dialog.Answered:
		// A 2xx before any 1xx counts as the first 1xx, followed at once by the answer.
		c.firstResponse(nil)
		if !c.decided {
			c.onAnswered(ev)
		}
	case dialog.Failed:
		c.countFinal(ev.Code, ev.Err)
		p := Pre1xx{Transport: TransportResponse, SIPStatus: ev.Code, Q850: ev.Q850, HasQ850: ev.Q850 != 0}
		if ev.HasRetryAfter {
			p.RetryAfter, p.HasRetryAfter = int(ev.RetryAfter/time.Second), true
		}
		c.endPre1xx(p)
	case dialog.AnswerUnusable:
		// A 2xx before any 1xx: the call exists (201), then ends at once.
		c.firstResponse(nil)
		c.onAnswerUnusable()
	case dialog.TransportError:
		c.endPre1xx(Pre1xx{Transport: TransportError})
	default:
		// Not possible before a 1xx without our CANCEL or BYE; abandon to be safe.
		c.log.Warn("unexpected dialog event before any 1xx", "event", eventName(ev))
		c.dlg.Abandon()
		c.endPre1xx(Pre1xx{Transport: TransportError})
	}
}

// replyDial answers Dial, once. replied is set here, right before the send, and nowhere
// earlier: code that panics between the two would leave Dial waiting for ever, because the
// panic handling answers only a call that has not replied.
func (c *call) replyDial(r dialResult) {
	if c.replied {
		return
	}
	c.replied = true
	c.dialReply <- r // cap 1, sent once: never blocks
}

// beginCallbacks hands the call's callback routing to the dispatcher, once.
func (c *call) beginCallbacks() {
	if c.begun {
		return
	}
	c.m.d.Callbacks.BeginCall(c.e.id, c.callbackConfig(c.req.CallbackURLs, 0))
	c.begun = true
}

// firstResponse answers Dial with the call (201) at the first 1xx or 2xx.
func (c *call) firstResponse(p *dialog.Provisional) {
	stopTimer(&c.dialTimer)
	c.beginCallbacks()
	ringing := p != nil && isRinging(p.Code)
	if ringing {
		c.sawRinging = true
		c.ringingAt = c.now()
		c.state = core.StateRinging
		c.onRinging(p.Code)
	}
	c.replyDial(dialResult{view: c.publish()})
	if ringing {
		c.emitRinging(p.Code)
	}
	if c.pending != "" {
		c.applyLocal(c.pending)
	}
}

func isRinging(code int) bool { return code == 180 || code == 183 }

func (c *call) onProvisional(p dialog.Provisional) {
	if c.answered || c.decided || c.sawRinging || !isRinging(p.Code) {
		return
	}
	c.sawRinging = true
	c.ringingAt = c.now()
	c.state = core.StateRinging
	c.onRinging(p.Code)
	c.publish()
	c.emitRinging(p.Code)
}

// onCanceled ends a call we cancelled.
func (c *call) onCanceled(ev dialog.Canceled) {
	if !ev.Crossed && ev.Code != 0 && ev.Code != 200 {
		c.sipFinal = ev.Code
		c.countFinal(ev.Code, nil)
	}
	if !c.decided {
		// Not ours: the layer only reports Canceled after Cancel.
		c.decideRemote(EndInternalErrorBeforeAnswer, "")
	}
	switch {
	case ev.Crossed && c.ending == EndConsumerDeleteBeforeAnswer:
		c.ending = EndConsumerDeleteCrossed200
	case ev.Crossed && c.ending == EndRingTimeout:
		c.ending = EndRingTimeoutCrossed200
	case !ev.Crossed && ev.Code == 0 && c.ending == EndRingTimeout:
		c.ending = EndRingTimeoutNoFinal
	}
	c.finish()
}

// onEventsClosed handles the event stream closing without a terminal event (Layer.Close).
func (c *call) onEventsClosed() {
	if !c.replied {
		c.endPre1xx(Pre1xx{Transport: TransportError})
		return
	}
	if !c.decided {
		if c.answered {
			c.decideRemote(EndInternalErrorAfterAnswer, "")
		} else {
			c.decideRemote(EndInternalErrorBeforeAnswer, "")
		}
	}
	c.finish()
}

// onInput handles control requests and timers.
func (c *call) onInput(msg any) {
	switch msg := msg.(type) {
	case timerFired:
		c.onTimer(msg.kind)
	case hangupReq:
		if c.replied && !c.decided {
			switch {
			case msg.failed:
				c.applyLocal(c.internalEnding())
			case c.answered && c.in2 != nil && c.in2.fallback:
				c.applyLocal(EndInboundFallbackConsumerDelete)
			case c.answered:
				c.applyLocal(EndConsumerDeleteAfterAnswer)
			default:
				c.applyLocal(EndConsumerDeleteBeforeAnswer)
			}
		} else if !c.replied && c.pending == "" {
			c.pending = EndConsumerDeleteBeforeAnswer
		}
		msg.reply <- c.publish()
	case recordReq:
		msg.reply <- c.startRecording()
	}
}

func (c *call) onTimer(kind timerKind) {
	switch kind {
	case timerDialResponse:
		if c.replied {
			return
		}
		c.log.Info("no response to INVITE in time; abandoning")
		c.dlg.Abandon()
		c.endPre1xx(Pre1xx{Transport: TransportNoResponse})
	case timerRing:
		switch {
		case !c.replied:
			if c.pending == "" {
				c.pending = EndRingTimeout
			}
		case !c.answered && !c.decided:
			c.applyLocal(EndRingTimeout)
		}
	case timerMaxDuration:
		if c.answered && !c.decided {
			c.applyLocal(EndMaxDuration)
		}
	case timerReconnectWindow:
		c.onReconnectWindow()
	case timerRedial:
		c.redialTimer = nil
		if c.reconnecting && !c.decided && !c.mediaStopped {
			c.dialSocket()
		}
	case timerDrain:
		switch {
		case !c.replied:
			c.pending = EndDrainUnanswered
		case c.decided:
		case c.answered:
			c.applyLocal(EndDrainAnswered)
		default:
			c.applyLocal(EndDrainUnanswered)
		}
	}
}

// localEnd is how the edge ends a call for an ending of rule 1: the Reason it sends and
// the stop frame reason.
type localEnd struct {
	cause int
	text  string
	stop  ws.StopReason
}

var localEnds = map[Ending]localEnd{
	EndConsumerDeleteBeforeAnswer:    {16, "consumer_hangup", ws.StopConsumerHangup},
	EndConsumerDeleteAfterAnswer:     {16, "consumer_hangup", ws.StopConsumerHangup},
	EndInboundFallbackConsumerDelete: {16, "consumer_hangup", ws.StopConsumerHangup},
	EndRingTimeout:                   {19, "ring_timeout", ws.StopRingTimeout},
	EndMaxDuration:                   {16, "max_duration", ws.StopMaxDuration},
	EndMediaTimeout:                  {16, "media_timeout", ws.StopMediaTimeout},
	EndStreamLost:                    {16, "stream_lost", ws.StopStreamLost},
	EndStreamUnavailable:             {16, "stream_unavailable", ws.StopStreamUnavailable},
	EndDrainAnswered:                 {41, "system_shutdown", ws.StopSystemShutdown},
	EndDrainUnanswered:               {41, "system_shutdown", ws.StopSystemShutdown},
	EndInternalErrorBeforeAnswer:     {41, "internal_error", ws.StopInternalError},
	EndInternalErrorAfterAnswer:      {41, "internal_error", ws.StopInternalError},
	EndInboundOfferFallback:          {16, "fallback_played", ws.StopFallbackPlayed},
}

// stopFor is the stop frame reason of an ending: remote_hangup or consumer_hangup for a
// hang-up, else the reason of the hangup or inbound-status callback that follows.
// system_shutdown is only the drain's (ws-stop.json), so a media adapter never takes a
// lost socket or a fault for a drain.
func stopFor(e Ending) ws.StopReason {
	res := Classify(Outcome{Ending: e})
	switch res.EndedBy {
	case core.EndedByRemote:
		return ws.StopRemoteHangup
	case core.EndedByLocal:
		return ws.StopConsumerHangup
	}
	if r := ws.StopReason(res.Reason); r.Valid() && r != ws.StopHandoff {
		return r
	}
	return ws.StopSystemShutdown
}

// applyLocal ends the call the edge's way: CANCEL before answer, BYE after. The outcome is
// decided now (rule 1); the call finishes when the dialog reports the end.
func (c *call) applyLocal(e Ending) {
	if c.decided {
		return
	}
	if c.in2 != nil && !c.answered && !c.in2.accepted {
		stopTimer(&c.maxTimer)
		c.rejectLocal(e)
		return
	}
	le := localEnds[e]
	reason := sip.Q850Reason(le.cause, le.text)
	c.decided, c.ending, c.stop = true, e, le.stop
	c.endedAt = c.now()
	c.state = core.StateEnding
	stopTimer(&c.ringTimer)
	stopTimer(&c.maxTimer)
	if c.answered || c.in2 != nil {
		c.stopMedia()
		if err := c.dlg.Bye(reason); err != nil {
			// The dialog is ending on its own; its terminal event follows.
			c.log.Debug("BYE not sent", "error", err)
		} else {
			c.event("sip.bye.sent", attribute.String(attrEnding, string(e)))
		}
	} else {
		c.cancelled = true
		c.stopMedia()
		c.dlg.Cancel(reason)
		c.event("sip.cancel.sent", attribute.String(attrEnding, string(e)))
	}
	c.log.Info("ending call", "ending", string(e))
	c.publish()
}

// decideRemote records an ending reported by the dialog (or its absence), unless one was
// already decided. stop is the stop frame reason for a hang-up (remote_hangup); empty
// or system_shutdown means the ending's own reason (stopFor).
func (c *call) decideRemote(e Ending, stop ws.StopReason) {
	if c.decided {
		return
	}
	if stop == "" || stop == ws.StopSystemShutdown {
		stop = stopFor(e)
	}
	c.decided, c.ending, c.stop = true, e, stop
	c.endedAt = c.now()
}

func (c *call) now() time.Time { return c.m.clock.Now() }

func eventName(ev dialog.Event) string {
	switch ev.(type) {
	case dialog.Provisional:
		return "provisional"
	case dialog.Answered:
		return "answered"
	case dialog.Failed:
		return "failed"
	case dialog.AnswerUnusable:
		return "answer_unusable"
	case dialog.Canceled:
		return "cancelled"
	case dialog.RemoteBye:
		return "remote_bye"
	case dialog.MediaUpdate:
		return "media_update"
	case dialog.SessionExpired:
		return "session_expired"
	case dialog.TransportError:
		return "transport_error"
	case dialog.ByeCompleted:
		return "bye_completed"
	}
	return "unknown"
}
