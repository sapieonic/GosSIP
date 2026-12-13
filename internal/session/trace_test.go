package session

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/journal"
	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/telemetry/spancheck"
)

// ---- tracing helpers ----

// withTracing records every span of the rig's manager in rec.
func withTracing(rec *tracetest.SpanRecorder) func(*Config, *Deps) {
	return func(_ *Config, d *Deps) {
		d.TracerProvider = sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	}
}

func attrsOf(kvs []attribute.KeyValue) map[attribute.Key]attribute.Value {
	out := make(map[attribute.Key]attribute.Value, len(kvs))
	for _, kv := range kvs {
		out[kv.Key] = kv.Value
	}
	return out
}

func eventNames(s sdktrace.ReadOnlySpan) []string {
	var out []string
	for _, e := range s.Events() {
		out = append(out, e.Name)
	}
	return out
}

func findEvent(s sdktrace.ReadOnlySpan, name string) (sdktrace.Event, bool) {
	for _, e := range s.Events() {
		if e.Name == name {
			return e, true
		}
	}
	return sdktrace.Event{}, false
}

// inOrder reports whether want is a subsequence of got.
func inOrder(got, want []string) bool {
	i := 0
	for _, g := range got {
		if i < len(want) && g == want[i] {
			i++
		}
	}
	return i == len(want)
}

// callTrace is the span tree of one call.
type callTrace struct {
	call, invite sdktrace.ReadOnlySpan
	others       []sdktrace.ReadOnlySpan
}

// spansOf finds the call span of id and its children among rec's ended spans, checking
// the shape of ADR 0034: one call span (INTERNAL child of parent outbound, SERVER root
// inbound), one sip.invite child (CLIENT outbound, SERVER inbound), every other span of
// the trace a child of the call span; call.ended last with the view's outcome, the outcome
// attributes as the view, and Error status only for failed or internal_error.
func spansOf(t *testing.T, rec *tracetest.SpanRecorder, id string, v CallView, parent trace.SpanContext) callTrace {
	t.Helper()
	var ct callTrace
	for _, s := range rec.Ended() {
		if s.Name() == spanCall && attrsOf(s.Attributes())[attrCallID].AsString() == id {
			if ct.call != nil {
				t.Fatal("two call spans")
			}
			ct.call = s
		}
	}
	if ct.call == nil {
		t.Fatalf("no call span for %s among %d spans", id, len(rec.Ended()))
	}
	cs := ct.call.SpanContext()
	for _, s := range rec.Ended() {
		if s.SpanContext().TraceID() != cs.TraceID() || s == ct.call || s.SpanContext().SpanID() == parent.SpanID() {
			continue
		}
		if s.Parent().SpanID() != cs.SpanID() {
			t.Errorf("%s: parent %s, want the call span", s.Name(), s.Parent().SpanID())
		}
		if s.Name() == spanInvite {
			if ct.invite != nil {
				t.Fatal("two sip.invite spans")
			}
			ct.invite = s
			continue
		}
		ct.others = append(ct.others, s)
	}
	if ct.invite == nil {
		t.Fatalf("no sip.invite span (events %v)", eventNames(ct.call))
	}
	if v.Direction == core.DirectionOutbound {
		if ct.call.SpanKind() != trace.SpanKindInternal || ct.invite.SpanKind() != trace.SpanKindClient {
			t.Errorf("kinds %s/%s", ct.call.SpanKind(), ct.invite.SpanKind())
		}
		if ct.call.Parent().SpanID() != parent.SpanID() || ct.call.Parent().TraceID() != parent.TraceID() {
			t.Errorf("call parent %v, want %v", ct.call.Parent(), parent)
		}
	} else if ct.call.SpanKind() != trace.SpanKindServer || ct.call.Parent().IsValid() || ct.invite.SpanKind() != trace.SpanKindServer {
		t.Errorf("inbound kinds %s/%s parent %v", ct.call.SpanKind(), ct.invite.SpanKind(), ct.call.Parent())
	}
	a := attrsOf(ct.call.Attributes())
	if a[attrStatus].AsString() != string(v.Status) || a[attrReason].AsString() != string(v.Reason) ||
		a["ended_by"].AsString() != string(v.EndedBy) || a["answered"].AsBool() != v.Answered ||
		a[attrConsumer].AsString() != string(agency) || a[attrTrunkID].AsString() != trunkID ||
		a[attrDirection].AsString() != string(v.Direction) || a[attrSIPCallID].AsString() != spanCallID(v.SIPCallID, v.Direction) {
		t.Errorf("call attributes %v, view %+v", ct.call.Attributes(), v)
	}
	if a[attrToMasked].AsString() != telemetry.MaskE164(v.To) || a[attrFromMasked].AsString() != telemetry.MaskE164(v.From) {
		t.Errorf("masked numbers %v %v", a[attrToMasked], a[attrFromMasked])
	}
	evs := eventNames(ct.call)
	if len(evs) == 0 || evs[0] != "sip.invite.sent" || evs[len(evs)-1] != "call.ended" {
		t.Errorf("call events %v", evs)
	}
	if e, _ := findEvent(ct.call, "call.ended"); attrsOf(e.Attributes)[attrStatus].AsString() != string(v.Status) {
		t.Errorf("call.ended %v", e.Attributes)
	}
	wantErr := v.Status == core.StatusFailed || v.Reason == core.ReasonInternalError
	if (ct.call.Status().Code == codes.Error) != wantErr {
		t.Errorf("status %v for %s/%s", ct.call.Status(), v.Status, v.Reason)
	}
	if ct.invite.EndTime().After(ct.call.EndTime()) {
		t.Error("sip.invite ended after the call")
	}
	return ct
}

// idKeys hold ids whose ULID or hex may contain digit runs. sip_call_id is not one: it
// never holds seven digits in a row (spanCallID, ADR 0040).
var idKeys = []attribute.Key{attrCallID, attrStreamID}

// checkNoPersonalData fails if a span name, attribute or event attribute holds a
// telephone number or an IP address (ADR 0036; spancheck.NoPersonalData).
func checkNoPersonalData(t *testing.T, spans []sdktrace.ReadOnlySpan) {
	t.Helper()
	spancheck.NoPersonalData(t, spans, idKeys...)
}

// dialParent is the span of the control API request in these tests.
func dialParent(tp trace.TracerProvider) (context.Context, trace.Span) {
	return tp.Tracer("test").Start(context.Background(), "POST /v1/calls", trace.WithSpanKind(trace.SpanKindServer))
}

// ---- tests ----

// TestCallSpansEveryOutcome: every outbound and inbound outcome of the failure-mapping
// scenarios produces the span tree of ADR 0034 with the outcome on the call span, and no
// span attribute or event attribute carries a telephone number.
func TestCallSpansEveryOutcome(t *testing.T) {
	for e, sc := range scenarios {
		if e == EndEdgeRestart {
			continue // no call span: call.recover (TestRecoverSpans)
		}
		t.Run("outbound/"+string(e), func(t *testing.T) {
			rec := tracetest.NewSpanRecorder()
			r := newRig(t, withTracing(rec))
			id, _, _ := sc(r, 486, 17)
			v := r.waitEnded(id)
			spansOf(t, rec, id, v, trace.SpanContext{})
			checkNoPersonalData(t, rec.Ended())
		})
	}
	for e, sc := range inScenarios {
		if e == EndEdgeRestart {
			continue
		}
		t.Run("inbound/"+string(e), func(t *testing.T) {
			rec := tracetest.NewSpanRecorder()
			r := newInRig(t, withTracing(rec))
			id, _, _ := sc(r, 486, 17)
			v := r.waitEnded(id)
			ct := spansOf(t, rec, id, v, trace.SpanContext{})
			if attrsOf(ct.call.Attributes())[attrDIDMasked].AsString() != "+91***01" {
				t.Errorf("did_masked %v", attrsOf(ct.call.Attributes())[attrDIDMasked])
			}
			checkNoPersonalData(t, rec.Ended())
		})
	}
}

// TestNoPhoneNumberInSpans runs an outbound call (with recording and a media socket) and an
// inbound call and an inbound refusal under an in-memory exporter, and fails if a number
// reaches any span (mutation guard M32: MaskE164 returning its input must fail it).
func TestNoPhoneNumberInSpans(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	r := newInRig(t, withTracing(rec))
	req := baseReq()
	req.Record = true
	id, d := r.connect(req)
	r.answer(d)
	d.push(dialog.RemoteBye{Q850: 16})
	r.waitEnded(id)

	in, oc := r.arrive(testDID(""))
	r.stream(in, oc, streamAnswer())
	in.push(dialog.RemoteBye{})
	r.waitEnded(oc.ev.CallID)

	r.m.Drain(r.clock.Now().Add(time.Hour))
	tgt, _ := r.trunks.Target(core.TrunkKey{Consumer: agency, ID: trunkID})
	r.m.AcceptInbound(newFakeInDialog(), InboundRoute{DID: testDID(""), Trunk: tgt, To: "+918000000001", From: "+919812345678"})

	spans := rec.Ended()
	names := map[string]int{}
	for _, s := range spans {
		names[s.Name()]++
	}
	if names[spanCall] != 2 || names[spanInvite] != 3 {
		t.Fatalf("spans %v", names)
	}
	checkNoPersonalData(t, spans)
	for _, s := range spans {
		for _, kv := range s.Attributes() {
			if kv.Key == attrToMasked && kv.Value.AsString() != "+91***78" && kv.Value.AsString() != "+91***01" {
				t.Errorf("to_masked %q", kv.Value.AsString())
			}
		}
	}
}

// TestSpanCallID: span attributes get our own Call-ID's local part only, bounded and
// printable, and a fingerprint of a trunk's (inbound) Call-ID; log lines and the call
// view keep the full value.
func TestSpanCallID(t *testing.T) {
	long := strings.Repeat("a", 100)
	for in, want := range map[string]string{
		"01jf3kq8zv9x2m4n@198.51.100.7": "01jf3kq8zv9x2m4n",
		"a84b4c76e66710@pc33.atlanta":   "a84b4c76e66710",
		"no-host-part":                  "no-host-part",
		"@203.0.113.9":                  "",
		long + "@203.0.113.9":           long[:64],
		"bad\x00\xff\nid@[2001:db8::1]": "bad???id",
		strings.Repeat("é", 40):         strings.Repeat("é", 32),
	} {
		got := spanCallID(in, core.DirectionOutbound)
		if got != want || len(got) > 64 || !utf8.ValidString(got) {
			t.Errorf("spanCallID(%q) = %q, want %q", in, got, want)
		}
	}
	// Seven digits in a row in our own Call-ID (possible in a ULID): fingerprinted too.
	if got := spanCallID("01JF1234567ZV@198.51.100.7", core.DirectionOutbound); !strings.HasPrefix(got, "h-") {
		t.Errorf("outbound local part with a digit run on the span: %q", got)
	}
	fp := spanCallID("in-call-1@203.0.113.9", core.DirectionInbound)
	if len(fp) != 18 || !strings.HasPrefix(fp, "h-") || strings.ContainsAny(fp, "0123456789") ||
		fp != spanCallID("in-call-1@203.0.113.9", core.DirectionInbound) ||
		fp == spanCallID("in-call-2@203.0.113.9", core.DirectionInbound) {
		t.Errorf("inbound fingerprint %q is not a stable, digit-free value per Call-ID", fp)
	}

	rec := tracetest.NewSpanRecorder()
	var mu sync.Mutex
	var logged string
	r := newInRig(t, withTracing(rec))
	r.m.log = slog.New(attrCapture{f: func(msg string, attrs map[string]slog.Value) {
		if msg == "call ended" {
			mu.Lock()
			logged = attrs["sip_call_id"].String()
			mu.Unlock()
		}
	}})
	d, oc := r.arrive(testDID(""))
	d.push(dialog.Canceled{Code: 487, ByCaller: true})
	v := r.waitEnded(oc.ev.CallID)
	ct := spansOf(t, rec, oc.ev.CallID, v, trace.SpanContext{})
	for _, s := range []sdktrace.ReadOnlySpan{ct.call, ct.invite} {
		if got := attrsOf(s.Attributes())[attrSIPCallID].AsString(); got != fp {
			t.Errorf("%s sip_call_id %q, want the fingerprint %q", s.Name(), got, fp)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if logged != "in-call-1@203.0.113.9" || v.SIPCallID != logged {
		t.Errorf("logged sip_call_id %q, view %q: want the full Call-ID", logged, v.SIPCallID)
	}
}

// TestCallSpanEvents checks the events of each call outcome in order (design §2.2), the
// sip.invite events, and the end attributes that depend on the outcome.
func TestCallSpanEvents(t *testing.T) {
	type check struct {
		call, invite []string
		attrs        map[attribute.Key]any
	}
	outbound := []struct {
		name string
		run  func(r *rig) string
		want check
	}{
		{"answered, remote BYE", func(r *rig) string {
			id, d := r.connect(baseReq())
			b := r.answer(d)
			b.cfg.OnFirstFrame(telemetry.DirectionToConsumer)
			b.cfg.OnFirstFrame(telemetry.DirectionToTrunk)
			d.push(dialog.RemoteBye{Q850: 16})
			return id
		}, check{
			call: []string{"sip.invite.sent", "sip.ringing", "sip.answered", "sip.ack", "rtp.started", "media_ws.open",
				"rtp.first_in", "rtp.first_out", "sip.bye.received", "call.ended"},
			invite: []string{"sip.provisional", "sip.final"},
			attrs: map[attribute.Key]any{attrStatus: "completed", "answered": true, attrQ850: int64(16), "codec": "pcma",
				attrPDD: int64(0), attrAnswerDelay: int64(0), attrFirstAudio: int64(0), attrWSLosses: int64(0)},
		}},
		{"busy", func(r *rig) string {
			id, d := r.connect(baseReq())
			d.push(dialog.Failed{Code: 486})
			return id
		}, check{
			call:   []string{"sip.invite.sent", "sip.ringing", "call.ended"},
			invite: []string{"sip.provisional", "sip.final"},
			attrs:  map[attribute.Key]any{attrStatus: "busy", "answered": false, attrSIPStatus: int64(486), attrPDD: int64(0)},
		}},
		{"no answer", func(r *rig) string {
			id, d := r.connect(baseReq())
			r.clock.Advance(DefaultRingTimeout)
			wantCancel(r, d)
			d.push(dialog.Canceled{Code: 487})
			return id
		}, check{
			call:   []string{"sip.invite.sent", "sip.ringing", "sip.cancel.sent", "call.ended"},
			invite: []string{"sip.provisional", "sip.final"},
			attrs:  map[attribute.Key]any{attrStatus: "no_answer", attrEnding: string(EndRingTimeout)},
		}},
		{"cancelled by DELETE", func(r *rig) string {
			id, d := r.connect(baseReq())
			if _, err := r.m.Hangup(agency, id); err != nil {
				r.t.Fatal(err)
			}
			wantCancel(r, d)
			d.push(dialog.Canceled{Code: 487})
			return id
		}, check{
			call:  []string{"sip.invite.sent", "sip.cancel.sent", "call.ended"},
			attrs: map[attribute.Key]any{attrStatus: "canceled", attrEnding: string(EndConsumerDeleteBeforeAnswer)},
		}},
		{"crossed 200", func(r *rig) string {
			id, d := r.connect(baseReq())
			if _, err := r.m.Hangup(agency, id); err != nil {
				r.t.Fatal(err)
			}
			wantCancel(r, d)
			d.push(answered(0, false))
			d.push(dialog.Canceled{Code: 200, Crossed: true})
			return id
		}, check{
			call:  []string{"sip.invite.sent", "sip.cancel.sent", "call.ended"},
			attrs: map[attribute.Key]any{attrEnding: string(EndConsumerDeleteCrossed200), "answered": false},
		}},
		{"pre-1xx failure", func(r *rig) string {
			d, out := r.startDial(baseReq())
			d.push(dialog.Failed{Code: 503})
			o := waitOutcome(r.t, out)
			var pf *Pre1xxFailure
			if !errors.As(o.err, &pf) {
				r.t.Fatalf("dial: %v", o.err)
			}
			return pf.CallID
		}, check{
			call:   []string{"sip.invite.sent", "call.ended"},
			invite: []string{"sip.final"},
			attrs:  map[attribute.Key]any{attrStatus: "failed", attrTransport: "response", attrSIPStatus: int64(503), "code": "refused"},
		}},
		{"stream lost, reconnected", func(r *rig) string {
			id, d := r.connect(baseReq())
			b := r.answer(d)
			b.lost <- errPeerLost
			b.waitResume(r.t) // the new socket is alive at once: resumed in the same step
			d.push(dialog.RemoteBye{})
			return id
		}, check{
			call:  []string{"media_ws.open", "media_ws.lost", "media_ws.resumed", "sip.bye.received", "call.ended"},
			attrs: map[attribute.Key]any{attrWSLosses: int64(1), attrWSReconnects: int64(1), attrStatus: "completed"},
		}},
		{"stream lost, no reconnect", func(r *rig) string {
			id, d := r.connect(baseReq())
			b := r.answer(d)
			b.result <- errPeerLost
			wantBye(r, d)
			d.push(dialog.ByeCompleted{Code: 200})
			return id
		}, check{
			call:  []string{"media_ws.open", "media_ws.lost", "sip.bye.sent", "call.ended"},
			attrs: map[attribute.Key]any{attrWSLosses: int64(1), attrReason: "stream_lost"},
		}},
	}
	inbound := []struct {
		name string
		run  func(r *inRig) string
		want check
	}{
		{"accepted, remote BYE", func(r *inRig) string {
			d, oc := r.arrive(testDID(""))
			r.stream(d, oc, streamAnswer())
			d.push(dialog.RemoteBye{})
			return oc.ev.CallID
		}, check{
			call:   []string{"sip.invite.sent", "sip.ringing", "sip.answered", "sip.ack", "rtp.started", "media_ws.open", "sip.bye.received", "call.ended"},
			invite: []string{"sip.provisional", "sip.final"},
			attrs:  map[attribute.Key]any{attrStatus: "completed", "answered": true, attrAnswerDelay: int64(0)},
		}},
		{"rejected", func(r *inRig) string {
			d, oc := r.arrive(testDID(""))
			oc.reply <- offerResult{ans: callbacks.OfferAnswer{Action: callbacks.ActionReject, SIPStatus: 486}, stats: okStats()}
			eventually(r.t, "reject", func() bool { return len(d.rejected()) == 1 })
			return oc.ev.CallID
		}, check{
			call:   []string{"sip.invite.sent", "call.ended"},
			invite: []string{"sip.final"},
			attrs:  map[attribute.Key]any{attrSIPStatus: int64(486), "answered": false},
		}},
		{"caller cancel", func(r *inRig) string {
			d, oc := r.arrive(testDID(""))
			d.push(dialog.Canceled{Code: 487, ByCaller: true})
			return oc.ev.CallID
		}, check{
			call:   []string{"sip.invite.sent", "sip.cancel.received", "call.ended"},
			invite: []string{"sip.final"},
			attrs:  map[attribute.Key]any{attrSIPStatus: int64(487)},
		}},
		{"offer timeout, fallback clip", func(r *inRig) string {
			d, oc := r.arrive(testDID("closed"))
			oc.reply <- offerResult{err: &callbacks.OfferError{Kind: callbacks.OfferTimeout}}
			eventually(r.t, "200 OK", func() bool { return d.acceptCount() == 1 })
			d.push(answered(sdp.PCMA, false))
			playAll(r.t, r.alloc.last())
			eventually(r.t, "BYE", func() bool { return len(d.byeReasons()) == 1 })
			d.push(dialog.ByeCompleted{Code: 200})
			return oc.ev.CallID
		}, check{
			call:   []string{"sip.invite.sent", "sip.answered", "sip.ack", "rtp.started", "sip.bye.sent", "call.ended"},
			invite: []string{"sip.final"},
			attrs:  map[attribute.Key]any{"answered": true, attrReason: "fallback_played"},
		}},
	}
	verify := func(t *testing.T, ct callTrace, want check) {
		t.Helper()
		if got := eventNames(ct.call); !inOrder(got, want.call) {
			t.Errorf("call events %v, want in order %v", got, want.call)
		}
		if got := eventNames(ct.invite); !inOrder(got, want.invite) {
			t.Errorf("sip.invite events %v, want in order %v", got, want.invite)
		}
		a := attrsOf(ct.call.Attributes())
		for k, w := range want.attrs {
			if got, ok := a[k]; !ok || got.AsInterface() != w {
				t.Errorf("%s = %v (set %v), want %v", k, got.AsInterface(), ok, w)
			}
		}
	}
	for _, tc := range outbound {
		t.Run("outbound/"+tc.name, func(t *testing.T) {
			rec := tracetest.NewSpanRecorder()
			r := newRig(t, withTracing(rec), withReconnect(time.Minute, 0))
			id := tc.run(r)
			verify(t, spansOf(t, rec, id, r.waitEnded(id), trace.SpanContext{}), tc.want)
		})
	}
	for _, tc := range inbound {
		t.Run("inbound/"+tc.name, func(t *testing.T) {
			rec := tracetest.NewSpanRecorder()
			r := newInRig(t, withTracing(rec))
			id := tc.run(r)
			verify(t, spansOf(t, rec, id, r.waitEnded(id), trace.SpanContext{}), tc.want)
		})
	}
}

// TestCallSpanChildOfRequest: the outbound call span is a child of the control API
// request's span; the INVITE context, the media socket dial, callbacks, the journal entry
// and the recording carry the call span.
func TestCallSpanChildOfRequest(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	j := &fakeJournal{}
	r := newRig(t, withTracing(rec), withJournal(j))
	ctx, parent := dialParent(r.m.d.TracerProvider)
	req := baseReq()
	req.Record = true
	out := make(chan dialOutcome, 1)
	go func() {
		v, err := r.m.Dial(ctx, agency, req)
		out <- dialOutcome{v, err}
	}()
	d := <-r.uac.dlgs
	parent.End()
	d.push(dialog.Provisional{Code: 183})
	o := waitOutcome(t, out)
	if o.err != nil {
		t.Fatal(o.err)
	}
	id := o.view.ID
	b := r.answer(d)
	if b.cfg.OnFirstFrame == nil {
		t.Fatal("bridge without OnFirstFrame")
	}
	d.push(dialog.RemoteBye{})
	v := r.waitEnded(id)
	ct := spansOf(t, rec, id, v, parent.SpanContext())
	cs := ct.call.SpanContext()

	if got := r.cbs.config(id).Trace; got.SpanID() != cs.SpanID() {
		t.Errorf("callbacks parented on %v, want the call span", got)
	}
	if _, opts := r.socks.dialLog(); len(opts) == 0 {
		t.Fatal("no socket dial")
	}
	if sc := r.socks.lastCtxSpan(); sc.SpanID() != cs.SpanID() {
		t.Errorf("socket dial ctx span %v, want the call span", sc)
	}
	want := telemetry.FormatTraceParent(cs)
	if recs := r.recs.all(); len(recs) != 1 || recs[0].meta.TraceParent != want {
		t.Errorf("recorder traceparent, want %s", want)
	}
	if ups := r.ups.all(); len(ups) != 1 || ups[0].TraceParent != want {
		t.Errorf("upload item traceparent %v", ups)
	}
	if e := j.waitSaved(t, id); e.TraceParent != want {
		t.Errorf("journal traceparent %q, want %q", e.TraceParent, want)
	}
	var fin sdktrace.ReadOnlySpan
	for _, s := range ct.others {
		if s.Name() == spanFinalise {
			fin = s
		}
	}
	if fin == nil {
		t.Fatal("no recording.finalise span")
	}
	if _, ok := attrsOf(fin.Attributes())["duration_ms"]; !ok {
		t.Errorf("recording.finalise attributes %v", fin.Attributes())
	}
	if _, ok := findEvent(ct.call, "recording.started"); !ok {
		t.Error("no recording.started event")
	}
	if e, _ := findEvent(ct.call, "sip.ringing"); attrsOf(e.Attributes)[attrSIPStatus].AsInt64() != 183 {
		t.Errorf("sip.ringing %v", e.Attributes)
	}
}

// TestChallengeEvent: the dialog layer's challenge hook adds sip.challenge to sip.invite.
func TestChallengeEvent(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	r := newRig(t, withTracing(rec))
	d, out := r.startDial(baseReq())
	if d.params.OnChallenge == nil {
		t.Fatal("no OnChallenge hook")
	}
	d.params.OnChallenge(407)
	d.push(dialog.Failed{Code: 486})
	o := waitOutcome(t, out)
	var pf *Pre1xxFailure
	if !errors.As(o.err, &pf) {
		t.Fatal(o.err)
	}
	ct := spansOf(t, rec, pf.CallID, r.waitEnded(pf.CallID), trace.SpanContext{})
	if e, ok := findEvent(ct.invite, "sip.challenge"); !ok || attrsOf(e.Attributes)[attrSIPStatus].AsInt64() != 407 {
		t.Errorf("sip.invite events %v", eventNames(ct.invite))
	}
}

// TestPre1xxTransportErrorSpan: an INVITE that could not be sent ends sip.invite with an
// error status and the call span with the code and transport of the failure.
func TestPre1xxTransportErrorSpan(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	r := newRig(t, withTracing(rec))
	r.uac.err = errors.New("dial tcp: connection refused")
	_, err := r.m.Dial(context.Background(), agency, baseReq())
	var pf *Pre1xxFailure
	if !errors.As(err, &pf) {
		t.Fatal(err)
	}
	ct := spansOf(t, rec, pf.CallID, r.waitEnded(pf.CallID), trace.SpanContext{})
	if ct.invite.Status().Code != codes.Error {
		t.Errorf("sip.invite status %v", ct.invite.Status())
	}
	if a := attrsOf(ct.call.Attributes()); a[attrTransport].AsString() != string(TransportError) || a["code"].AsString() == "" {
		t.Errorf("call attributes %v", ct.call.Attributes())
	}
}

// capture is a slog handler that keeps each record's message and the trace id of the
// span in its context.
type capture struct {
	mu   *sync.Mutex
	recs *[][2]string
}

func newCapture() capture { return capture{mu: &sync.Mutex{}, recs: &[][2]string{}} }

func (c capture) Enabled(context.Context, slog.Level) bool { return true }
func (c capture) Handle(ctx context.Context, r slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	*c.recs = append(*c.recs, [2]string{r.Message, trace.SpanContextFromContext(ctx).TraceID().String()})
	return nil
}
func (c capture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c capture) WithGroup(string) slog.Handler      { return c }

func (c capture) traceOf(msg string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range *c.recs {
		if r[0] == msg {
			return r[1], true
		}
	}
	return "", false
}

// TestCallLogsCarryTraceID: lines logged inside a call carry the call's trace id; with an
// unsampled parent nothing is recorded but the lines still carry the (consumer's) trace id.
func TestCallLogsCarryTraceID(t *testing.T) {
	for _, sampled := range []bool{true, false} {
		t.Run(map[bool]string{true: "sampled", false: "unsampled"}[sampled], func(t *testing.T) {
			rec := tracetest.NewSpanRecorder()
			logs := newCapture()
			r := newRig(t, withTracing(rec), func(_ *Config, d *Deps) { d.Logger = slog.New(logs) })
			tid, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
			sid, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
			flags := trace.TraceFlags(0)
			if sampled {
				flags = trace.FlagsSampled
			}
			ctx := trace.ContextWithRemoteSpanContext(context.Background(),
				trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: flags, Remote: true}))
			out := make(chan dialOutcome, 1)
			go func() {
				v, err := r.m.Dial(ctx, agency, baseReq())
				out <- dialOutcome{v, err}
			}()
			d := <-r.uac.dlgs
			d.push(dialog.Provisional{Code: 180})
			id := waitOutcome(t, out).view.ID
			d.push(dialog.Failed{Code: 486})
			r.waitEnded(id)
			got, ok := logs.traceOf("call ended")
			if !ok || got != tid.String() {
				t.Errorf("call ended trace_id %q (logged %v), want %s", got, ok, tid)
			}
			if n := len(rec.Ended()); sampled != (n > 0) {
				t.Errorf("%d spans recorded (sampled %v)", n, sampled)
			}
		})
	}
}

// TestCallEndedLineMeasurements: the call ended line carries the new measurements.
func TestCallEndedLineMeasurements(t *testing.T) {
	r := newRig(t)
	var mu sync.Mutex
	var line map[string]slog.Value
	r.m.log = slog.New(attrCapture{f: func(msg string, attrs map[string]slog.Value) {
		if msg == "call ended" {
			mu.Lock()
			line = attrs
			mu.Unlock()
		}
	}})
	id, d := r.connect(baseReq())
	r.clock.Advance(1500 * time.Millisecond)
	b := r.answer(d)
	r.clock.Advance(500 * time.Millisecond)
	b.cfg.OnFirstFrame(telemetry.DirectionToConsumer)
	d.push(dialog.RemoteBye{})
	r.waitEnded(id)
	mu.Lock()
	defer mu.Unlock()
	for k, want := range map[string]int64{attrPDD: 0, attrAnswerDelay: 1500, attrFirstAudio: 2000, attrWSLosses: 0, attrWSReconnects: 0} {
		if v, ok := line[k]; !ok || v.Int64() != want {
			t.Errorf("%s = %v (set %v), want %d", k, v, ok, want)
		}
	}
	for _, k := range []string{attrPacketsIn, attrPacketsOut} {
		if _, ok := line[k]; !ok {
			t.Errorf("%s missing", k)
		}
	}
}

// attrCapture hands each record's message and attributes (including logger attributes) to f.
type attrCapture struct {
	attrs []slog.Attr
	f     func(string, map[string]slog.Value)
}

func (c attrCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c attrCapture) Handle(_ context.Context, r slog.Record) error {
	m := map[string]slog.Value{}
	for _, a := range c.attrs {
		m[a.Key] = a.Value
	}
	r.Attrs(func(a slog.Attr) bool { m[a.Key] = a.Value; return true })
	c.f(r.Message, m)
	return nil
}
func (c attrCapture) WithAttrs(as []slog.Attr) slog.Handler {
	return attrCapture{attrs: append(slices.Clone(c.attrs), as...), f: c.f}
}
func (c attrCapture) WithGroup(string) slog.Handler { return c }

// TestRecoverSpans: each recovered call gets a call.recover span parented on the crashed
// call's stored span context and linked to the recovery's span; its callback is parented
// on call.recover; an entry without a traceparent is a child of the recovery's span.
func TestRecoverSpans(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	r := newRig(t, withTracing(rec))
	tp := r.m.d.TracerProvider
	ctx, root := tp.Tracer("test").Start(context.Background(), "journal.recover", trace.WithNewRoot())
	crashed := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	a := journal.Entry{CallID: newCallID(), Consumer: agency, Direction: core.DirectionOutbound, TrunkID: trunkID,
		To: "+919812345678", From: "+918045671234", NextSequence: 3, TraceParent: crashed, Dialog: testRecord()}
	b := a
	b.CallID, b.TraceParent = newCallID(), ""
	rep := r.m.RecoverDialogs(ctx, []journal.Entry{a, b}, RecoverOptions{Byer: &fakeByer{}, Link: root.SpanContext()})
	root.End()
	if rep.Calls != 2 || rep.ByeOK != 2 {
		t.Fatalf("report %+v", rep)
	}
	got := map[string]sdktrace.ReadOnlySpan{}
	for _, s := range rec.Ended() {
		if s.Name() == spanRecover {
			got[attrsOf(s.Attributes())[attrCallID].AsString()] = s
		}
	}
	sa, sb := got[a.CallID], got[b.CallID]
	if sa == nil || sb == nil {
		t.Fatalf("call.recover spans %v", got)
	}
	if sa.Parent().TraceID().String() != "4bf92f3577b34da6a3ce929d0e0e4736" || sa.Parent().SpanID().String() != "00f067aa0ba902b7" {
		t.Errorf("parent %v, want the crashed call's span", sa.Parent())
	}
	if l := sa.Links(); len(l) != 1 || l[0].SpanContext.SpanID() != root.SpanContext().SpanID() {
		t.Errorf("links %v", l)
	}
	if attrsOf(sa.Attributes())["bye"].AsString() != "ok" || attrsOf(sa.Attributes())[attrDirection].AsString() != "outbound" {
		t.Errorf("attributes %v", sa.Attributes())
	}
	if sb.Parent().SpanID() != root.SpanContext().SpanID() {
		t.Errorf("entry without traceparent: parent %v, want journal.recover", sb.Parent())
	}
	if cfg := r.cbs.config(a.CallID); cfg.Trace.SpanID() != sa.SpanContext().SpanID() {
		t.Errorf("recovered callback parented on %v", cfg.Trace)
	}
	checkNoPersonalData(t, rec.Ended())
}

// TestFirstFrameHookConcurrent: the bridge hook runs on another goroutine while the actor
// ends the call (run with -race).
func TestFirstFrameHookConcurrent(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	r := newRig(t, withTracing(rec))
	id, d := r.connect(baseReq())
	b := r.answer(d)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.cfg.OnFirstFrame(telemetry.DirectionToConsumer)
		b.cfg.OnFirstFrame(telemetry.DirectionToTrunk)
	}()
	d.push(dialog.RemoteBye{})
	<-done
	r.waitEnded(id)
}

// ---- fakes for these tests ----

func (f *fakeCallbacks) config(id string) callbacks.CallConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.begun[id]
}

// lastCtxSpan is the span context of the last socket dial's ctx.
func (f *fakeSockets) lastCtxSpan() trace.SpanContext {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.ctxs) == 0 {
		return trace.SpanContext{}
	}
	return trace.SpanContextFromContext(f.ctxs[len(f.ctxs)-1])
}

// TestInboundOfferParentedOnCallSpan: the offer POST runs under the inbound call span (its
// inbound.offer span is a child of it) and the call's callbacks are parented on it.
func TestInboundOfferParentedOnCallSpan(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	r := newInRig(t, withTracing(rec))
	d, oc := r.arrive(testDID(""))
	offerSC := trace.SpanContextFromContext(oc.ctx)
	r.stream(d, oc, streamAnswer())
	d.push(dialog.RemoteBye{})
	id := oc.ev.CallID
	ct := spansOf(t, rec, id, r.waitEnded(id), trace.SpanContext{})
	cs := ct.call.SpanContext()
	if !offerSC.IsValid() || offerSC.SpanID() != cs.SpanID() || offerSC.TraceID() != cs.TraceID() {
		t.Errorf("offer ctx span %v, want the call span %v", offerSC, cs)
	}
	if got := r.cbs.config(id).Trace; !got.Equal(cs) {
		t.Errorf("inbound callbacks parented on %v, want the call span %v", got, cs)
	}
	if sc := r.socks.lastCtxSpan(); sc.SpanID() != cs.SpanID() {
		t.Errorf("socket dial ctx span %v, want the call span", sc)
	}
}

// TestTraceStateAndUnsampledParent: the consumer's tracestate reaches the call span's
// parent and the callbacks' span context (the dispatcher sends it on, callbacks
// TestCallbackTraceState); with an unsampled parent nothing is recorded, the call keeps the
// consumer's trace id and its callbacks carry the unsampled decision.
func TestTraceStateAndUnsampledParent(t *testing.T) {
	tid, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	sid, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	ts, err := trace.ParseTraceState("vendor=x")
	if err != nil {
		t.Fatal(err)
	}
	for _, sampled := range []bool{true, false} {
		t.Run(map[bool]string{true: "sampled", false: "unsampled"}[sampled], func(t *testing.T) {
			rec := tracetest.NewSpanRecorder()
			r := newRig(t, withTracing(rec))
			flags := trace.TraceFlags(0)
			if sampled {
				flags = trace.FlagsSampled
			}
			parent := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: flags, TraceState: ts, Remote: true})
			out := make(chan dialOutcome, 1)
			go func() {
				v, err := r.m.Dial(trace.ContextWithRemoteSpanContext(context.Background(), parent), agency, baseReq())
				out <- dialOutcome{v, err}
			}()
			d := <-r.uac.dlgs
			d.push(dialog.Provisional{Code: 180})
			o := waitOutcome(t, out)
			if o.err != nil {
				t.Fatal(o.err)
			}
			id := o.view.ID
			d.push(dialog.Failed{Code: 486})
			v := r.waitEnded(id)

			cb := r.cbs.config(id).Trace
			if cb.TraceID() != tid || cb.IsSampled() != sampled || cb.TraceState().String() != "vendor=x" {
				t.Errorf("callback span context %v (sampled %v, tracestate %q)", cb, cb.IsSampled(), cb.TraceState())
			}
			if !sampled {
				if n := len(rec.Ended()); n != 0 {
					t.Errorf("%d spans recorded under an unsampled parent", n)
				}
				return
			}
			ct := spansOf(t, rec, id, v, parent)
			if got := ct.call.Parent().TraceState().String(); got != "vendor=x" {
				t.Errorf("call span parent tracestate %q", got)
			}
		})
	}
}
