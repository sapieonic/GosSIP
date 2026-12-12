package e2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/sapieonic/gossip/internal/app"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/telemetry/otlptest"
	"github.com/sapieonic/gossip/internal/telemetry/spancheck"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// The consumer's own trace: the span that sends POST /v1/calls.
const (
	consumerTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	consumerSpanID  = "00f067aa0ba902b7"
)

var quietOTelErrors sync.Once

// otelEdgeConfig is edgeConfig with OTLP export of every signal to endpoint, built as
// cmd/gossip builds it (boot id first, then the exporters, then the logger over both
// sinks), with short batch intervals so that a test sees its spans in a second.
func otelEdgeConfig(t *testing.T, endpoint string, tune func(*telemetry.OTelOptions)) edgeConfig {
	t.Helper()
	// cmd/gossip routes the SDK's errors to its OTel (InstallErrorHandler, process-wide);
	// here several edges share the process, and their failures are counted anyway.
	quietOTelErrors.Do(func() { otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) {})) })
	bootID := app.NewBootID()
	o := telemetry.OTelOptions{
		Enabled:  true,
		Endpoint: endpoint,
		Traces:   true, Metrics: true, Logs: true,
		Resource: telemetry.ResourceOptions{
			ServiceName: "gossip-e2e", ServiceVersion: "e2e", InstanceID: bootID,
		},
		MetricInterval: 500 * time.Millisecond,
		SpanInterval:   100 * time.Millisecond,
		LogInterval:    100 * time.Millisecond,
		Sampler:        telemetry.SamplerOptions{Name: "parentbased_always_on"},
	}
	if tune != nil {
		tune(&o)
	}
	otl, err := telemetry.NewOTel(context.Background(), o)
	if err != nil {
		t.Fatalf("NewOTel: %v", err)
	}
	log := telemetry.NewLogger(telemetry.LogOptions{Stdout: io.Discard, Level: slog.LevelInfo, OTel: otl})
	return edgeConfig{otel: otl, logger: log, bootID: bootID}
}

// dialTraced is POST /v1/calls with the consumer's traceparent.
func dialTraced(t *testing.T, ctl *fakeconsumer.Control, req api.CallCreateRequest) (api.Call, http.Header) {
	t.Helper()
	res, err := ctl.CreateCallWithResponse(ctxT(t, 20*time.Second), &api.CreateCallParams{}, req,
		func(_ context.Context, r *http.Request) error {
			r.Header.Set("traceparent", "00-"+consumerTraceID+"-"+consumerSpanID+"-01")
			return nil
		})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if res.JSON201 == nil {
		t.Fatalf("dial: %d %s", res.StatusCode(), res.Body)
	}
	return *res.JSON201, res.HTTPResponse.Header
}

func hexID(b []byte) string { return hex.EncodeToString(b) }

func attrString(kvs []*commonpb.KeyValue, key string) (string, bool) {
	for _, kv := range kvs {
		if kv.GetKey() != key {
			continue
		}
		v := kv.GetValue()
		switch {
		case v.GetStringValue() != "":
			return v.GetStringValue(), true
		case v.GetIntValue() != 0:
			return fmt.Sprint(v.GetIntValue()), true
		default:
			return fmt.Sprint(v.GetBoolValue()), true
		}
	}
	return "", false
}

// traceSpans returns the received spans of trace id.
func traceSpans(r *otlptest.Receiver, traceID string) []*tracepb.Span {
	var out []*tracepb.Span
	for _, s := range r.Spans() {
		if hexID(s.GetTraceId()) == traceID {
			out = append(out, s)
		}
	}
	return out
}

// spanWith returns the first span named name whose attribute key is val ("" key: any).
func spanWith(spans []*tracepb.Span, name, key, val string) *tracepb.Span {
	for _, s := range spans {
		if s.GetName() != name {
			continue
		}
		if key == "" {
			return s
		}
		if v, _ := attrString(s.GetAttributes(), key); v == val {
			return s
		}
	}
	return nil
}

func spansNamed(spans []*tracepb.Span, name string) []*tracepb.Span {
	var out []*tracepb.Span
	for _, s := range spans {
		if s.GetName() == name {
			out = append(out, s)
		}
	}
	return out
}

func eventNames(s *tracepb.Span) []string {
	var out []string
	for _, e := range s.GetEvents() {
		out = append(out, e.GetName())
	}
	return out
}

// requireChild checks that child is a child of parent (same trace, parent span id).
func requireChild(t *testing.T, what string, child, parent *tracepb.Span) {
	t.Helper()
	if child == nil || parent == nil {
		t.Errorf("%s: span missing (child %v, parent %v)", what, child != nil, parent != nil)
		return
	}
	if !bytes.Equal(child.GetTraceId(), parent.GetTraceId()) || !bytes.Equal(child.GetParentSpanId(), parent.GetSpanId()) {
		t.Errorf("%s: %s is not a child of %s (parent %x, want %x)", what, child.GetName(), parent.GetName(),
			child.GetParentSpanId(), parent.GetSpanId())
	}
}

// requireTraceParent checks that the W3C traceparent tp continues traceID from one of
// the spans (its parent id is that span's id).
func requireTraceParent(t *testing.T, what, tp, traceID string, from []*tracepb.Span) {
	t.Helper()
	sc, ok := telemetry.ParseTraceParent(tp)
	if !ok {
		t.Errorf("%s: traceparent %q", what, tp)
		return
	}
	if sc.TraceID().String() != traceID {
		t.Errorf("%s: traceparent trace %s, want %s", what, sc.TraceID(), traceID)
	}
	for _, s := range from {
		if hexID(s.GetSpanId()) == sc.SpanID().String() {
			return
		}
	}
	t.Errorf("%s: traceparent parent %s is none of our %d spans", what, sc.SpanID(), len(from))
}

// requireEvents checks that every name in want is among the span's events.
func requireEvents(t *testing.T, s *tracepb.Span, want ...string) {
	t.Helper()
	got := eventNames(s)
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("%s: no %s event; events %v", s.GetName(), w, got)
		}
	}
}

// requireNotInPayloads fails if any request the receiver got holds one of the values.
func requireNotInPayloads(t *testing.T, r *otlptest.Receiver, what string, values ...string) {
	t.Helper()
	for _, body := range r.Raw() {
		for _, v := range values {
			if v != "" && bytes.Contains(body, []byte(v)) {
				t.Errorf("an OTLP payload holds the %s %q", what, v)
			}
		}
	}
}

// exemplarTraces returns the trace ids of the exemplars of every data point of the
// histogram name, and whether the metric arrived at all with the boot id as
// service.instance.id.
func exemplarTraces(r *otlptest.Receiver, name, bootID string) (traces []string, seen bool) {
	for _, rm := range r.Metrics() {
		if id, _ := attrString(rm.GetResource().GetAttributes(), "service.instance.id"); id != bootID {
			continue
		}
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				if m.GetName() != name {
					continue
				}
				seen = true
				for _, dp := range m.GetHistogram().GetDataPoints() {
					for _, ex := range dp.GetExemplars() {
						traces = append(traces, hexID(ex.GetTraceId()))
					}
				}
			}
		}
	}
	return traces, seen
}

// TestOTelEndToEnd: an edge exporting every signal to an in-process OTLP receiver. An
// outbound answered, recorded call sent with the consumer's traceparent continues the
// consumer's trace (X-Gossip-Trace-Id says so), and the receiver holds its span tree
// (control server span → call → sip.invite, media_ws.connect, callback.deliver,
// recording.*), with the call's events; the callbacks and the media upgrade carry
// traceparent children of those spans; the log records (with "call ended") and a call
// histogram's exemplar carry the same trace id, under the boot id as service.instance.id.
// An inbound call is a trace of its own (call → sip.invite, inbound.offer, ...). No phone
// number and no secret reaches the receiver.
func TestOTelEndToEnd(t *testing.T) {
	t.Parallel()
	r := otlptest.NewReceiver(t)
	ec := otelEdgeConfig(t, r.URL(), nil)
	e := newEdge(t, ec)
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.71"})
	e.putTrunk(e.agencyCtl, "otel", trunkSpec(tr, "udp"))
	secrets := append([]string{adminTok, e.agency.Token(), e.voice.Token()}, e.agency.Secrets()...)
	var numbers []string

	t.Run("outbound", func(t *testing.T) {
		const n = "+919820000071"
		numbers = append(numbers, n)
		tr.SetScript(n, answered(100*time.Millisecond, 1500*time.Millisecond))
		req := dialReq(e.agency, "otel", n, "otel-out")
		req.Record = ptr(true)
		c, hdr := dialTraced(t, e.agencyCtl, req)
		if got := hdr.Get(telemetry.HeaderTraceID); got != consumerTraceID {
			t.Errorf("%s = %q, want the consumer's trace %s", telemetry.HeaderTraceID, got, consumerTraceID)
		}
		s, err := e.agency.WaitStream(ctxT(t, 10*time.Second), "otel-out")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("media")); err != nil {
			t.Fatalf("no trunk audio: %v", err)
		}
		if err := s.PlayAudio(ctxT(t, 5*time.Second), 400, 160, fakeconsumer.SilenceByte); err != nil {
			t.Fatal(err)
		}
		hangup(t, e.agency, c.Id, "completed", "", "remote")
		if _, err := e.agency.WaitEvent(ctxT(t, 15*time.Second), c.Id, "recording"); err != nil {
			t.Fatalf("no recording callback: %v", err)
		}

		// The call span ends at teardown; the hangup and recording deliveries end later.
		var spans []*tracepb.Span
		r.WaitFor(t, 15*time.Second, func() bool {
			spans = traceSpans(r, consumerTraceID)
			return spanWith(spans, "call", "call_id", c.Id) != nil &&
				spanWith(spans, "callback.deliver", "event", "hangup") != nil &&
				spanWith(spans, "callback.deliver", "event", "recording") != nil &&
				spanWith(spans, "recording.upload", "", "") != nil
		})
		post := spanWith(spans, "POST /v1/calls", "", "")
		call := spanWith(spans, "call", "call_id", c.Id)
		if post == nil {
			t.Fatalf("no POST /v1/calls span in the consumer's trace; spans %d", len(spans))
		}
		if hexID(post.GetParentSpanId()) != consumerSpanID || post.GetKind() != tracepb.Span_SPAN_KIND_SERVER {
			t.Errorf("POST span parent %x kind %v, want the consumer's span %s, SERVER", post.GetParentSpanId(), post.GetKind(), consumerSpanID)
		}
		if route, _ := attrString(post.GetAttributes(), "http.route"); route != "/v1/calls" {
			t.Errorf("http.route %q", route)
		}
		requireChild(t, "call", call, post)
		requireChild(t, "sip.invite", spanWith(spans, "sip.invite", "", ""), call)
		requireChild(t, "media_ws.connect", spanWith(spans, "media_ws.connect", "outcome", "open"), call)
		requireChild(t, "recording.finalise", spanWith(spans, "recording.finalise", "", ""), call)
		requireChild(t, "recording.upload", spanWith(spans, "recording.upload", "outcome", "ok"), call)
		for _, ev := range []string{"ringing", "answer", "hangup"} {
			requireChild(t, "callback.deliver "+ev, spanWith(spans, "callback.deliver", "event", ev), call)
		}
		// The recording callback follows the upload that stored the file.
		requireChild(t, "callback.deliver recording", spanWith(spans, "callback.deliver", "event", "recording"),
			spanWith(spans, "recording.upload", "outcome", "ok"))
		requireEvents(t, call, "sip.invite.sent", "sip.ringing", "sip.answered", "sip.ack", "media_ws.open",
			"rtp.started", "rtp.first_in", "rtp.first_out", "recording.started", "sip.bye.received", "call.ended")
		requireEvents(t, spanWith(spans, "sip.invite", "", ""), "sip.provisional", "sip.final")
		for _, k := range []string{"status", "answered", "talk_ms", "rtp_packets_in", "to_masked"} {
			if _, ok := attrString(call.GetAttributes(), k); !ok {
				t.Errorf("call span has no %s", k)
			}
		}

		// The consumer saw our spans as the parents of its requests.
		requireTraceParent(t, "media upgrade", s.Header().Get("traceparent"), consumerTraceID, spansNamed(spans, "media_ws.connect"))
		evs := e.agency.Events(c.Id)
		if len(evs) < 4 {
			t.Errorf("only %d callbacks", len(evs))
		}
		for _, ev := range evs {
			requireTraceParent(t, "callback "+ev.Event, ev.Header.Get("traceparent"), consumerTraceID, spansNamed(spans, "callback.deliver"))
		}

		// Logs: the call's records carry its trace id, "call ended" among them.
		r.WaitFor(t, 10*time.Second, func() bool {
			for _, lr := range r.LogRecords() {
				if lr.GetBody().GetStringValue() == "call ended" && hexID(lr.GetTraceId()) == consumerTraceID {
					return true
				}
			}
			return false
		})
		callLogs := 0
		for _, lr := range r.LogRecords() {
			if id, _ := attrString(lr.GetAttributes(), "call_id"); id == c.Id {
				callLogs++
				if hexID(lr.GetTraceId()) != consumerTraceID {
					t.Errorf("log %q of the call has trace %x", lr.GetBody().GetStringValue(), lr.GetTraceId())
				}
			}
		}
		if callLogs == 0 {
			t.Error("no log record with the call's call_id")
		}

		// Metrics: a call histogram, its exemplar in the call's trace.
		r.WaitFor(t, 10*time.Second, func() bool {
			ex, _ := exemplarTraces(r, "sip_answer_delay_seconds", ec.bootID)
			return slices.Contains(ex, consumerTraceID)
		})
		for _, name := range []string{"sip_post_dial_delay_seconds", "sip_setup_to_first_audio_seconds"} {
			if _, seen := exemplarTraces(r, name, ec.bootID); !seen {
				t.Errorf("metric %s not exported", name)
			}
		}
		for _, rs := range r.ResourceSpans() {
			attrs := rs.GetResource().GetAttributes()
			if id, _ := attrString(attrs, "service.instance.id"); id != ec.bootID {
				t.Errorf("span resource service.instance.id %q, want the boot id %s", id, ec.bootID)
			}
			if name, _ := attrString(attrs, "service.name"); name != "gossip-e2e" {
				t.Errorf("span resource service.name %q", name)
			}
		}
	})

	t.Run("inbound", func(t *testing.T) {
		const did, caller = "+918000000071", "+919812300071"
		numbers = append(numbers, did, caller)
		url := e.agency.OfferURLFor("otel-in")
		if code := putDID(t, e.agencyCtl, did, api.DidPutRequest{TrunkId: "otel", OfferUrl: &url}); code != http.StatusCreated {
			t.Fatalf("PUT DID: %d", code)
		}
		e.agency.SetOfferPolicyFor("otel-in", e.agency.Stream(fakeconsumer.StreamOptions{Label: "otel-in-stream"}))
		cl, err := tr.Dial(ctxT(t, 10*time.Second), simtrunk.DialOptions{Target: e.app.SIPAddr(sip.UDP).String(), To: did, From: caller})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cl.WaitState(ctxT(t, 10*time.Second), func(s simtrunk.CallState) bool { return s.Acked || s.FinalCode >= 300 }); err != nil {
			t.Fatal(err)
		}
		s, err := e.agency.WaitStream(ctxT(t, 10*time.Second), "otel-in-stream")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("media")); err != nil {
			t.Fatalf("no caller audio: %v", err)
		}
		if err := cl.Bye(ctxT(t, 5*time.Second), 16); err != nil {
			t.Fatal(err)
		}
		st := inboundStatus(t, e.agency, did)
		if st.Status() != "completed" {
			t.Fatalf("inbound-status %s", st.Body)
		}

		var call *tracepb.Span
		var spans []*tracepb.Span
		r.WaitFor(t, 15*time.Second, func() bool {
			call = spanWith(r.Spans(), "call", "call_id", st.CallID)
			if call == nil {
				return false
			}
			spans = traceSpans(r, hexID(call.GetTraceId()))
			return spanWith(spans, "callback.deliver", "event", "inbound-status") != nil
		})
		traceID := hexID(call.GetTraceId())
		if len(call.GetParentSpanId()) != 0 || call.GetKind() != tracepb.Span_SPAN_KIND_SERVER {
			t.Errorf("inbound call span: parent %x kind %v, want a SERVER root", call.GetParentSpanId(), call.GetKind())
		}
		if traceID == consumerTraceID {
			t.Error("the inbound call joined the outbound call's trace")
		}
		requireChild(t, "sip.invite", spanWith(spans, "sip.invite", "", ""), call)
		requireChild(t, "inbound.offer", spanWith(spans, "inbound.offer", "outcome", "answered"), call)
		requireChild(t, "media_ws.connect", spanWith(spans, "media_ws.connect", "outcome", "open"), call)
		requireChild(t, "callback.deliver", spanWith(spans, "callback.deliver", "event", "inbound-status"), call)
		requireEvents(t, call, "sip.invite.sent", "sip.answered", "sip.ack", "media_ws.open", "sip.bye.received", "call.ended")
		if d, _ := attrString(call.GetAttributes(), "direction"); d != "inbound" {
			t.Errorf("direction %q", d)
		}
		for _, ev := range e.agency.Events(st.CallID) {
			from := spansNamed(spans, "callback.deliver")
			if ev.Offer {
				from = spansNamed(spans, "inbound.offer")
			}
			requireTraceParent(t, "inbound "+ev.Event, ev.Header.Get("traceparent"), traceID, from)
		}
		requireTraceParent(t, "inbound media upgrade", s.Header().Get("traceparent"), traceID, spansNamed(spans, "media_ws.connect"))
	})

	// No span or metric holds a full number (spans carry masked ones; log lines keep theirs,
	// ADR 0036 §3), and nothing the receiver got holds a secret.
	var tm [][]byte
	for _, rs := range r.ResourceSpans() {
		b, _ := proto.Marshal(rs)
		tm = append(tm, b)
	}
	for _, rm := range r.Metrics() {
		b, _ := proto.Marshal(rm)
		tm = append(tm, b)
	}
	for _, n := range numbers {
		for _, b := range tm {
			if bytes.Contains(b, []byte(strings.TrimPrefix(n, "+"))) {
				t.Errorf("a span or metric holds the number %s", n)
			}
		}
	}
	requireNotInPayloads(t, r, "secret", secrets...)
	spancheck.NoPersonalData(t, readOnlySpans(r.Spans()), "call_id", "sip_call_id", "stream_id", "request_id", "event_id") // ADR 0036
}

// readOnlySpans converts received spans for spancheck: names, string attributes and events.
func readOnlySpans(in []*tracepb.Span) []sdktrace.ReadOnlySpan {
	attrs := func(kvs []*commonpb.KeyValue) []attribute.KeyValue {
		var out []attribute.KeyValue
		for _, kv := range kvs {
			v := kv.GetValue()
			switch {
			case v.GetArrayValue() != nil:
				var ss []string
				for _, e := range v.GetArrayValue().GetValues() {
					ss = append(ss, e.GetStringValue())
				}
				out = append(out, attribute.StringSlice(kv.GetKey(), ss))
			case v.GetStringValue() != "":
				out = append(out, attribute.String(kv.GetKey(), v.GetStringValue()))
			}
		}
		return out
	}
	stubs := make(tracetest.SpanStubs, 0, len(in))
	for _, s := range in {
		st := tracetest.SpanStub{Name: s.GetName(), Attributes: attrs(s.GetAttributes())}
		for _, e := range s.GetEvents() {
			st.Events = append(st.Events, sdktrace.Event{Name: e.GetName(), Attributes: attrs(e.GetAttributes())})
		}
		stubs = append(stubs, st)
	}
	return stubs.Snapshots()
}

// sumMetric sums every series of name on the Prometheus page whose labels contain every
// fragment.
func sumMetric(text, name string, labels ...string) float64 {
	var sum float64
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, name+"{") {
			continue
		}
		ok := true
		for _, l := range labels {
			ok = ok && strings.Contains(line, l)
		}
		var v float64
		if _, err := fmt.Sscan(line[strings.LastIndexByte(line, ' ')+1:], &v); ok && err == nil {
			sum += v
		}
	}
	return sum
}

// closedEndpoint is an http URL on a loopback port nothing listens on.
func closedEndpoint(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return "http://" + addr
}

// TestOTelCollectorDown: with the collector refusing connections, answering 503 or
// black-holing requests, calls still complete with POST /v1/calls answered promptly, the
// losses are counted in gossip_otel_dropped_total and gossip_otel_export_failures_total,
// the queues stay within their bound, and Stop ends within the HTTP shutdown budget that
// the OTLP flush shares.
func TestOTelCollectorDown(t *testing.T) {
	t.Parallel()
	const queue = 64
	cases := []struct {
		name     string
		endpoint func(t *testing.T) string
		failure  string
	}{
		{"refused", closedEndpoint, telemetry.FailureUnavailable},
		{"unavailable_503", func(t *testing.T) string {
			r := otlptest.NewReceiver(t)
			r.SetStatus(http.StatusServiceUnavailable)
			return r.URL()
		}, telemetry.FailureUnavailable},
		{"blackhole", func(t *testing.T) string {
			r := otlptest.NewReceiver(t)
			r.SetBlackhole(true)
			return r.URL()
		}, telemetry.FailureTimeout},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ec := otelEdgeConfig(t, tc.endpoint(t), func(o *telemetry.OTelOptions) {
				o.SpanQueue, o.LogQueue, o.MaxBatch = queue, queue, 16
				o.ExportTimeout = 500 * time.Millisecond
			})
			e := newEdge(t, ec)
			tr := newTrunk(t, simtrunk.Options{IP: fmt.Sprintf("127.0.0.%d", 72+i)})
			e.putTrunk(e.agencyCtl, "otel", trunkSpec(tr, "udp"))

			const calls = 8
			type result struct {
				id      string
				latency time.Duration
			}
			done := make(chan result, calls)
			for k := range calls {
				n := fmt.Sprintf("+9198270%02d%03d", i, k)
				tr.SetScript(n, answered(50*time.Millisecond, 700*time.Millisecond))
				go func() {
					start := time.Now()
					c, _ := dialTraced(t, e.agencyCtl, dialReq(e.agency, "otel", n, n))
					done <- result{c.Id, time.Since(start)}
				}()
			}
			for range calls {
				res := <-done
				if res.latency > 2*time.Second {
					t.Errorf("POST /v1/calls took %s with the collector down", res.latency)
				}
				hangup(t, e.agency, res.id, "completed", "", "remote")
			}

			eventually(t, 15*time.Second, "export failures and drops on /metrics", func() bool {
				m := e.metrics(t)
				return sumMetric(m, "gossip_otel_export_failures_total", `reason="`+tc.failure+`"`) > 0 &&
					sumMetric(m, "gossip_otel_dropped_total") > 0
			})
			m := e.metrics(t)
			for _, comp := range []string{telemetry.SignalTraces, telemetry.SignalLogs} {
				if q := metricValue(m, "gossip_otel_queue_items", `component="`+comp+`"`); q < 0 || q > queue {
					t.Errorf("%s queue %v, bound %d", comp, q, queue)
				}
			}
			t.Logf("dropped %v (queue_full %v, export_failed %v), failures %v",
				sumMetric(m, "gossip_otel_dropped_total"), sumMetric(m, "gossip_otel_dropped_total", `reason="queue_full"`),
				sumMetric(m, "gossip_otel_dropped_total", `reason="export_failed"`), sumMetric(m, "gossip_otel_export_failures_total"))

			start := time.Now()
			e.stop()
			if d := time.Since(start); d > app.HTTPShutdownTimeout+3*time.Second {
				t.Errorf("Stop took %s with the collector down (budget %s)", d, app.HTTPShutdownTimeout)
			}
			for _, s := range ec.otel.Stats() {
				if s.Queued != -1 && s.Queued > queue {
					t.Errorf("%s: %d queued after Stop", s.Signal, s.Queued)
				}
			}
		})
	}
}

// TestOTelDisabledSendsNothing: with every OTLP option set but the switch off, NewOTel
// builds nothing, and an edge that places a call and stops sends nothing to the endpoint
// (mutation guard M30 end to end).
func TestOTelDisabledSendsNothing(t *testing.T) {
	t.Parallel()
	r := otlptest.NewReceiver(t)
	otl, err := telemetry.NewOTel(context.Background(), telemetry.OTelOptions{
		Enabled: false, Endpoint: r.URL(), Traces: true, Metrics: true, Logs: true,
		Resource:       telemetry.ResourceOptions{ServiceName: "gossip-e2e", InstanceID: "boot_off"},
		MetricInterval: 100 * time.Millisecond, SpanInterval: 100 * time.Millisecond, LogInterval: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if otl != nil {
		t.Error("NewOTel built an exporter with the switch off")
	}
	log := telemetry.NewLogger(telemetry.LogOptions{Stdout: io.Discard, OTel: otl})
	e := newEdge(t, edgeConfig{otel: otl, logger: log})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.75"})
	e.putTrunk(e.agencyCtl, "otel", trunkSpec(tr, "udp"))
	const n = "+919820000075"
	tr.SetScript(n, answered(50*time.Millisecond, 500*time.Millisecond))
	c, hdr := dialTraced(t, e.agencyCtl, dialReq(e.agency, "otel", n, n))
	if got := hdr.Get(telemetry.HeaderTraceID); got != "" {
		t.Errorf("%s %q with OTLP off", telemetry.HeaderTraceID, got)
	}
	hangup(t, e.agency, c.Id, "completed", "", "remote")
	for _, ev := range e.agency.Events(c.Id) {
		if tp := ev.Header.Get("traceparent"); tp != "" {
			t.Errorf("callback %s carries traceparent %q with OTLP off", ev.Event, tp)
		}
	}
	e.stop()
	if n := len(r.Raw()); n != 0 {
		t.Errorf("the endpoint got %d requests with OTLP off", n)
	}
}
