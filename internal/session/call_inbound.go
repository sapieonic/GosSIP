package session

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"time"

	siplib "github.com/emiago/sipgo/sip"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/clips"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/dids"
	"github.com/sapieonic/gossip/internal/limits"
	"github.com/sapieonic/gossip/internal/rtp"
	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/telemetry/adapters"
	"github.com/sapieonic/gossip/internal/trunks"
	"github.com/sapieonic/gossip/internal/urlpolicy"
)

// InboundRoute is where an inbound INVITE goes, as decided by the router (internal/inbound):
// the DID (and so the owning consumer), the trunk it arrived on, and the parties.
type InboundRoute struct {
	DID   dids.DID
	Trunk trunks.Target
	// To is the called number (E.164 when it could be normalised); From the caller, or
	// "anonymous".
	To, From string
}

// inboundState is the inbound part of a call actor.
type inboundState struct {
	dlg   InboundDialog
	route InboundRoute
	// lease counts the call against the unconfirmed inbound caps until the caller's
	// ACK (ADR 0038).
	lease limits.InboundLease

	offers       chan offerResult // cap 1
	offerPending bool
	offerAt      time.Time // the offer's first send
	ans          *callbacks.OfferAnswer
	stats        callbacks.OfferStats

	accepted bool // our 200 is out
	fallback bool // playing the DID's fallback clip instead of streaming
	frames   []rtp.Frame
	playing  <-chan struct{}
}

type offerResult struct {
	ans   callbacks.OfferAnswer
	stats callbacks.OfferStats
	err   error
}

var partyPattern = regexp.MustCompile(`^[0-9A-Za-z+*#._-]{1,64}$`)

// PartyNumber returns user as a contract PartyNumber: E.164 when the trunk's number format
// can normalise it, the raw user part when it is a valid party string, else "anonymous".
func PartyNumber(user string, t trunks.Target) string {
	if n, ok := t.ParseNumber(user); ok {
		return n
	}
	if partyPattern.MatchString(user) {
		return user
	}
	return "anonymous"
}

// AcceptInbound takes over an inbound INVITE routed to a DID (phase 3). It refuses with
// 503 (Retry-After) while draining or when the channel lease (channels, and the inbound
// call rate and unconfirmed-call caps of ADR 0038) or RTP ports cannot be had;
// otherwise the call is created (GET shows it in state offering), the signed inbound offer
// is posted to the owning consumer within OfferBudget of the INVITE, and the consumer's
// answer decides: stream (180, 200 with our SDP, then at the ACK the media socket and
// bridge as for outbound calls), reject (its SIP status), or, with no valid answer in
// time, the DID's fallback clip (answer, play, BYE) or 480. The call ends with exactly
// one inbound-status callback. AcceptInbound does not block on the network.
func (m *Manager) AcceptInbound(d InboundDialog, r InboundRoute) {
	c := r.DID.Consumer
	cons, ok := m.cfg.Consumers[c]
	if !ok || m.d.Offers == nil {
		m.log.Error("inbound call for an unknown consumer or without an offer client", "consumer", string(c))
		_ = d.Reject(480, sip.Reason{})
		return
	}
	// Refusals here count in sip_invites_total like the router's own (no_trunk, ...).
	// Each refusal also gets a short root sip.invite span (ADR 0034).
	var result string
	refused := func(res string) {
		result = res
		m.d.Metrics.Invite(string(c), string(core.DirectionInbound), r.DID.TrunkID, res)
	}
	// reject sends a final response to the trunk and counts it (direction inbound).
	reject := func(code int, extra ...siplib.Header) {
		RefusalSpan(m.tracer, string(c), r.DID.TrunkID, result, code, func() string { return r.DID.Number })
		if err := d.Reject(code, sip.Reason{}, extra...); err == nil {
			m.d.Metrics.FinalResponse(string(c), string(core.DirectionInbound), r.DID.TrunkID, code)
		}
	}
	if m.Draining() {
		refused("draining")
		reject(503, m.retryAfter())
		return
	}
	lease, err := m.d.Limits.AcquireInbound(c, r.Trunk.Limits())
	if err != nil {
		adapters.LimitRefusal(m.d.Metrics, c, err)
		var q *limits.QuotaError
		if errors.As(err, &q) {
			refused("quota_exceeded")
		} else {
			refused("capacity_exceeded")
		}
		m.log.Info("inbound call refused by limits", "consumer", string(c), "error", err)
		reject(503, retryAfterHeader(1))
		return
	}
	// Until the call's actor runs, AcceptInbound owns the lease and the port pair: a panic
	// before then (contained by the router, which answers 500) must release them, or a
	// crafted INVITE that trips a bug here at line rate would use up the channel pool and
	// the inbound unconfirmed-call cap (review D5, ADR 0042).
	var (
		stream     MediaStream
		cl         *call
		registered bool
		owned      bool
	)
	defer func() {
		if owned { // guard:M55 a panic before the actor owns them releases the lease and ports
			return
		}
		switch {
		case cl != nil:
			cl.releaseResources("internal_error")
			if registered {
				m.retire(cl.e)
			}
		default:
			if stream != nil {
				_ = stream.Close()
			}
			lease.Release()
		}
	}()
	stream, err = m.d.Streams.Allocate()
	if err != nil {
		owned = true // nothing to hand over: released here
		lease.Release()
		refused("capacity_exceeded")
		if l, ok := resourceLimit(err); ok {
			m.d.Metrics.LimitRefusal(string(c), string(l))
			m.log.Warn("inbound call refused: out of resources", "consumer", string(c), "limit", string(l), "error", err)
		} else {
			m.log.Error("inbound call: allocating RTP ports", "error", err)
		}
		reject(503, retryAfterHeader(1))
		return
	}
	cl = m.newCall(context.Background(), core.DirectionInbound, cons, DialRequest{To: r.To, From: r.From, TrunkID: r.DID.TrunkID}, r.Trunk, lease, stream)
	cl.did = r.DID.Number
	if cl.spanRec {
		cl.span.SetAttributes(attribute.String(attrDIDMasked, telemetry.MaskE164(cl.did)))
	}
	cl.state = core.StateOffering
	cl.replied = true
	cl.setSIPCallID(d.Info().CallID)
	cl.dlg = inboundDialog{d: d, rejected: func(code int) { cl.countFinal(code, nil) }}
	cl.in2 = &inboundState{dlg: d, route: r, lease: lease, offers: make(chan offerResult, 1)}
	cl.e.view = cl.snapshot()
	if err := m.register(cl.e); err != nil {
		owned = true // released here
		cl.releaseResources("draining")
		refused("draining")
		reject(503, m.retryAfter())
		return
	}
	registered = true
	cl.startInvite(trace.SpanKindServer)
	cl.event("sip.invite.sent")
	m.d.Metrics.CallsActive(string(c), string(core.DirectionInbound), 1)
	owned = true // the actor owns the lease, the ports and the registry entry from here
	go cl.run()
}

func retryAfterHeader(s int) siplib.Header {
	return siplib.NewHeader("Retry-After", strconv.Itoa(max(s, 1)))
}

func (m *Manager) retryAfter() siplib.Header {
	return retryAfterHeader(secondsCeil(m.cfg.DrainRetryAfter))
}

// inboundDialog adapts an InboundDialog to the Dialog the actor uses after answer.
// rejected (optional) counts a final response sent by Cancel or Abandon.
type inboundDialog struct {
	d        InboundDialog
	rejected func(code int)
}

func (i inboundDialog) Events() <-chan dialog.Event { return i.d.Events() }
func (i inboundDialog) Bye(r sip.Reason) error      { return i.d.Bye(r) }
func (i inboundDialog) Cancel(r sip.Reason)         { i.reject(r) }
func (i inboundDialog) Abandon()                    { i.reject(sip.Reason{}) }

func (i inboundDialog) reject(r sip.Reason) {
	if err := i.d.Reject(480, r); err == nil && i.rejected != nil {
		i.rejected(480)
	}
}

// offerResults and playDone are nil channels for outbound calls.
func (c *call) offerResults() <-chan offerResult {
	if c.in2 == nil {
		return nil
	}
	return c.in2.offers
}

func (c *call) playDone() <-chan struct{} {
	if c.in2 == nil {
		return nil
	}
	return c.in2.playing
}

func (c *call) didPtr() *string {
	if c.did == "" {
		return nil
	}
	d := c.did
	return &d
}

// startOffer posts the inbound offer in the background; the result arrives on in2.offers.
func (c *call) startOffer() {
	in := c.in2
	// The offer is sequence 1; inbound-status follows as 2.
	c.m.d.Callbacks.BeginCall(c.e.id, c.callbackConfig(callbacks.CallbackURLs{}, 2))
	c.emitted = 1
	in.offerAt = c.now()
	url := in.route.DID.OfferURL
	if url == "" {
		url = c.cons.InboundOfferURL
	}
	deadline := c.createdAt.Add(c.m.cfg.OfferBudget)
	ev := &callbacks.InboundOffer{
		Envelope:        callbacks.Envelope{CallID: c.e.id, Consumer: c.cons.ID, OccurredAt: callbacks.At(c.now())},
		DID:             c.did,
		Leg:             c.leg(),
		OfferDeadlineAt: callbacks.At(deadline),
	}
	budget := max(deadline.Sub(c.now()), time.Millisecond)
	ctx, cancel := context.WithTimeout(c.mediaCtx, budget)
	consumer := callbacks.Consumer{ID: c.cons.ID, CallbackSecrets: c.cons.Secrets}
	offers, out := c.m.d.Offers, in.offers
	in.offerPending = true
	if url == "" {
		cancel()
		out <- offerResult{err: &callbacks.OfferError{Kind: callbacks.OfferBadRequest, Err: errors.New("no inbound offer URL")}}
		return
	}
	go func() {
		defer cancel()
		defer recoverInto(core.ComponentInbound, func(err error) { out <- offerResult{err: err} })
		ans, st, err := offers.Offer(ctx, consumer, url, ev)
		out <- offerResult{ans: ans, stats: st, err: err}
	}()
}

// onOffer acts on the consumer's answer (or its absence).
func (c *call) onOffer(r offerResult) {
	in := c.in2
	in.stats = r.stats
	if c.decided {
		return // the caller cancelled, or the edge ended the call meanwhile
	}
	if c.endOnPanic(r.err) {
		return
	}
	defer func() {
		// After the answer's own checks: an answer the edge refuses is invalid.
		c.m.d.Metrics.InboundOffer(c.spanCtx, string(c.cons.ID), offerOutcome(r.err), max(c.now().Sub(in.offerAt), 0))
	}()
	if r.err == nil && r.ans.Action == callbacks.ActionStream &&
		(c.m.d.URLs == nil || !c.m.d.URLs.Allowed(c.cons.ID, r.ans.StreamURL, urlpolicy.WebSocket)) {
		c.log.Warn("inbound offer answer: stream_url outside the allowed prefixes", "url", urlpolicy.Redact(r.ans.StreamURL))
		r.err = &callbacks.OfferError{Kind: callbacks.OfferInvalidAnswer, HTTPStatus: r.stats.HTTPStatus, Err: errors.New("stream_url not allowed")}
	}
	if r.err == nil {
		if bad, ok := c.disallowedCallbackURL(r.ans.CallbackURLs); !ok {
			c.log.Warn("inbound offer answer: callback_urls entry outside the allowed prefixes", "url", urlpolicy.Redact(bad))
			r.err = &callbacks.OfferError{Kind: callbacks.OfferInvalidAnswer, HTTPStatus: r.stats.HTTPStatus, Err: errors.New("callback_urls not allowed")}
		}
	}
	if r.err == nil && r.ans.Action == callbacks.ActionStream && r.ans.Record && !c.canRecord() {
		// As for a dial with record:true (400 no_recording_bucket): the answer is invalid.
		c.log.Warn("inbound offer answer asks to record but the consumer has no recording bucket")
		r.err = &callbacks.OfferError{Kind: callbacks.OfferInvalidAnswer, HTTPStatus: r.stats.HTTPStatus, Err: errors.New("record without a recording bucket")}
	}
	if r.err != nil {
		c.log.Info("no valid answer to the inbound offer", "error", redactErr(r.err))
		c.offerFailed(r.err)
		return
	}
	ans := r.ans
	in.ans = &ans
	c.req.ClientRef = ans.ClientRef
	if ans.Action == callbacks.ActionReject {
		c.rejectWith(EndInboundConsumerReject, ans.SIPStatus)
		return
	}
	c.streamInbound(ans)
}

// disallowedCallbackURL checks every non-empty callback_urls entry of an offer answer
// against the consumer's URL allowlist (ADR 0022). It returns the first entry that is not
// allowed and false, or "" and true when all are allowed.
func (c *call) disallowedCallbackURL(u callbacks.CallbackURLs) (string, bool) {
	for _, raw := range []string{u.Default, u.Ringing, u.Answer, u.Hangup, u.Recording, u.InboundStatus} {
		if raw == "" {
			continue
		}
		if c.m.d.URLs == nil || !c.m.d.URLs.Allowed(c.cons.ID, raw, urlpolicy.HTTP) {
			return raw, false
		}
	}
	return "", true
}

// offerFailed falls back: the DID's clip if there is one, else 480.
func (c *call) offerFailed(err error) {
	c.m.d.Metrics.OfferTimeout(string(c.cons.ID))
	in := c.in2
	if id := in.route.DID.FallbackClipID; id != "" && c.m.d.Clips != nil {
		if frames, ok := c.m.d.Clips.Frames(id); ok {
			in.fallback, in.frames = true, frames
			c.acceptInbound()
			return
		}
		c.log.Error("fallback clip not loaded", "clip_id", id)
	}
	e := EndInboundOfferTimeout
	var oe *callbacks.OfferError
	if errors.As(err, &oe) && (oe.Kind == callbacks.OfferHTTPStatus || oe.Kind == callbacks.OfferInvalidAnswer) {
		e = EndInboundOfferInvalidAnswer
	}
	c.rejectWith(e, 480)
}

// streamInbound applies a stream answer: 180, then 200 with our SDP.
func (c *call) streamInbound(ans callbacks.OfferAnswer) {
	c.req.StreamURL = ans.StreamURL
	c.req.StreamParams = ans.StreamParams
	c.req.CallbackURLs = ans.CallbackURLs
	if ans.MaxDurationS > 0 {
		c.maxDuration = time.Duration(ans.MaxDurationS) * time.Second
	}
	c.m.d.Callbacks.BeginCall(c.e.id, c.callbackConfig(ans.CallbackURLs, 0))
	if ans.Record { // checked by onOffer: the consumer can record
		c.recordAsked = true
		c.recView = &RecordingView{CallID: c.e.id, Status: RecordingRequested, RequestedAt: c.now()}
	}
	if err := c.in2.dlg.Ringing(); err == nil {
		c.ringingAt = c.now()
		c.inviteProvisional(180)
		c.onRinging(180)
	}
	c.acceptInbound()
}

// acceptInbound sends our 200; the call is answered at the caller's ACK (Answered).
func (c *call) acceptInbound() {
	local := c.stream.LocalAddr()
	sess := sdp.NewSession(netipAddrPort(c.m.cfg.ExternalIP, local.Port()), 0)
	_, err := c.in2.dlg.Accept(sess, sdpCodecs(c.target.Codecs))
	switch {
	case err == nil:
		c.in2.accepted = true
		c.countFinal(200, nil)
		c.onAnswerSent()
		c.journalDialog(c.in2.dlg.Record())
		c.publish()
	case errors.Is(err, sdp.ErrNoG711):
		c.rejectWith(EndInboundCodecReject, 488) // counts the 488 (and the codec reject) once
	case errors.Is(err, sdp.ErrMalformed):
		c.rejectWith(EndInboundCodecReject, 400)
	case errors.Is(err, dialog.ErrTerminated):
		// The caller cancelled first; Canceled{ByCaller} follows.
	default:
		c.log.Error("accepting inbound call", "error", err)
		c.rejectWith(EndInternalErrorBeforeAnswer, 500)
	}
}

// rejectWith ends an unanswered inbound call with a final response.
func (c *call) rejectWith(e Ending, code int) {
	if c.decided {
		return
	}
	c.decided, c.ending = true, e
	c.endedAt = c.now()
	c.sipFinal = code
	c.state = core.StateEnding
	c.stopMedia()
	var extra []siplib.Header
	if code == 503 {
		extra = append(extra, c.m.retryAfter())
	}
	if err := c.in2.dlg.Reject(code, sip.Reason{}, extra...); err != nil {
		c.log.Debug("reject not sent", "error", err)
	}
	c.endInvite(code, 0, "")
	c.countFinal(code, nil)
	c.publish()
}

// rejectLocal is applyLocal for an inbound call that has no final response yet.
func (c *call) rejectLocal(e Ending) {
	switch e {
	case EndConsumerDeleteBeforeAnswer:
		c.rejectWith(EndInboundConsumerReject, callbacks.DefaultRejectStatus)
	case EndDrainUnanswered:
		c.rejectWith(EndDrainUnanswered, 503)
	case EndInternalErrorBeforeAnswer:
		c.rejectWith(EndInternalErrorBeforeAnswer, 500)
	default:
		c.rejectWith(e, 480)
	}
}

// onCallerCancel ends a call the caller cancelled before our final response. It beats
// whatever the edge had decided (PA-14): the caller got 487.
func (c *call) onCallerCancel(ev dialog.Canceled) {
	c.decided, c.ending = true, EndInboundCallerCancel
	c.event("sip.cancel.received")
	if c.endedAt.IsZero() {
		c.endedAt = c.now()
	}
	c.sipFinal, c.q850 = ev.Code, ev.Q850
	if c.sipFinal == 0 {
		c.sipFinal = 487
	}
	c.finish()
}

// startFallback plays the clip once at the caller's ACK; the call ends when it is done.
func (c *call) startFallback() {
	p := clips.NewPlayer(c.in2.frames)
	c.stream.SetSource(p)
	c.stream.Start()
	c.event("rtp.started")
	c.in2.playing = p.Done()
	c.publish()
}
