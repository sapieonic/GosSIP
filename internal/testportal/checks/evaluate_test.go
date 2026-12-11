package checks

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"strings"
	"testing"

	"github.com/sapieonic/gossip/api"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

// mappingRow is one call_outcomes or pre_1xx_errors row of failure-mapping.json.
type mappingRow struct {
	ID              string  `json:"id"`
	SIPStatus       *int    `json:"sip_status"`
	Q850            *int    `json:"q850"`
	ExpectStatus    string  `json:"expect_status"`
	ExpectReason    *string `json:"expect_reason"`
	ExpectEndedBy   string  `json:"expect_ended_by"`
	ExpectAnswered  bool    `json:"expect_answered"`
	ExpectHTTP      int     `json:"expect_http_status"`
	ExpectCode      string  `json:"expect_error_code"`
	ExpectErrSIP    *int    `json:"expect_error_sip_status"`
	ExpectCallStat  string  `json:"expect_call_status"`
	ExpectCallReasn *string `json:"expect_call_reason"`
}

func mappingRows(t *testing.T) map[string]mappingRow {
	t.Helper()
	b, err := fs.ReadFile(api.Files, "fixtures/failure-mapping.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		CallOutcomes []mappingRow `json:"call_outcomes"`
		Pre1xx       []mappingRow `json:"pre_1xx_errors"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	out := map[string]mappingRow{}
	for _, r := range doc.CallOutcomes {
		out[r.ID] = r
	}
	for _, r := range doc.Pre1xx {
		r.ExpectHTTP = max(r.ExpectHTTP, 1) // marks a pre-1xx row
		out[r.ID] = r
	}
	return out
}

// goodMedia is a call that did everything a check may ask beyond its final fields.
func goodMedia() (model.CallView, []model.Event) {
	v := model.CallView{ID: "call_1", WS: model.WSSummary{Counts: map[string]int{
		"in:start": 1, "in:media": 500, "out:media": 500, "in:dtmf": 4,
	}}}
	evs := []model.Event{
		{Kind: model.EventControl, Name: DialEventName, HTTPStatus: 201, Raw: json.RawMessage(`{"response":{"id":"call_1"}}`)},
		{Kind: model.EventCallback, Name: "ringing", Sig: model.SigValid, Trusted: true},
		{Kind: model.EventCallback, Name: "answer", Sig: model.SigValid, Trusted: true},
		{Kind: model.EventOffer, Name: "inbound-offer", Sig: model.SigValid, Trusted: true},
	}
	return v, evs
}

// fromRow builds the call (or the failed dial) a failure-mapping row describes.
func fromRow(r mappingRow) (model.CallView, []model.Event) {
	v, evs := goodMedia()
	if r.ExpectCode != "" { // pre-1xx error: the dial fails, no callbacks
		v.WS = model.WSSummary{}
		body := map[string]any{"error": map[string]any{
			"code": r.ExpectCode, "message": "x", "sip_status": r.ExpectErrSIP, "retry_after_s": nil,
			"details": map[string]any{"call_id": "call_1", "q850": r.Q850, "call_status": r.ExpectCallStat, "call_reason": r.ExpectCallReasn},
		}}
		raw, _ := json.Marshal(map[string]any{"request": map[string]any{}, "status": r.ExpectHTTP, "response": body})
		return v, []model.Event{{Kind: model.EventControl, Name: DialEventName, HTTPStatus: r.ExpectHTTP, Raw: raw}}
	}
	v.Final = &model.Final{Status: r.ExpectStatus, Reason: r.ExpectReason, EndedBy: r.ExpectEndedBy,
		Answered: r.ExpectAnswered, SIPStatus: r.SIPStatus, Q850: r.Q850, TalkMS: LongCallTalkMS + 1}
	if !r.ExpectAnswered {
		v.WS = model.WSSummary{}
		v.Final.TalkMS = 0
	}
	return v, evs
}

// TestEvaluateFromFailureMapping runs every failure-mapping.json row a check names through
// Evaluate: each must match.
func TestEvaluateFromFailureMapping(t *testing.T) {
	all := mappingRows(t)
	for _, c := range Catalogue() {
		for _, id := range c.MappingRows {
			t.Run(c.ID+"/"+id, func(t *testing.T) {
				r, ok := all[id]
				if !ok {
					t.Fatalf("no row %s", id)
				}
				v, evs := fromRow(r)
				if got := Evaluate(c, v, evs); got.State != AutoMatch {
					t.Fatalf("Evaluate = %+v", got)
				}
			})
		}
	}
}

func TestEvaluateTable(t *testing.T) {
	all := mappingRows(t)
	check := func(id string) Check { c, _, _ := Lookup(id); return c }
	row := func(id string) (model.CallView, []model.Event) { return fromRow(all[id]) }
	type tc struct {
		name  string
		check Check
		build func() (model.CallView, []model.Event)
		state AutoState
		field string
	}
	cases := []tc{
		{"pending without final", check(IDBusy), goodMedia, AutoPending, ""},
		{"busy vs no answer", check(IDBusy), func() (model.CallView, []model.Event) { return row("final_480") }, AutoDiffers, "status"},
		{"busy vs 486 Q.850 21 (declined)", check(IDBusy), func() (model.CallView, []model.Event) { return row("final_486_q21") }, AutoDiffers, "status"},
		{"busy vs pre-1xx 404", check(IDBusy), func() (model.CallView, []model.Event) { return row("pre_404") }, AutoDiffers, "details.call_status"},
		{"answer vs pre-1xx refusal", check(IDAnswer), func() (model.CallView, []model.Event) { return row("pre_486") }, AutoDiffers, "http_status"},
		{"no_answer vs ring timeout from the remote", check(IDNoAnswer), func() (model.CallView, []model.Event) {
			v, e := row("ring_timeout")
			v.Final.EndedBy = "remote"
			return v, e
		}, AutoDiffers, "ended_by"},
		{"answer without media back", check(IDAnswer), func() (model.CallView, []model.Event) {
			v, e := row("consumer_bye")
			delete(v.WS.Counts, "out:media")
			return v, e
		}, AutoDiffers, "ws out:media"},
		{"answer without ringing", check(IDAnswer), func() (model.CallView, []model.Event) {
			v, e := row("consumer_bye")
			return v, e[2:]
		}, AutoDiffers, "callback ringing"},
		{"cancel with a socket", check(IDCancel), func() (model.CallView, []model.Event) {
			v, e := row("consumer_cancel")
			v.WS.Sockets = 1
			return v, e
		}, AutoDiffers, "ws sockets"},
		{"long call ended early", check(IDLongCall), func() (model.CallView, []model.Event) {
			v, e := row("consumer_bye")
			v.Final.TalkMS = 1000
			return v, e
		}, AutoDiffers, "talk_ms"},
		{"long call session expired", check(IDLongCall), func() (model.CallView, []model.Event) { return row("session_expired") }, AutoDiffers, "reason"},
		{"muted media timeout", check(IDMuted), func() (model.CallView, []model.Event) { return row("media_timeout") }, AutoDiffers, "reason"},
		{"dtmf without frames", check(IDDTMF), func() (model.CallView, []model.Event) {
			v, e := row("consumer_bye")
			delete(v.WS.Counts, "in:dtmf")
			return v, e
		}, AutoDiffers, "ws in:dtmf"},
		{"inbound routed without a valid offer", check(IDInboundRouted), func() (model.CallView, []model.Event) {
			v, e := row("in_remote_bye")
			e[3].Sig = model.SigInvalid
			return v, e
		}, AutoDiffers, "offer"},
		{"inbound rejected with another status", WithRejectStatus(check(IDInboundRejected), 486), func() (model.CallView, []model.Event) {
			return row("in_reject_603")
		}, AutoDiffers, "sip_status"},
		{"inbound timeout vs caller cancel", check(IDInboundTimeout), func() (model.CallView, []model.Event) { return row("in_caller_cancel") }, AutoDiffers, "status"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v, evs := c.build()
			got := Evaluate(c.check, v, evs)
			if got.State != c.state || got.Field != c.field {
				t.Fatalf("Evaluate = %+v, want %s %s", got, c.state, c.field)
			}
			if got.State == AutoDiffers && (got.Want == "" || got.Got == "") {
				t.Fatalf("differs without want/got: %+v", got)
			}
		})
	}
}

func TestObserve(t *testing.T) {
	all := mappingRows(t)
	v, evs := fromRow(all["final_486_q17"])
	v.Final.RingMS = 6210
	v.WS = model.WSSummary{Counts: map[string]int{"out:media": 2, "in:media": 3}}
	for _, d := range "12#" {
		evs = append(evs, model.Event{Kind: model.EventWS, Name: "dtmf", Raw: json.RawMessage(fmt.Sprintf(`{"event":"dtmf","digit":%q}`, string(d)))})
	}
	want := "busy / null / 486 / 17 / remote / false; ring 6210 ms, talk 0 ms; DTMF 12#; WS in:media 3, out:media 2"
	if got := Observe(v, evs); got != want {
		t.Fatalf("Observe =\n %s\nwant\n %s", got, want)
	}
	v, evs = fromRow(all["pre_486"])
	got := Observe(v, evs)
	for _, s := range []string{"POST /v1/calls 502 refused", "sip_status 486", "call_status busy / null"} {
		if !strings.Contains(got, s) {
			t.Fatalf("Observe = %q, missing %q", got, s)
		}
	}
	if got := Observe(model.CallView{}, nil); got != "not ended" {
		t.Fatalf("Observe(empty) = %q", got)
	}
}

// Outcomes the failure mapping allows beyond its example rows: a no-answer or switched-off
// number refused before any 1xx (502 with details.call_status), and a fallback clip ended
// by the caller or by a portal hang-up (failure-mapping §3, §4).
func TestEvaluateRefusalsAndFallbackEnds(t *testing.T) {
	all := mappingRows(t)
	check := func(id string) Check { c, _, _ := Lookup(id); return c }
	refused := func(status string) mappingRow {
		r := all["pre_404"]
		r.ExpectCallStat, r.ExpectCallReasn = status, nil
		return r
	}
	fallback := func(by string) mappingRow {
		r := all["in_offer_timeout_fallback"]
		r.ExpectEndedBy = by
		return r
	}
	for _, tc := range []struct {
		name string
		c    Check
		r    mappingRow
	}{
		{"no answer refused before 1xx", check(IDNoAnswer), refused("no_answer")},
		{"switched off refused no_answer", check(IDSwitchedOff), refused("no_answer")},
		{"switched off refused failed", check(IDSwitchedOff), refused("failed")},
		{"fallback ended by the caller", check(IDInboundTimeout), fallback("remote")},
		{"fallback ended by a portal hang-up", check(IDInboundTimeout), fallback("local")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, evs := fromRow(tc.r)
			if got := Evaluate(tc.c, v, evs); got.State != AutoMatch {
				t.Fatalf("Evaluate = %+v", got)
			}
		})
	}
}
