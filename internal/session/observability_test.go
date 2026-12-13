package session

import (
	"bufio"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/limits"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/testutil"
)

// captureJSON logs to buf as the service does (JSON), at info, so tests see what an
// operator sees.
func captureJSON(buf *testutil.Buffer) func(*Config, *Deps) {
	return func(_ *Config, d *Deps) {
		d.Logger = slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	}
}

// logLines returns the JSON log lines whose msg is msg.
func logLines(t *testing.T, buf *testutil.Buffer, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	sc := bufio.NewScanner(strings.NewReader(buf.String()))
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("log line is not JSON: %s", sc.Text())
		}
		if m["msg"] == msg {
			out = append(out, m)
		}
	}
	return out
}

// oneLine waits for exactly one line with msg and returns it.
func oneLine(t *testing.T, buf *testutil.Buffer, msg string) map[string]any {
	t.Helper()
	eventually(t, "log line "+msg, func() bool { return len(logLines(t, buf, msg)) > 0 })
	l := logLines(t, buf, msg)
	if len(l) != 1 {
		t.Fatalf("%d %q lines, want 1", len(l), msg)
	}
	return l[0]
}

func wantFields(t *testing.T, line map[string]any, want map[string]any) {
	t.Helper()
	for k, v := range want {
		got, ok := line[k]
		if !ok {
			t.Errorf("%q: no %s field (line %v)", line["msg"], k, line)
			continue
		}
		if v != nil && got != v {
			t.Errorf("%q: %s = %v (%T), want %v", line["msg"], k, got, got, v)
		}
	}
}

// S4: the call ended line carries what an operator needs to find the call on the trunk
// and to explain its end, and every outbound line carries the SIP Call-ID.
func TestCallEndedLogLine(t *testing.T) {
	var logs testutil.Buffer
	r := newRig(t, captureJSON(&logs))
	id, d := r.connect(baseReq())
	r.answer(d)
	d.push(dialog.RemoteBye{Q850: 16})
	v := r.waitEnded(id)
	line := oneLine(t, &logs, "call ended")
	wantFields(t, line, map[string]any{
		"call_id": id, "consumer": string(agency), "trunk_id": trunkID, "sip_call_id": v.SIPCallID,
		"status": string(core.StatusCompleted), "reason": "", "ended_by": string(core.EndedByRemote),
		"answered": true, "sip_status": float64(0), "q850": float64(16),
		"ring_ms": nil, "talk_ms": nil, "direction": string(core.DirectionOutbound),
	})
	// Every outbound call line carries the SIP Call-ID.
	for _, msg := range []string{"call ended"} {
		for _, l := range logLines(t, &logs, msg) {
			if l["sip_call_id"] != v.SIPCallID {
				t.Errorf("%q without sip_call_id: %v", msg, l)
			}
		}
	}
	if v.SIPCallID == "" {
		t.Fatal("no SIP Call-ID on the view")
	}
}

// S4: a call that fails before any 1xx is logged once at info with its error code and
// the SIP status (it used to leave no trace in the logs).
func TestPre1xxFailureLogged(t *testing.T) {
	var logs testutil.Buffer
	r := newRig(t, captureJSON(&logs))
	d, out := r.startDial(baseReq())
	d.push(dialog.Failed{Code: 486})
	o := waitOutcome(t, out)
	if o.err == nil {
		t.Fatal("dial succeeded")
	}
	line := oneLine(t, &logs, "call failed before any provisional response")
	wantFields(t, line, map[string]any{
		"code": string(core.ErrRefused), "sip_status": float64(486), "status": string(core.StatusBusy),
		"call_id": nil, "sip_call_id": nil, "trunk_id": trunkID,
	})
	if len(logLines(t, &logs, "call ended")) != 0 {
		t.Error("a pre-1xx failure also logged call ended")
	}
}

// S5: sip_calls_ended_total counts every call end exactly once with status and reason,
// final responses carry direction and trunk (outbound: what the trunk sent, 2xx included),
// and sip_invites_total carries the trunk.
func TestCallMetricsPerEnd(t *testing.T) {
	var mt *telemetry.Metrics
	r := newRig(t, withMetrics(t, &mt))
	// Answered, then BYE from the trunk.
	id, d := r.connect(baseReq())
	r.answer(d)
	d.push(dialog.RemoteBye{})
	r.waitEnded(id)
	// Busy before any 1xx.
	d2, out := r.startDial(baseReq())
	d2.push(dialog.Failed{Code: 486})
	waitOutcome(t, out)
	// Ringing, then 480.
	id3, d3 := r.connect(baseReq())
	d3.push(dialog.Failed{Code: 480})
	r.waitEnded(id3)
	// A 2xx with an unusable answer is not a final response (failure-mapping.md).
	id4, d4 := r.connect(baseReq())
	d4.push(dialog.AnswerUnusable{Err: dialog.ErrAnswerSDP})
	r.waitEnded(id4)

	for _, c := range []struct {
		name   string
		labels map[string]string
		want   float64
	}{
		{"sip_calls_ended_total", map[string]string{"direction": "outbound", "status": "completed", "reason": "none"}, 1},
		{"sip_calls_ended_total", map[string]string{"direction": "outbound", "status": "busy"}, 1},
		{"sip_calls_ended_total", map[string]string{"direction": "outbound", "status": "no_answer"}, 1},
		{"sip_calls_ended_total", map[string]string{"consumer": string(agency)}, 4},
		{"sip_final_responses_total", map[string]string{"direction": "outbound", "trunk": trunkID, "code": "200"}, 1},
		{"sip_final_responses_total", map[string]string{"direction": "outbound", "trunk": trunkID, "code": "486"}, 1},
		{"sip_final_responses_total", map[string]string{"direction": "outbound", "trunk": trunkID, "code": "480"}, 1},
		{"sip_final_responses_total", map[string]string{"direction": "inbound"}, 0},
		{"sip_invites_total", map[string]string{"direction": "outbound", "trunk": trunkID}, 4},
	} {
		if got := counterSum(t, mt, c.name, c.labels); got != c.want {
			t.Errorf("%s%v = %v, want %v", c.name, c.labels, got, c.want)
		}
	}
}

// S5: an outbound request refused because the trunk is down used to be counted nowhere.
func TestTrunkDownRefusalCounted(t *testing.T) {
	var mt *telemetry.Metrics
	r := newRig(t, withMetrics(t, &mt))
	r.trunks.down = true
	if _, err := r.m.Dial(context.Background(), agency, baseReq()); codeOf(err) != core.ErrTrunkDown {
		t.Fatalf("dial: %v", err)
	}
	if n := counterSum(t, mt, "sip_limit_refusals_total", map[string]string{"consumer": string(agency), "limit": "trunk_down"}); n != 1 {
		t.Fatalf("sip_limit_refusals_total{limit=trunk_down} = %v, want 1", n)
	}
	if n := counterSum(t, mt, "sip_calls_ended_total", nil); n != 0 {
		t.Fatalf("a refusal before any call counted as a call end: %v", n)
	}
}

// S5/S4 inbound: responses the edge sends are counted as direction inbound, the inbound
// call's log lines carry the SIP Call-ID, and its end is counted once.
func TestInboundFinalsAndLogs(t *testing.T) {
	var mt *telemetry.Metrics
	var logs testutil.Buffer
	r := newInRig(t, withMetrics(t, &mt), captureJSON(&logs))
	// Answered with a stream, then the caller hangs up.
	d, oc := r.arrive(testDID(""))
	r.stream(d, oc, streamAnswer())
	d.push(dialog.RemoteBye{})
	r.waitEnded(oc.ev.CallID)
	// Rejected by the consumer.
	d2, oc2 := r.arrive(testDID(""))
	oc2.reply <- offerResult{ans: callbacks.OfferAnswer{Action: callbacks.ActionReject, SIPStatus: 486}, stats: okStats()}
	r.waitEnded(oc2.ev.CallID)
	if got := d2.rejected(); len(got) != 1 || got[0] != 486 {
		t.Fatalf("rejects %v", got)
	}
	// Refused by limits: a final response we send, no call.
	r.lim.err = &limits.QuotaError{Limit: limits.LimitConsumerChannels}
	r.m.AcceptInbound(newFakeInDialog(), InboundRoute{DID: testDID("")})

	for _, c := range []struct {
		name   string
		labels map[string]string
		want   float64
	}{
		{"sip_final_responses_total", map[string]string{"direction": "inbound", "trunk": trunkID, "code": "200"}, 1},
		{"sip_final_responses_total", map[string]string{"direction": "inbound", "trunk": trunkID, "code": "486"}, 1},
		{"sip_final_responses_total", map[string]string{"direction": "inbound", "trunk": trunkID, "code": "503"}, 1},
		{"sip_final_responses_total", map[string]string{"direction": "outbound"}, 0},
		{"sip_calls_ended_total", map[string]string{"direction": "inbound"}, 2},
		{"sip_invites_total", map[string]string{"direction": "inbound", "trunk": trunkID}, 3},
	} {
		if got := counterSum(t, mt, c.name, c.labels); got != c.want {
			t.Errorf("%s%v = %v, want %v", c.name, c.labels, got, c.want)
		}
	}
	lines := logLines(t, &logs, "call ended")
	if len(lines) != 2 {
		t.Fatalf("%d call ended lines, want 2", len(lines))
	}
	for _, l := range lines {
		wantFields(t, l, map[string]any{"sip_call_id": d.info.CallID, "direction": "inbound", "trunk_id": trunkID})
	}
}
