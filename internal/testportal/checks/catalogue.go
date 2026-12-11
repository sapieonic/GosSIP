package checks

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/sapieonic/gossip/api"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

// TableHeader is the header row of docs/spike-checklist.md §5, verbatim.
const TableHeader = "| # | Check | GosSIP assumption | Observed (verbatim headers, codes, times) | Evidence (pcap, time, call_id) | Result (pass / setting / action) |"

// tableSeparator follows TableHeader.
const tableSeparator = "|---|---|---|---|---|---|"

// Row is one row of the §5 results table: its "#", "Check" and "GosSIP assumption" cells,
// verbatim.
type Row struct{ Num, Check, Assumption string }

// rows are the 26 rows of docs/spike-checklist.md §5, in order (TestRowsMatchChecklist
// fails when the document changes).
var rows = []Row{
	{"2.1", "Auth: IP or digest, 401/407, realm, algorithm, `uri=` form", "one challenge, realm checked"},
	{"2.2", "REGISTER needed, granted Expires, Contact user", "refresh at granted/2"},
	{"2.3", "OPTIONS response", "final except 408/503 = alive"},
	{"2.4", "Number format that connects", "one of the four"},
	{"2.4", "Caller-ID header and format that shows", "from / PAI / PPI"},
	{"2.5", "Via, Contact, SDP show the EIP; rport", "EIP everywhere"},
	{"2.6", "Number of 18x; 183 with SDP; early RTP", "first 18x = ringing; early RTP dropped"},
	{"2.6", "`Require: 100rel`", "PRACK only if required"},
	{"2.7", "CANCEL → 200 and 487 delay", "487 within 32 s"},
	{"2.8", "200 crossing CANCEL", "ACK then BYE, `canceled`"},
	{"2.9", "Session-Expires, refresher, UPDATE vs re-INVITE", "trunk refreshes"},
	{"2.10", "Hold: re-INVITE/UPDATE, direction, `c=0.0.0.0`", "timer suspended, call survives"},
	{"2.11", "Codec negotiated, RTP payload type", "PCMA (8)"},
	{"2.12", "Two-way audio; RTP source = SDP address? media moves?", "strict latching OK"},
	{"2.12", "Loss, jitter, time to first RTP", "< 1 % loss, < 60 ms jitter"},
	{"2.13", "DTMF payload type, end packets", "RFC 4733, PT from SDP"},
	{"2.14", "Busy: SIP code + Reason", "`busy`"},
	{"2.14", "No answer: code + Reason, trunk timer", "`no_answer`"},
	{"2.14", "Switched off / unreachable: code + Reason", "`no_answer` or `failed`"},
	{"2.14", "Invalid number: code + Reason", "`failed` / `invalid_number`"},
	{"2.14", "Congestion (if seen): code + Reason", "`failed` / `carrier_congestion`"},
	{"2.14", "Far-end BYE: Reason", "`completed` / `remote`"},
	{"2.15", "Max CPS, response when exceeded, Retry-After", "`rate_limited` before 1xx"},
	{"2.16", "Inbound source IPs, DID format, caller headers, patience after 100", "DID matched, 4 s budget fits"},
	{"2.17", "TCP behaviour (if used)", ""},
	{"2.18", "Kill test: how long the trunk keeps the leg, what it bills, refresh/481 behaviour", "leg torn down within ~`GOSSIP_SESSION_EXPIRES`"},
}

// Rows returns the §5 table rows in order.
func Rows() []Row { return slices.Clone(rows) }

// Check ids (§4.11).
const (
	IDAnswer          = "answer"
	IDBusy            = "busy"
	IDNoAnswer        = "no_answer"
	IDSwitchedOff     = "switched_off"
	IDInvalidNumber   = "invalid_number"
	IDCancel          = "cancel"
	IDFarEndBye       = "far_end_bye"
	IDLongCall        = "long_call"
	IDMuted           = "muted"
	IDDTMF            = "dtmf"
	IDInboundRouted   = "inbound_routed"
	IDInboundRejected = "inbound_rejected"
	IDInboundTimeout  = "inbound_timeout"
)

// Plan says how the portal runs a check.
type Plan struct {
	How          string          // instructions for the tester
	Dial         bool            // outbound: dial the number
	Mode         model.MediaMode // media mode of the dial or the DID policy
	RingTimeoutS int             // 0: the edge's default
	Policy       string          // inbound: the DID policy to arm (model.Policy*)
	RejectStatus int             // inbound_rejected: default status
}

// Session timer and hold durations the checks rely on.
const (
	LongCallTalkMS = 600_000 // Session-Expires default (ADR 0024): the call must outlive it
	MutedTalkMS    = 45_000  // 45 s of hold or mute without media_timeout
)

func ptr[T any](v T) *T { return &v }

var (
	yes = ptr(true)
	no  = ptr(false)
)

type entry struct {
	check Check
	plan  Plan
}

func row(num, check string) (string, string, string) {
	for _, r := range rows {
		if r.Num == num && r.Check == check {
			return r.Num, r.Check, r.Assumption
		}
	}
	panic("checks: no §5 row " + num + " " + check) // caught by TestCatalogue
}

func mk(id, title, dir, num, rowCheck string, exp Expectation, mapping []string, p Plan) entry {
	n, c, a := row(num, rowCheck)
	return entry{Check{ID: id, Title: title, Row: n, RowCheck: c, Assumption: a, Direction: dir, Expect: exp, MappingRows: mapping}, p}
}

const (
	out = model.DirectionOutbound
	in  = model.DirectionInbound
)

var catalogue = []entry{
	mk(IDAnswer, "Two-way audio", out, "2.12", "Two-way audio; RTP source = SDP address? media moves?",
		Expectation{
			Text:     "201; ringing; answer; start; media both ways (WS counts > 0 both ways); hangup completed / null / local, answered: true",
			Outcomes: []Outcome{{Status: "completed", Reasons: []string{ReasonNull}, EndedBy: "local", Answered: yes}},
		},
		[]string{"consumer_bye"},
		Plan{How: "Dial the answering number in echo mode. Talk, hear yourself, then hang up from the portal.", Dial: true, Mode: model.ModeEcho}),
	mk(IDBusy, "Busy", out, "2.14", "Busy: SIP code + Reason",
		Expectation{
			Text: "busy / null / remote; sip_status 486 or 600, or Q.850 17; or before any 1xx: 502 refused with details.call_status busy",
			Outcomes: []Outcome{
				{Status: "busy", Reasons: []string{ReasonNull}, EndedBy: "remote", Answered: no, SIPStatuses: []int{486, 600}},
				{Status: "busy", Reasons: []string{ReasonNull}, EndedBy: "remote", Answered: no, Q850: []int{17}},
				{RefusedHTTP: 502, RefusedDetails: map[string]string{"call_status": "busy"}},
			},
		},
		[]string{"final_486", "final_600", "final_486_q17", "final_480_q17", "final_503_q17", "pre_486", "pre_480_q17"},
		Plan{How: "Dial the busy number.", Dial: true, Mode: model.ModeEcho}),
	mk(IDNoAnswer, "No answer", out, "2.14", "No answer: code + Reason, trunk timer",
		Expectation{
			Text: "no_answer / null (trunk 480 or 408, Q.850 18, 19 or 20), or no_answer / ring_timeout / system; or before any 1xx: 502 refused with details.call_status no_answer",
			Outcomes: []Outcome{
				{Status: "no_answer", Reasons: []string{ReasonNull}, EndedBy: "remote", Answered: no, SIPStatuses: []int{480, 408}},
				{Status: "no_answer", Reasons: []string{ReasonNull}, EndedBy: "remote", Answered: no, Q850: []int{18, 19, 20}},
				{Status: "no_answer", Reasons: []string{"ring_timeout"}, EndedBy: "system", Answered: no},
				{RefusedHTTP: 502, RefusedDetails: map[string]string{"call_status": "no_answer"}},
			},
		},
		[]string{"final_480", "final_408", "final_480_q18", "final_480_q19", "final_404_q20", "ring_timeout", "ring_timeout_no_487"},
		Plan{How: "Dial the number that rings out and do not answer.", Dial: true, Mode: model.ModeEcho, RingTimeoutS: 60}),
	mk(IDSwitchedOff, "Switched off", out, "2.14", "Switched off / unreachable: code + Reason",
		Expectation{
			Text: "no_answer or failed (any reason), also as a 502 refused before any 1xx; write down what the trunk sent",
			Outcomes: []Outcome{
				{Status: "no_answer", Answered: no}, {Status: "failed", Answered: no},
				{RefusedHTTP: 502, RefusedDetails: map[string]string{"call_status": "no_answer"}},
				{RefusedHTTP: 502, RefusedDetails: map[string]string{"call_status": "failed"}},
			},
		},
		[]string{"final_480_q18", "final_480_q19", "final_404_q20", "final_404", "pre_404", "pre_404_q1"},
		Plan{How: "Dial the switched-off number.", Dial: true, Mode: model.ModeEcho}),
	mk(IDInvalidNumber, "Invalid number", out, "2.14", "Invalid number: code + Reason",
		Expectation{
			Text: "failed / invalid_number (404, 410, 484, 485, 604, Q.850 1, 2, 3, 22, 28), or 502 refused with details.call_reason invalid_number",
			Outcomes: []Outcome{
				{Status: "failed", Reasons: []string{"invalid_number"}, EndedBy: "remote", Answered: no, SIPStatuses: []int{404, 410, 484, 485, 604}},
				{Status: "failed", Reasons: []string{"invalid_number"}, EndedBy: "remote", Answered: no, Q850: []int{1, 2, 3, 22, 28}},
				{RefusedHTTP: 502, RefusedDetails: map[string]string{"call_reason": "invalid_number"}},
			},
		},
		[]string{"final_404", "final_410", "final_484", "final_485", "final_604", "final_500_q1", "final_404_q3", "final_404_q22", "final_480_q28", "pre_404", "pre_404_q1", "pre_604"},
		Plan{How: "Dial the unallocated number.", Dial: true, Mode: model.ModeEcho}),
	mk(IDCancel, "CANCEL", out, "2.7", "CANCEL → 200 and 487 delay",
		Expectation{
			Text:     "canceled / null / local, answered: false; no media WebSocket opened",
			Outcomes: []Outcome{{Status: "canceled", Reasons: []string{ReasonNull}, EndedBy: "local", Answered: no}},
		},
		[]string{"consumer_cancel", "consumer_cancel_q850", "consumer_cancel_crossed_200"},
		Plan{How: "Dial the number that rings out; once it rings, press Hang up (here or on the call page).", Dial: true, Mode: model.ModeEcho}),
	mk(IDFarEndBye, "Far-end BYE", out, "2.14", "Far-end BYE: Reason",
		Expectation{
			Text:     "completed / null / remote, answered: true, q850 as sent",
			Outcomes: []Outcome{{Status: "completed", Reasons: []string{ReasonNull}, EndedBy: "remote", Answered: yes}},
		},
		[]string{"remote_bye", "remote_bye_q16", "remote_bye_q17"},
		Plan{How: "Dial, answer on the phone, then hang up on the phone.", Dial: true, Mode: model.ModeEcho}),
	mk(IDLongCall, "Long call (session timers)", out, "2.9", "Session-Expires, refresher, UPDATE vs re-INVITE",
		Expectation{
			Text:     "still up after Session-Expires (600 s by default, so keep it 11 min); then completed / null / local on portal hang-up; no session_expired",
			Outcomes: []Outcome{{Status: "completed", Reasons: []string{ReasonNull}, EndedBy: "local", Answered: yes}},
		},
		[]string{"consumer_bye"},
		Plan{How: "Dial in tone mode, answer, keep the call up for 11 minutes, then hang up from the portal.", Dial: true, Mode: model.ModeTone}),
	mk(IDMuted, "Hold or mute", out, "2.10", "Hold: re-INVITE/UPDATE, direction, `c=0.0.0.0`",
		Expectation{
			Text:     "the call survives 45 s of hold or mute (no media_timeout) and media resumes",
			Outcomes: []Outcome{{Status: "completed", Reasons: []string{ReasonNull}, Answered: yes}},
		},
		[]string{"consumer_bye", "remote_bye"},
		Plan{How: "Dial in echo mode; on the phone, mute or hold for 45 s, then speak again and hang up.", Dial: true, Mode: model.ModeEcho}),
	mk(IDDTMF, "DTMF", out, "2.13", "DTMF payload type, end packets",
		Expectation{
			Text:     "one dtmf frame per digit; the digits match what you pressed (0–9 * #)",
			Outcomes: []Outcome{{Status: "completed", Reasons: []string{ReasonNull}, Answered: yes}},
		},
		[]string{"consumer_bye", "remote_bye"},
		Plan{How: "Enter the digits you will press, dial, answer, press them on the phone, then hang up.", Dial: true, Mode: model.ModeEcho}),
	mk(IDInboundRouted, "Inbound routed", in, "2.16", "Inbound source IPs, DID format, caller headers, patience after 100",
		Expectation{
			Text:     "offer received (valid signature), answer stream, start with did, inbound-status completed / null / remote",
			Outcomes: []Outcome{{Status: "completed", Reasons: []string{ReasonNull}, EndedBy: "remote", Answered: yes}},
		},
		[]string{"in_remote_bye"},
		Plan{How: "The DID is armed with stream (echo). Call the DID from a phone, talk, then hang up the phone.", Mode: model.ModeEcho, Policy: model.PolicyStream}),
	mk(IDInboundRejected, "Inbound rejected", in, "2.16", "Inbound source IPs, DID format, caller headers, patience after 100",
		Expectation{
			Text:     "inbound-status canceled / declined / local, sip_status = the chosen status",
			Outcomes: []Outcome{{Status: "canceled", Reasons: []string{"declined"}, EndedBy: "local", Answered: no, SIPStatuses: []int{403, 404, 480, 486, 503, 603}}},
		},
		[]string{"in_reject_403", "in_reject_404", "in_reject_480", "in_reject_486", "in_reject_503", "in_reject_603"},
		Plan{How: "The DID is armed with reject. Call the DID from a phone.", Policy: model.PolicyReject, RejectStatus: 486}),
	mk(IDInboundTimeout, "Inbound offer timeout", in, "2.16", "Inbound source IPs, DID format, caller headers, patience after 100",
		Expectation{
			Text: "no_answer / offer_timeout / system, sip_status 480; or with a fallback clip completed / fallback_played (ended by system, or by the caller or a portal hang-up while the clip played)",
			Outcomes: []Outcome{
				{Status: "no_answer", Reasons: []string{"offer_timeout"}, EndedBy: "system", Answered: no, SIPStatuses: []int{480}},
				{Status: "completed", Reasons: []string{"fallback_played"}, Answered: yes}, // ended_by system, remote or local (failure-mapping §3)
			},
		},
		[]string{"in_offer_timeout", "in_offer_timeout_fallback"},
		Plan{How: "The DID is armed with no answer. Call the DID from a phone and wait.", Policy: model.PolicyNoAnswer}),
}

// Catalogue returns the guided checks in display order.
func Catalogue() []Check {
	out := make([]Check, len(catalogue))
	for i, e := range catalogue {
		out[i] = cloneCheck(e.check)
	}
	return out
}

// Lookup returns the check with id and how to run it.
func Lookup(id string) (Check, Plan, bool) {
	for _, e := range catalogue {
		if e.check.ID == id {
			return cloneCheck(e.check), e.plan, true
		}
	}
	return Check{}, Plan{}, false
}

func cloneCheck(c Check) Check {
	c.MappingRows = slices.Clone(c.MappingRows)
	o := make([]Outcome, len(c.Expect.Outcomes))
	for i, x := range c.Expect.Outcomes {
		x.Reasons = slices.Clone(x.Reasons)
		x.SIPStatuses = slices.Clone(x.SIPStatuses)
		x.Q850 = slices.Clone(x.Q850)
		if x.RefusedDetails != nil {
			d := make(map[string]string, len(x.RefusedDetails))
			for k, v := range x.RefusedDetails {
				d[k] = v
			}
			x.RefusedDetails = d
		}
		o[i] = x
	}
	c.Expect.Outcomes = o
	return c
}

// WithRejectStatus returns c with its expected SIP status narrowed to status (the tester's
// choice for inbound_rejected).
func WithRejectStatus(c Check, status int) Check {
	c = cloneCheck(c)
	for i := range c.Expect.Outcomes {
		if len(c.Expect.Outcomes[i].SIPStatuses) > 0 {
			c.Expect.Outcomes[i].SIPStatuses = []int{status}
		}
	}
	return c
}

// WithDTMFDigits returns c expecting exactly digits, in order, from the dtmf frames.
func WithDTMFDigits(c Check, digits string) Check {
	c = cloneCheck(c)
	c.DTMFDigits = digits
	return c
}

// MappingRowIDs returns every row id of api/fixtures/failure-mapping.json (call_outcomes and
// pre_1xx_errors), read from the embedded api package.
func MappingRowIDs() (map[string]bool, error) {
	b, err := fs.ReadFile(api.Files, "fixtures/failure-mapping.json")
	if err != nil {
		return nil, fmt.Errorf("checks: failure mapping: %w", err)
	}
	var doc struct {
		CallOutcomes []struct{ ID string } `json:"call_outcomes"`
		Pre1xx       []struct{ ID string } `json:"pre_1xx_errors"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("checks: failure mapping: %w", err)
	}
	ids := map[string]bool{}
	for _, r := range append(doc.CallOutcomes, doc.Pre1xx...) {
		ids[r.ID] = true
	}
	return ids, nil
}

// Validate checks the catalogue against the embedded contract: every mapping row id exists
// in failure-mapping.json. The portal calls it at start-up.
func Validate() error {
	ids, err := MappingRowIDs()
	if err != nil {
		return err
	}
	var missing []string
	for _, e := range catalogue {
		for _, id := range e.check.MappingRows {
			if !ids[id] {
				missing = append(missing, e.check.ID+":"+id)
			}
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("checks: failure-mapping.json has no rows %s", strings.Join(missing, ", "))
	}
	return nil
}
