package e2e

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/test/simtrunk"
)

// The rows of api/fixtures/failure-mapping.json, as far as these tests use them.
type mappingFile struct {
	CallOutcomes []outcomeRow `json:"call_outcomes"`
	Pre1xx       []pre1xxRow  `json:"pre_1xx_errors"`
}

type outcomeRow struct {
	ID             string  `json:"id"`
	Context        string  `json:"context"`
	Direction      string  `json:"direction"`
	SIPStatus      *int    `json:"sip_status"`
	Q850           *int    `json:"q850"`
	ExpectStatus   string  `json:"expect_status"`
	ExpectReason   *string `json:"expect_reason"`
	ExpectEndedBy  string  `json:"expect_ended_by"`
	ExpectAnswered bool    `json:"expect_answered"`
}

type pre1xxRow struct {
	ID                   string  `json:"id"`
	TransportResult      string  `json:"transport_result"`
	SIPStatus            *int    `json:"sip_status"`
	Q850                 *int    `json:"q850"`
	RetryAfterHeader     *int    `json:"retry_after_header"`
	ExpectErrorCode      string  `json:"expect_error_code"`
	ExpectHTTPStatus     int     `json:"expect_http_status"`
	ExpectErrorSIPStatus *int    `json:"expect_error_sip_status"`
	ExpectRetryAfterS    *int    `json:"expect_retry_after_s"`
	ExpectCallStatus     string  `json:"expect_call_status"`
	ExpectCallReason     *string `json:"expect_call_reason"`
}

func loadMapping(t *testing.T) mappingFile {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "api", "fixtures", "failure-mapping.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m mappingFile
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func deref[T any](p *T) (v T) {
	if p != nil {
		v = *p
	}
	return v
}

func intOr(p *int, def int) int {
	if p == nil {
		return def
	}
	return *p
}

// TestFailureMapping runs every outbound row of the failure mapping that a trunk produces
// with a final response or a BYE (call_outcomes) or before any 1xx (pre_1xx_errors) through
// the real edge, over UDP, and a subset over TCP.
func TestFailureMapping(t *testing.T) {
	t.Parallel()
	m := loadMapping(t)
	e := newEdge(t, edgeConfig{dialTimeout: 2 * time.Second})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1"})
	e.putTrunk(e.agencyCtl, "sim-udp", trunkSpec(tr, "udp"))
	e.putTrunk(e.agencyCtl, "sim-tcp", trunkSpec(tr, "tcp"))

	tcpRows := map[string]bool{
		"final_486": true, "final_404": true, "final_503": true, "remote_bye_q16": true,
		"pre_503_ra": true, "pre_407": true, "pre_404_q1": true,
	}
	n := 0
	number := func() string {
		n++
		return fmt.Sprintf("+91981%07d", n)
	}
	var preMu sync.Mutex
	var preCalls []string

	for _, row := range m.CallOutcomes {
		if row.Direction != "outbound" || (row.Context != "final_response" && row.Context != "remote_bye") {
			continue
		}
		for _, transport := range []string{"udp", "tcp"} {
			if transport == "tcp" && !tcpRows[row.ID] {
				continue
			}
			num := number()
			var s simtrunk.Script
			if row.Context == "final_response" {
				s = simtrunk.Reject(*row.SIPStatus, intOr(row.Q850, 0))
				// Leave the 1xx time to be handled first (sipgo handles each message on its
				// own goroutine), so the final response really comes after a 1xx.
				s.Final.After = 200 * time.Millisecond
			} else {
				s = simtrunk.Answer(50 * time.Millisecond)
				s.ByeAfter = 300 * time.Millisecond
				s.ByeQ850 = intOr(row.Q850, 0)
			}
			tr.SetScript(num, s)
			t.Run(row.ID+"/"+transport, func(t *testing.T) {
				t.Parallel()
				c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim-"+transport, num, num))
				ev := hangup(t, e.agency, c.Id, row.ExpectStatus, deref(row.ExpectReason), row.ExpectEndedBy)
				if got, _ := ev.Fields["answered"].(bool); got != row.ExpectAnswered {
					t.Errorf("answered %v: %s", got, ev.Body)
				}
				if want := intOr(row.Q850, -1); q850(ev) != want {
					t.Errorf("q850 %d, want %d", q850(ev), want)
				}
				wantSIP := -1
				if row.Context == "final_response" {
					wantSIP = *row.SIPStatus
				}
				if sipStatus(ev) != wantSIP {
					t.Errorf("sip_status %d, want %d", sipStatus(ev), wantSIP)
				}
				code, got := getCall(t, e.agencyCtl, c.Id)
				if code != http.StatusOK || got == nil || string(deref(got.Status)) != row.ExpectStatus {
					t.Errorf("GET call: %d %+v", code, got)
				}
			})
		}
	}

	closedPort := closedTCPPort(t)
	for _, row := range m.Pre1xx {
		var trunkID string
		var s simtrunk.Script
		switch row.TransportResult {
		case "response":
			s = simtrunk.Script{NoTrying: true, Final: simtrunk.Final{
				Code: *row.SIPStatus, Q850: intOr(row.Q850, 0), RetryAfter: intOr(row.RetryAfterHeader, 0),
			}}
			if *row.SIPStatus >= 300 && *row.SIPStatus < 400 {
				s.Final.Headers = []simtrunk.Header{{Name: "Contact", Value: "<sip:+919999999999@127.0.0.1:5999>"}}
			}
		case "no_response":
			s = simtrunk.NoResponse()
		case "connect_failure":
			// A TCP trunk on a port nobody listens on: the connect is refused.
			spec := trunkSpec(tr, "tcp")
			spec.Port = &closedPort
			e.putTrunk(e.agencyCtl, "sim-closed", spec)
			trunkID = "sim-closed"
		default:
			// dns_failure cannot happen at dial time: the host is resolved and pinned at
			// PUT. transport_error (TCP reset) is covered by the session unit tests.
			continue
		}
		for _, transport := range []string{"udp", "tcp"} {
			if transport == "tcp" && !tcpRows[row.ID] {
				continue
			}
			num := number()
			id := trunkID
			if id == "" {
				id = "sim-" + transport
				tr.SetScript(num, s)
			} else if transport == "tcp" {
				continue
			}
			t.Run(row.ID+"/"+transport, func(t *testing.T) {
				t.Parallel()
				start := time.Now()
				r := dial(t, e.agencyCtl, dialReq(e.agency, id, num, num), "")
				elapsed := time.Since(start)
				er := expectError(t, r, row.ExpectHTTPStatus, row.ExpectErrorCode)
				if intOr(er.SIPStatus, -1) != intOr(row.ExpectErrorSIPStatus, -1) {
					t.Errorf("sip_status %v, want %v", deref(er.SIPStatus), deref(row.ExpectErrorSIPStatus))
				}
				if intOr(er.RetryAfterS, -1) != intOr(row.ExpectRetryAfterS, -1) {
					t.Errorf("retry_after_s %v, want %v", deref(er.RetryAfterS), deref(row.ExpectRetryAfterS))
				}
				if row.ExpectRetryAfterS != nil && r.header.Get("Retry-After") != fmt.Sprint(*row.ExpectRetryAfterS) {
					t.Errorf("Retry-After header %q", r.header.Get("Retry-After"))
				}
				var wantReason any
				if row.ExpectCallReason != nil {
					wantReason = *row.ExpectCallReason
				}
				if er.Details["call_status"] != row.ExpectCallStatus || er.Details["call_reason"] != wantReason {
					t.Errorf("details %v", er.Details)
				}
				if row.TransportResult == "no_response" && elapsed > e.cfg.DialResponseTimeout+1500*time.Millisecond {
					t.Errorf("not_sent after %s, budget %s", elapsed, e.cfg.DialResponseTimeout)
				}
				callID, _ := er.Details["call_id"].(string)
				code, got := getCall(t, e.agencyCtl, callID)
				if code != http.StatusOK || string(deref(got.Status)) != row.ExpectCallStatus ||
					string(deref(got.Reason)) != deref(row.ExpectCallReason) {
					t.Errorf("GET call %d %+v", code, got)
				}
				preMu.Lock()
				preCalls = append(preCalls, callID)
				preMu.Unlock()
			})
		}
	}
	t.Cleanup(func() {
		// No callback is ever sent for a call that failed before any 1xx.
		time.Sleep(300 * time.Millisecond)
		for _, id := range preCalls {
			if ev := e.agency.EventNames(id); len(ev) != 0 {
				t.Errorf("pre-1xx call %s got callbacks %v", id, ev)
			}
		}
	})
}

// closedTCPPort returns a loopback TCP port with no listener.
func closedTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return p
}
