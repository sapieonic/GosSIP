package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/sapieonic/gossip/internal/core"
)

type mapEntry struct {
	Status core.Status  `json:"status"`
	Reason *core.Reason `json:"reason"`
}

type fixture struct {
	Q850Map         map[string]mapEntry    `json:"q850_map"`
	Q850Generic     []int                  `json:"q850_generic"`
	SIPMap          map[string]mapEntry    `json:"sip_map"`
	SIPClassDefault map[string]mapEntry    `json:"sip_class_default"`
	ErrorHTTPStatus map[core.ErrorCode]int `json:"error_http_status"`
	CallOutcomes    []struct {
		ID             string         `json:"id"`
		Context        Ending         `json:"context"`
		Direction      core.Direction `json:"direction"`
		SIPStatus      *int           `json:"sip_status"`
		Q850           *int           `json:"q850"`
		ExpectStatus   core.Status    `json:"expect_status"`
		ExpectReason   *core.Reason   `json:"expect_reason"`
		ExpectEndedBy  core.EndedBy   `json:"expect_ended_by"`
		ExpectAnswered bool           `json:"expect_answered"`
	} `json:"call_outcomes"`
	Pre1xxErrors []struct {
		ID                   string          `json:"id"`
		TransportResult      TransportResult `json:"transport_result"`
		SIPStatus            *int            `json:"sip_status"`
		Q850                 *int            `json:"q850"`
		RetryAfterHeader     *int            `json:"retry_after_header"`
		ExpectErrorCode      core.ErrorCode  `json:"expect_error_code"`
		ExpectHTTPStatus     int             `json:"expect_http_status"`
		ExpectErrorSIPStatus *int            `json:"expect_error_sip_status"`
		ExpectRetryAfterS    *int            `json:"expect_retry_after_s"`
		ExpectCallStatus     core.Status     `json:"expect_call_status"`
		ExpectCallReason     *core.Reason    `json:"expect_call_reason"`
	} `json:"pre_1xx_errors"`
}

func loadFixture(t *testing.T) fixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "api", "fixtures", "failure-mapping.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f fixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.CallOutcomes) == 0 || len(f.Pre1xxErrors) == 0 {
		t.Fatal("fixture has no rows")
	}
	return f
}

func reasonOf(r *core.Reason) core.Reason {
	if r == nil {
		return core.ReasonNone
	}
	return *r
}

func intOf(p *int) (int, bool) {
	if p == nil {
		return 0, false
	}
	return *p, true
}

func TestClassifyCallOutcomes(t *testing.T) {
	f := loadFixture(t)
	for _, row := range f.CallOutcomes {
		t.Run(row.ID, func(t *testing.T) {
			code, _ := intOf(row.SIPStatus)
			q, hasQ := intOf(row.Q850)
			got := Classify(Outcome{Direction: row.Direction, Ending: row.Context, SIPStatus: code, Q850: q, HasQ850: hasQ})
			want := Result{Status: row.ExpectStatus, Reason: reasonOf(row.ExpectReason), EndedBy: row.ExpectEndedBy, Answered: row.ExpectAnswered}
			if got != want {
				t.Errorf("Classify = %+v, want %+v", got, want)
			}
		})
	}
}

func TestPre1xxErrors(t *testing.T) {
	f := loadFixture(t)
	for _, row := range f.Pre1xxErrors {
		t.Run(row.ID, func(t *testing.T) {
			code, _ := intOf(row.SIPStatus)
			q, hasQ := intOf(row.Q850)
			ra, hasRA := intOf(row.RetryAfterHeader)
			got := Pre1xxError(Pre1xx{Transport: row.TransportResult, SIPStatus: code, Q850: q, HasQ850: hasQ, RetryAfter: ra, HasRetryAfter: hasRA})
			wantSIP, _ := intOf(row.ExpectErrorSIPStatus)
			wantRA, _ := intOf(row.ExpectRetryAfterS)
			if got.Code != row.ExpectErrorCode || got.HTTPStatus != row.ExpectHTTPStatus ||
				got.SIPStatus != wantSIP || got.RetryAfterS != wantRA ||
				got.Call.Status != row.ExpectCallStatus || got.Call.Reason != reasonOf(row.ExpectCallReason) ||
				got.Call.Answered {
				t.Errorf("Pre1xxError = %+v, want code %s http %d sip %d ra %d call %s/%s",
					got, row.ExpectErrorCode, row.ExpectHTTPStatus, wantSIP, wantRA, row.ExpectCallStatus, reasonOf(row.ExpectCallReason))
			}
		})
	}
}

func TestRetryAfterClamp(t *testing.T) {
	tests := []struct {
		code, ra int
		has      bool
		want     int
	}{
		{429, 0, true, 1},
		{429, -5, true, 1},
		{429, 7200, true, 3600},
		{503, 0, true, 1},
		{503, 99999, true, 3600},
		{429, 0, false, 1},
		{503, 0, false, 0},
		{500, 30, true, 0},
	}
	for _, tt := range tests {
		got := Pre1xxError(Pre1xx{Transport: TransportResponse, SIPStatus: tt.code, RetryAfter: tt.ra, HasRetryAfter: tt.has})
		if got.RetryAfterS != tt.want {
			t.Errorf("%d ra=%d has=%v: RetryAfterS = %d, want %d", tt.code, tt.ra, tt.has, got.RetryAfterS, tt.want)
		}
	}
}

// TestMapsMatchFixture checks the Go tables against the JSON maps, so every
// code and cause is covered, not only those in test rows.
func TestMapsMatchFixture(t *testing.T) {
	f := loadFixture(t)
	for k, e := range f.Q850Map {
		q, _ := strconv.Atoi(k)
		sr, ok := q850Informative[q]
		if !ok || sr.status != e.Status || sr.reason != reasonOf(e.Reason) {
			t.Errorf("q850 %d: Go %+v, fixture %+v", q, sr, e)
		}
	}
	if len(q850Informative) != len(f.Q850Map) {
		t.Errorf("q850 table has %d entries, fixture %d", len(q850Informative), len(f.Q850Map))
	}
	for _, g := range f.Q850Generic {
		if _, ok := q850Informative[g]; ok {
			t.Errorf("generic cause %d is in table A", g)
		}
	}
	for k, e := range f.SIPMap {
		c, _ := strconv.Atoi(k)
		sr, ok := sipCodes[c]
		if !ok || sr.status != e.Status || sr.reason != reasonOf(e.Reason) {
			t.Errorf("sip %d: Go %+v, fixture %+v", c, sr, e)
		}
	}
	if len(sipCodes) != len(f.SIPMap) {
		t.Errorf("sip table has %d entries, fixture %d", len(sipCodes), len(f.SIPMap))
	}
	// Every code in 300-699 outside table B falls to its class default (no Q.850).
	for code := 300; code <= 699; code++ {
		if _, inB := f.SIPMap[strconv.Itoa(code)]; inB || code == 401 || code == 407 {
			continue
		}
		want := f.SIPClassDefault[strconv.Itoa(code/100)+"xx"]
		st, r := classifyFinal(code, 0, false)
		if st != want.Status || r != reasonOf(want.Reason) {
			t.Errorf("sip %d: %s/%s, want class default %+v", code, st, r, want)
		}
	}
	// Every cause outside table A leaves the SIP code in charge.
	for q := 0; q <= 127; q++ {
		if _, inA := f.Q850Map[strconv.Itoa(q)]; inA {
			continue
		}
		if st, r := classifyFinal(486, q, true); st != core.StatusBusy || r != core.ReasonNone {
			t.Errorf("486 with cause %d: %s/%s", q, st, r)
		}
	}
}

func TestErrorHTTPStatusCoversEveryCode(t *testing.T) {
	f := loadFixture(t)
	for _, c := range core.ErrorCodes() {
		want, ok := f.ErrorHTTPStatus[c]
		if !ok {
			t.Errorf("error_http_status lacks %s", c)
			continue
		}
		if c.HTTPStatus() != want {
			t.Errorf("%s: Go %d, fixture %d", c, c.HTTPStatus(), want)
		}
	}
	if len(f.ErrorHTTPStatus) != len(core.ErrorCodes()) {
		t.Errorf("fixture lists %d codes, Go %d", len(f.ErrorHTTPStatus), len(core.ErrorCodes()))
	}
}

func TestClassifyEdgeCases(t *testing.T) {
	if got := Classify(Outcome{Ending: "bogus"}); got.Reason != core.ReasonInternalError || got.Answered {
		t.Errorf("unknown ending: %+v", got)
	}
	if got := Classify(Outcome{Ending: EndFinalResponse, SIPStatus: 200}); got.Reason != core.ReasonInternalError {
		t.Errorf("2xx as final failure: %+v", got)
	}
	// Every fixed ending yields contract values.
	for e, r := range fixed {
		if !r.Status.Valid() || !r.Reason.Valid() || !r.EndedBy.Valid() {
			t.Errorf("%s: invalid result %+v", e, r)
		}
	}
}

func FuzzClassify(f *testing.F) {
	f.Add("final_response", 486, 17, true, 5, true)
	f.Add("remote_bye", 0, 0, false, 0, false)
	f.Fuzz(func(t *testing.T, ending string, code, q int, hasQ bool, ra int, hasRA bool) {
		r := Classify(Outcome{Ending: Ending(ending), SIPStatus: code, Q850: q, HasQ850: hasQ})
		if !r.Status.Valid() || !r.Reason.Valid() || !r.EndedBy.Valid() {
			t.Fatalf("invalid result %+v", r)
		}
		for _, tr := range []TransportResult{TransportResponse, TransportNoResponse} {
			p := Pre1xxError(Pre1xx{Transport: tr, SIPStatus: code, Q850: q, HasQ850: hasQ, RetryAfter: ra, HasRetryAfter: hasRA})
			if !p.Code.Valid() || p.HTTPStatus != p.Code.HTTPStatus() || p.RetryAfterS < 0 || p.RetryAfterS > maxRetryAfter {
				t.Fatalf("invalid pre-1xx result %+v", p)
			}
		}
	})
}
