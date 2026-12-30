package sessionapi

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/control"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/session"
)

var tsRe = regexp.MustCompile(`"(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(\.\d+)?Z"`)

// contractJSON renders v as the control API does (timestamps in UTC with milliseconds).
func contractJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return tsRe.ReplaceAllFunc(b, func(m []byte) []byte {
		s := tsRe.FindSubmatch(m)
		frac := ".000"
		if len(s[2]) > 0 {
			frac = (string(s[2]) + "000")[:4]
		}
		return []byte(`"` + string(s[1]) + frac + `Z"`)
	})
}

func TestCallToAPIValidates(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 10, 15, 0, 0, time.UTC)
	ref := "lead-1"
	live := session.CallView{
		ID: "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7", Consumer: "agency", Direction: core.DirectionOutbound,
		State: core.StateRinging, To: "+919812345678", From: "+918045671234", TrunkID: "main",
		SIPCallID: "abc@198.51.100.7", ClientRef: &ref, Record: true, CreatedAt: t0, RingingAt: t0.Add(time.Second),
		Recording: &session.RecordingView{CallID: "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7", Status: session.RecordingRequested, RequestedAt: t0},
	}
	ended := live
	ended.State = core.StateEnded
	ended.Codec = "pcma"
	ended.AnsweredAt = t0.Add(9880 * time.Millisecond)
	ended.EndedAt = t0.Add(132345 * time.Millisecond)
	ended.Status, ended.EndedBy, ended.Answered = core.StatusCompleted, core.EndedByRemote, true
	ended.Q850, ended.HasQ850 = 16, true
	ended.Recording = &session.RecordingView{CallID: live.ID, Status: session.RecordingUploaded, RequestedAt: t0,
		StartedAt: ended.AnsweredAt, EndedAt: ended.EndedAt, DurationMS: 122465, HasDuration: true,
		Bucket: "agency-rec", Region: "ap-south-1", Key: "gossip/2026/12/08/x.wav"}
	busy := live
	busy.State, busy.Status, busy.EndedBy, busy.SIPStatus = core.StateEnded, core.StatusBusy, core.EndedByRemote, 486
	busy.EndedAt = t0.Add(3 * time.Second)
	busy.Recording = nil
	failed := busy
	failed.Status, failed.Reason, failed.SIPStatus = core.StatusFailed, core.ReasonNotSent, 0

	for name, v := range map[string]session.CallView{"live": live, "ended": ended, "busy": busy, "not_sent": failed} {
		t.Run(name, func(t *testing.T) {
			c := CallToAPI(v)
			if err := contract.ValidateComponent("Call", contractJSON(t, c)); err != nil {
				t.Fatalf("%v\n%s", err, contractJSON(t, c))
			}
		})
	}
	c := CallToAPI(ended)
	if *c.RingMs != 9880 || *c.TalkMs != 122465 || *c.DurationS != 123 || *c.Q850 != 16 || c.Reason != nil || *c.Recording.Bucket != "agency-rec" {
		t.Fatalf("ended %+v", c)
	}
	c = CallToAPI(live)
	if c.Status != nil || c.RingMs != nil || c.TalkMs != nil || c.Timings.EndedAt != nil || c.Recording.Bucket != nil {
		t.Fatalf("live %+v", c)
	}
	c = CallToAPI(failed)
	if *c.Reason != "not_sent" || *c.RingMs != 3000 || *c.TalkMs != 0 || c.SipStatus != nil {
		t.Fatalf("not_sent %+v", c)
	}
	if err := contract.ValidateComponent("CallRecording", contractJSON(t, RecordingToAPI(*ended.Recording))); err != nil {
		t.Fatal(err)
	}
}

// TestPre1xxErrorsThroughAdapter runs the pre_1xx_errors rows through the adapter's error
// conversion: code, HTTP status, sip_status, retry_after_s and details.
func TestPre1xxErrorsThroughAdapter(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "api", "fixtures", "failure-mapping.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Rows []struct {
			ID                   string                  `json:"id"`
			TransportResult      session.TransportResult `json:"transport_result"`
			SIPStatus            *int                    `json:"sip_status"`
			Q850                 *int                    `json:"q850"`
			RetryAfterHeader     *int                    `json:"retry_after_header"`
			ExpectErrorCode      core.ErrorCode          `json:"expect_error_code"`
			ExpectHTTPStatus     int                     `json:"expect_http_status"`
			ExpectErrorSIPStatus *int                    `json:"expect_error_sip_status"`
			ExpectRetryAfterS    *int                    `json:"expect_retry_after_s"`
			ExpectCallStatus     core.Status             `json:"expect_call_status"`
			ExpectCallReason     *core.Reason            `json:"expect_call_reason"`
		} `json:"pre_1xx_errors"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	for _, row := range f.Rows {
		t.Run(row.ID, func(t *testing.T) {
			p := session.Pre1xx{Transport: row.TransportResult}
			if row.SIPStatus != nil {
				p.SIPStatus = *row.SIPStatus
			}
			if row.Q850 != nil {
				p.Q850, p.HasQ850 = *row.Q850, true
			}
			if row.RetryAfterHeader != nil {
				p.RetryAfter, p.HasRetryAfter = *row.RetryAfterHeader, true
			}
			in := &session.Pre1xxFailure{CallID: "call_01KBZ3Y3A1B2C3D4E5F6G7H8J9", Pre1xx: p}
			var e *control.Error
			if !errors.As(dialError(in), &e) {
				t.Fatal("not a *control.Error")
			}
			if e.Code != row.ExpectErrorCode || e.Code.HTTPStatus() != row.ExpectHTTPStatus {
				t.Fatalf("code %s", e.Code)
			}
			if (row.ExpectErrorSIPStatus == nil) != (e.SIPStatus == 0) || (row.ExpectErrorSIPStatus != nil && *row.ExpectErrorSIPStatus != e.SIPStatus) {
				t.Fatalf("sip_status %d", e.SIPStatus)
			}
			if (row.ExpectRetryAfterS == nil) != (e.RetryAfterS == 0) || (row.ExpectRetryAfterS != nil && *row.ExpectRetryAfterS != e.RetryAfterS) {
				t.Fatalf("retry_after_s %d", e.RetryAfterS)
			}
			if e.Details["call_id"] != in.CallID || e.Details["call_status"] != string(row.ExpectCallStatus) {
				t.Fatalf("details %v", e.Details)
			}
			if !errors.Is(e, in) {
				t.Fatal("cause lost")
			}
		})
	}
	other := errors.New("x")
	if !errors.Is(dialError(other), other) {
		t.Fatal("other errors must pass through")
	}
}

func TestDialRequest(t *testing.T) {
	rt, md, rec, ref := 30, 600, true, "r"
	def, hang := "https://a/cb", "https://a/hangup"
	params := api.CommonStreamParams{"k": "v"}
	in := api.CallCreateRequest{
		To: "+919812345678", From: "+918045671234", TrunkId: "main", StreamUrl: "wss://a/s",
		RingTimeoutS: &rt, MaxDurationS: &md, Record: &rec, ClientRef: &ref, StreamParams: &params,
		CallbackUrls: &api.CommonCallbackUrls{Default: &def, Hangup: &hang},
	}
	out := DialRequest(in)
	if out.RingTimeout != 30*time.Second || out.MaxDuration != 600*time.Second || !out.Record || *out.ClientRef != "r" ||
		out.StreamParams["k"] != "v" || out.CallbackURLs.Default != def || out.CallbackURLs.Hangup != hang || out.CallbackURLs.Answer != "" {
		t.Fatalf("%+v", out)
	}
	if z := DialRequest(api.CallCreateRequest{}); z.RingTimeout != 0 || z.Record || z.StreamParams != nil {
		t.Fatalf("defaults %+v", z)
	}
}

func TestDrainToAPI(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	st := DrainToAPI(session.DrainStatus{StartedAt: t0, DeadlineAt: t0.Add(time.Minute), ActiveCalls: 2})
	if err := contract.ValidateComponent("DrainStatus", contractJSON(t, st)); err != nil {
		t.Fatal(err)
	}
}

// TestDialledPanicKeepsTheCallID: the call is live when its view is converted, so a panic
// there still says which call it is and that the INVITE left (ADR 0046).
func TestDialledPanicKeepsTheCallID(t *testing.T) {
	_, err := dialled(session.CallView{ID: "call_X"}, func(session.CallView) api.Call { panic("bug") })
	var e *control.Error
	if !errors.As(err, &e) || e.Code != core.ErrInternalError || !e.InviteMaybeSent || e.Details["call_id"] != "call_X" {
		t.Fatalf("error %+v", err)
	}
	if _, ok := core.AsPanic(e.Err); !ok {
		t.Errorf("cause %v", e.Err)
	}
	if c, err := dialled(session.CallView{ID: "call_X"}, func(v session.CallView) api.Call { return api.Call{Id: v.ID} }); err != nil || c.Id != "call_X" {
		t.Errorf("without a panic: %+v, %v", c, err)
	}
}
