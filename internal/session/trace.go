package session

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/ws"
)

// Call tracing (ADR 0034, docs/telemetry-design.md §2). Each call has one `call` span from
// its start to its teardown, a short `sip.invite` child around the INVITE transaction, and
// events for its milestones. Span attribute keys are the log field names; numbers appear
// only masked (ADR 0036). Nothing here runs per RTP packet: the bridge reports the first
// frame of each direction once (media.BridgeConfig.OnFirstFrame). When the span is not
// recording (not sampled, or tracing off) attributes and events are not built.

// Span names (a closed set).
const (
	spanCall          = "call"
	spanInvite        = "sip.invite"
	spanFinalise      = "recording.finalise"
	spanRecover       = "call.recover"
	maxProvisionalEvs = 8 // distinct 1xx codes recorded on sip.invite
)

// Span and event attribute keys (the log field names).
const (
	attrCallID       = "call_id"
	attrSIPCallID    = "sip_call_id"
	attrConsumer     = "consumer"
	attrTrunkID      = "trunk_id"
	attrDirection    = "direction"
	attrToMasked     = "to_masked"
	attrFromMasked   = "from_masked"
	attrDIDMasked    = "did_masked"
	attrSIPStatus    = "sip_status"
	attrQ850         = "q850"
	attrTransport    = "transport"
	attrStatus       = "status"
	attrReason       = "reason"
	attrEnding       = "ending"
	attrStreamID     = "stream_id"
	attrReconnects   = "reconnects"
	attrResult       = "result"
	attrPDD          = "pdd_ms"
	attrAnswerDelay  = "answer_delay_ms"
	attrFirstAudio   = "first_audio_ms"
	attrPacketsIn    = "rtp_packets_in"
	attrPacketsOut   = "rtp_packets_out"
	attrLossRatio    = "rtp_loss_ratio"
	attrMaxJitter    = "rtp_max_jitter_ms"
	attrWSLosses     = "media_ws_losses"
	attrWSReconnects = "media_ws_reconnects"
)

// startTrace starts the call's span: an INTERNAL child of ctx (the control API request) for
// an outbound call, a SERVER root for an inbound one. The call's loggers carry its trace
// id from here on, sampled or not, and every child (the INVITE, the media socket, the
// offer, callbacks, the recording) and every exemplar takes c.spanCtx.
func (c *call) startTrace(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	opts := []trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindInternal)}
	if c.dir == core.DirectionInbound {
		ctx = context.Background()
		opts = []trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindServer), trace.WithNewRoot()}
	}
	_, c.span = c.m.tracer.Start(ctx, spanCall, opts...)
	c.spanRec = c.span.IsRecording()
	c.spanCtx = trace.ContextWithSpan(context.Background(), c.span)
	if c.spanRec {
		c.span.SetAttributes(
			attribute.String(attrCallID, c.e.id),
			attribute.String(attrConsumer, string(c.cons.ID)),
			attribute.String(attrTrunkID, c.req.TrunkID),
			attribute.String(attrDirection, string(c.dir)),
			// guard:M32 — to_masked and from_masked: only masked numbers reach the span
			attribute.String(attrToMasked, telemetry.MaskE164(c.req.To)),
			attribute.String(attrFromMasked, telemetry.MaskE164(c.req.From)),
		)
	}
	c.logBase = telemetry.LoggerWithSpan(c.logBase, c.span.SpanContext())
	c.log = telemetry.LoggerWithSpan(c.log, c.span.SpanContext())
}

// maxSpanCallID bounds the sip_call_id span attribute, in bytes.
const maxSpanCallID = 64

// spanCallID is the sip_call_id of a span (ADR 0036 item 5 as amended by ADR 0040).
//
// Outbound, the Call-ID is ours (<ulid>@<external IP>): the span gets its local part, the
// text before the first '@', at most 64 bytes of valid, printable UTF-8 (anything else
// becomes '?'), which is enough to find the dialog in sngrep (docs/operations.md §13.3).
//
// Inbound, the Call-ID is the trunk's: untrusted text that carriers build from the calling
// number or their own address, with or without an '@'. No part of it goes on the span: the
// span gets callIDFingerprint instead. So does an outbound local part that holds a run of
// seven digits (rare in a ULID), so that no sip_call_id ever looks like a number. Log lines
// and the call view keep the full Call-ID; the span's trace id joins them.
func spanCallID(id string, dir core.Direction) string {
	if dir == core.DirectionInbound { // guard:M49 — no trunk Call-ID text on a span
		return callIDFingerprint(id)
	}
	local, _, _ := strings.Cut(id, "@")
	var b strings.Builder
	digits := 0
	for _, r := range local {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			r = '?'
		}
		if b.Len()+utf8.RuneLen(r) > maxSpanCallID {
			break
		}
		if r >= '0' && r <= '9' {
			digits++
			if digits >= 7 {
				return callIDFingerprint(id)
			}
		} else {
			digits = 0
		}
		b.WriteRune(r)
	}
	return b.String()
}

// spanCallIDKey keys callIDFingerprint. It is new at every start, so a fingerprint
// cannot be computed from a guessed Call-ID outside this process, nor joined across
// restarts or replicas.
var spanCallIDKey = func() []byte {
	k := make([]byte, 32)
	_, _ = rand.Read(k) // crypto/rand.Read never fails (Go 1.24+)
	return k
}()

// callIDFingerprint is "h-" and 16 letters a-p: 64 bits of HMAC-SHA256 of id under
// spanCallIDKey, written without digits so it can never look like a number or an address.
// The same Call-ID gives the same value for the life of the process.
func callIDFingerprint(id string) string {
	m := hmac.New(sha256.New, spanCallIDKey)
	m.Write([]byte(id))
	sum := m.Sum(nil)
	b := make([]byte, 0, 18)
	b = append(b, 'h', '-')
	for _, c := range sum[:8] {
		b = append(b, 'a'+c>>4, 'a'+c&0x0f)
	}
	return string(b)
}

// event adds a milestone to the call span.
func (c *call) event(name string, attrs ...attribute.KeyValue) {
	if c.spanRec {
		c.span.AddEvent(name, trace.WithAttributes(attrs...))
	}
}

// traceParent is the call span's traceparent, stored with the journal entry and the
// recording so their later spans continue the call's trace.
func (c *call) traceParent() string { return telemetry.FormatTraceParent(c.span.SpanContext()) }

// callbackConfig is the dispatcher's configuration of the call's callbacks, parented on
// the call span.
func (c *call) callbackConfig(urls callbacks.CallbackURLs, next int64) callbacks.CallConfig {
	return callbacks.CallConfig{URLs: urls, NextSequence: next, Trace: c.span.SpanContext()}
}

// startInvite starts the sip.invite span: CLIENT around our INVITE (outbound), SERVER
// around the caller's (inbound).
func (c *call) startInvite(kind trace.SpanKind) {
	_, s := c.m.tracer.Start(c.spanCtx, spanInvite, trace.WithSpanKind(kind))
	c.inviteSpan = s
	if s.IsRecording() {
		s.SetAttributes(attribute.String(attrSIPCallID, c.spanSIPCallID), attribute.String(attrTransport, string(c.target.Transport)))
	}
}

// onChallenge returns the dialog layer's challenge hook for the current sip.invite span
// (nil when it does not record). It runs on the layer's goroutine; span methods are safe
// for concurrent use.
func (c *call) onChallenge() func(code int) {
	s := c.inviteSpan
	if s == nil || !s.IsRecording() {
		return nil
	}
	return func(code int) { s.AddEvent("sip.challenge", trace.WithAttributes(attribute.Int(attrSIPStatus, code))) }
}

// inviteProvisional records a distinct 1xx on the sip.invite span (at most 8).
func (c *call) inviteProvisional(code int) {
	if c.inviteSpan == nil || !c.inviteSpan.IsRecording() || len(c.provisionals) >= maxProvisionalEvs {
		return
	}
	for _, p := range c.provisionals {
		if p == code {
			return
		}
	}
	c.provisionals = append(c.provisionals, code)
	c.inviteSpan.AddEvent("sip.provisional", trace.WithAttributes(attribute.Int(attrSIPStatus, code)))
}

// endInvite ends the sip.invite span with the final response (code 0: none) and, for an
// INVITE that got none (transport error, no response), failure as its error status. It
// does nothing once the span has ended.
func (c *call) endInvite(code, q850 int, failure string) {
	s := c.inviteSpan
	if s == nil {
		return
	}
	c.inviteSpan = nil
	if s.IsRecording() {
		if code != 0 {
			attrs := []attribute.KeyValue{attribute.Int(attrSIPStatus, code)}
			if q850 != 0 {
				attrs = append(attrs, attribute.Int(attrQ850, q850))
			}
			s.AddEvent("sip.final", trace.WithAttributes(attrs...))
			s.SetAttributes(attrs...)
		}
		if failure != "" {
			s.SetStatus(codes.Error, failure)
		}
	}
	s.End()
}

// inviteEvent follows the sip.invite span through the dialog events: each distinct 1xx
// (outbound), and the event that completes the INVITE transaction ends it.
func (c *call) inviteEvent(ev dialog.Event) {
	if c.inviteSpan == nil {
		return
	}
	switch ev := ev.(type) {
	case dialog.Provisional:
		c.inviteProvisional(ev.Code)
	case dialog.Answered, dialog.AnswerUnusable:
		// Outbound: the 2xx, ACKed by the layer. Inbound: the caller's ACK of our 200.
		c.endInvite(200, 0, "")
	case dialog.Failed:
		c.endInvite(ev.Code, ev.Q850, "")
	case dialog.Canceled:
		code := ev.Code
		if ev.ByCaller && code == 0 {
			code = 487
		}
		c.endInvite(code, ev.Q850, "")
	case dialog.TransportError:
		c.endInvite(0, 0, "transport_error")
	}
}

// onRinging records the first 180/183: the event and, outbound, the post-dial delay.
func (c *call) onRinging(code int) {
	c.event("sip.ringing", attribute.Int(attrSIPStatus, code))
	if c.dir == core.DirectionOutbound {
		c.pdd = c.ringingAt.Sub(c.createdAt)
		c.hasPDD = true
		c.m.d.Metrics.PostDialDelay(c.spanCtx, string(c.cons.ID), c.req.TrunkID, c.pdd)
	}
}

// onAnswerSent records the answer: outbound the trunk's 2xx, inbound our 200.
func (c *call) onAnswerSent() {
	c.answerDelay = c.now().Sub(c.createdAt)
	c.hasAnswerDelay = true
	c.event("sip.answered")
	c.m.d.Metrics.AnswerDelay(c.spanCtx, string(c.cons.ID), string(c.dir), c.req.TrunkID, c.answerDelay)
}

// firstFrameHook is the bridge's OnFirstFrame: the first trunk audio frame on the
// consumer's socket (rtp.first_in, sip_setup_to_first_audio_seconds) and the first
// consumer audio frame queued for the trunk, which the RTP pacer sends on its next 20 ms
// ticks (rtp.first_out; rtp.started marks the pacer starting, sending silence until then;
// ADR 0034 item 4). It runs on the bridge's goroutine and so touches only what it captured
// here and the call's atomic first-audio time.
func (c *call) firstFrameHook() func(direction string) {
	span, rec, ctx := c.span, c.spanRec, c.spanCtx
	clock, metrics, created := c.m.clock, c.m.d.Metrics, c.createdAt
	cons, dir, trunk := string(c.cons.ID), string(c.dir), c.req.TrunkID
	first := &c.firstAudio
	return func(direction string) {
		switch direction {
		case telemetry.DirectionToConsumer:
			d := max(clock.Now().Sub(created), 0)
			first.Store(int64(d) + 1)
			metrics.SetupToFirstAudio(ctx, cons, dir, trunk, d)
			if rec {
				span.AddEvent("rtp.first_in")
			}
		case telemetry.DirectionToTrunk:
			if rec {
				span.AddEvent("rtp.first_out")
			}
		}
	}
}

// onSocketLost counts a media socket lost mid-call (media_ws.lost).
func (c *call) onSocketLost(err error) {
	c.wsLosses++
	if c.spanRec {
		c.event("media_ws.lost", attribute.String(attrReason, lossReason(err)))
	}
}

// lossReason is a bounded name for why a media socket was lost.
func lossReason(err error) string {
	switch {
	case errors.Is(err, ws.ErrPeerClosed):
		return "peer_closed"
	case errors.Is(err, ws.ErrPingTimeout):
		return "ping_timeout"
	case errors.Is(err, ws.ErrWriteFailed):
		return "write_failed"
	case errors.Is(err, ws.ErrControlOverflow):
		return "control_overflow"
	case errors.Is(err, ws.ErrStopped), errors.Is(err, ws.ErrClosed):
		return "closed"
	}
	return "error"
}

// recordSocketDial records the outcome of a media socket dial (reconnects included).
func (c *call) recordSocketDial(r socketResult) {
	if c.decided || c.mediaStopped {
		return // cancelled by the call's end: not a connect time
	}
	c.m.d.Metrics.MediaWSConnect(c.spanCtx, string(c.cons.ID), r.err == nil, max(c.now().Sub(c.socketDialAt), 0))
}

// offerOutcome is the outcome label of an offer result: callbacks.OfferOutcome, and a
// context deadline that ended the offer without an *OfferError is a timeout.
func offerOutcome(err error) string {
	o, _ := callbacks.OfferOutcome(err)
	if o == telemetry.OfferError && errors.Is(err, context.DeadlineExceeded) {
		return telemetry.OfferTimeout
	}
	return o
}

// mediaSummary is the call's media quality from the RTP stream's final counters.
func (c *call) mediaSummary() telemetry.CallMediaSummary {
	st := c.rtpFinal
	lost := max(st.Lost, 0)
	s := telemetry.CallMediaSummary{Expected: int64(st.PacketsIn) + lost, Lost: lost, WSLosses: c.wsLosses} //nolint:gosec // packet counts fit
	// The largest jitter sample the call's reporter saw; closeMedia reported the final
	// counters to it first. A direct call on *adapters.RTPReporter, checked at compile time.
	s.MaxJitter = c.rtpReport.MaxJitter()
	return s
}

// endFields are the measurements added to the `call ended` line and the call span.
func (c *call) endFields(ms telemetry.CallMediaSummary) []slog.Attr {
	out := make([]slog.Attr, 0, 9)
	if c.hasPDD {
		out = append(out, slog.Int64(attrPDD, c.pdd.Milliseconds()))
	}
	if c.hasAnswerDelay {
		out = append(out, slog.Int64(attrAnswerDelay, c.answerDelay.Milliseconds()))
	}
	if fa := c.firstAudio.Load(); fa > 0 {
		out = append(out, slog.Int64(attrFirstAudio, time.Duration(fa-1).Milliseconds()))
	}
	out = append(out,
		slog.Uint64(attrPacketsIn, c.rtpFinal.PacketsIn),
		slog.Uint64(attrPacketsOut, c.rtpFinal.PacketsOut))
	if ms.Expected > 0 {
		out = append(out, slog.Float64(attrLossRatio, float64(min(ms.Lost, ms.Expected))/float64(ms.Expected)))
	}
	if ms.MaxJitter > 0 {
		out = append(out, slog.Float64(attrMaxJitter, float64(ms.MaxJitter)/float64(time.Millisecond)))
	}
	out = append(out, slog.Int(attrWSLosses, c.wsLosses), slog.Int(attrWSReconnects, c.reconnects))
	return out
}

// endTrace ends the call span with the outcome (docs/telemetry-design.md §2.3) and ends
// a sip.invite span still open. v is the call's final view (publishFinal) and fields its
// measurements (endFields).
func (c *call) endTrace(v CallView, fields []slog.Attr) {
	c.endInvite(c.sipFinal, c.q850, "")
	if c.spanRec {
		res := c.result
		c.span.AddEvent("call.ended", trace.WithAttributes(
			attribute.String(attrStatus, string(res.Status)), attribute.String(attrReason, string(res.Reason))))
		ring, _ := v.RingMS()
		talk, _ := v.TalkMS()
		attrs := make([]attribute.KeyValue, 0, 24)
		attrs = append(attrs,
			attribute.String(attrStatus, string(res.Status)),
			attribute.String(attrReason, string(res.Reason)),
			attribute.String("ended_by", string(res.EndedBy)),
			attribute.Bool("answered", res.Answered),
			attribute.String(attrEnding, string(c.ending)),
			attribute.Int(attrSIPStatus, c.sipFinal),
			attribute.Int(attrQ850, c.q850),
			attribute.Int64("ring_ms", ring),
			attribute.Int64("talk_ms", talk),
			attribute.String("codec", c.codec),
			attribute.Bool("recording", c.recItem != nil),
		)
		for _, f := range fields {
			attrs = append(attrs, slogToAttr(f))
		}
		if c.pre1xx != nil {
			attrs = append(attrs,
				attribute.String("code", string(Pre1xxError(*c.pre1xx).Code)),
				attribute.String(attrTransport, string(c.pre1xx.Transport)))
		}
		c.span.SetAttributes(attrs...)
		if res.Status == core.StatusFailed || res.Reason == core.ReasonInternalError {
			c.span.SetStatus(codes.Error, string(res.Reason))
		}
	}
	c.span.End()
}

// finaliseSpan ends the recording.finalise span once the recorder has completed its file:
// in the background when the recorder can be waited for (*recording.Recorder), else now.
func (c *call) finaliseSpan(span trace.Span, rec Recorder, it recording.SpoolItem, err error) {
	end := func(it recording.SpoolItem, err error) {
		if span.IsRecording() {
			span.SetAttributes(
				attribute.Int64("bytes", it.SizeBytes),
				attribute.Int64("duration_ms", it.DurationMS),
				attribute.Bool("truncated", it.Truncated))
			if err != nil {
				span.SetStatus(codes.Error, "recording not completed")
			}
		}
		span.End()
	}
	w, ok := rec.(interface {
		Wait() (recording.SpoolItem, error)
	})
	if err != nil || !ok {
		end(it, err)
		return
	}
	c.m.goBG(func() { end(w.Wait()) })
}

// slogToAttr converts one of endFields' attributes.
func slogToAttr(a slog.Attr) attribute.KeyValue {
	v := a.Value
	switch v.Kind() {
	case slog.KindInt64:
		return attribute.Int64(a.Key, v.Int64())
	case slog.KindUint64:
		return attribute.Int64(a.Key, int64(v.Uint64())) //nolint:gosec // packet counts fit
	case slog.KindFloat64:
		return attribute.Float64(a.Key, v.Float64())
	case slog.KindBool:
		return attribute.Bool(a.Key, v.Bool())
	}
	return attribute.String(a.Key, v.String())
}

// RefusalSpan records an inbound INVITE refused before a call exists: a short root
// sip.invite SERVER span with the refusal (ADR 0034 item 3). The router (internal/inbound)
// and the call manager both use it; the router rate-limits its calls. did gives the called
// number, masked on the span (ADR 0036) and worked out only for a span that records.
func RefusalSpan(tr trace.Tracer, consumer, trunk, result string, code int, did func() string) {
	_, s := tr.Start(context.Background(), spanInvite, trace.WithSpanKind(trace.SpanKindServer), trace.WithNewRoot())
	if s.IsRecording() {
		s.SetAttributes(
			attribute.String(attrConsumer, consumer),
			attribute.String(attrTrunkID, trunk),
			attribute.String(attrResult, result),
			attribute.Int(attrSIPStatus, code),
			attribute.String(attrDIDMasked, telemetry.MaskE164(did())), // guard:M32 — only masked
		)
	}
	s.End()
}
