// Package plan is the numbering plan of the simulated trunk used by the test portal: each
// number plays one scripted outcome (answer, busy, no answer, ...) so that every guided
// check of docs/test-portal-design.md §4.11 can be run locally, without a real carrier.
//
// Install puts the plan on a *simtrunk.Trunk. The development stack
// (scripts/testportal-dev.sh, through cmd/gossip-simtrunk) and the Go end-to-end tests
// (test/testportal) use the same plan, so a number means the same thing everywhere.
//
// The plan is a test fixture, not a model of any provider: the codes and causes are the
// ones api/failure-mapping.md maps, chosen so that each check sees its expected outcome.
package plan

import (
	"encoding/json"
	"time"

	"github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/test/simtrunk"
)

// Outbound numbers: the portal dials them through the edge, the simulated trunk answers
// with the script of the number.
const (
	// Answer rings (180), answers after 1 s and echoes the caller's audio.
	Answer = "+919990000001"
	// Busy rings, then 486 Busy Here with Q.850 cause 17.
	Busy = "+919990000002"
	// NoAnswer rings, then 480 with Q.850 cause 19 after 8 s.
	NoAnswer = "+919990000003"
	// SwitchedOff sends 183 with early media, then 480 with Q.850 cause 20 after 2 s.
	SwitchedOff = "+919990000004"
	// InvalidNumber rings, then 404 with Q.850 cause 1.
	InvalidNumber = "+919990000005"
	// InvalidNumberPre1xx answers 404 with Q.850 cause 1 at once, with no 100 Trying: the
	// edge sees no provisional response and POST /v1/calls answers 502 refused.
	InvalidNumberPre1xx = "+919990000015"
	// RingForever rings and never answers, for the cancel check.
	RingForever = "+919990000006"
	// FarEndBye answers after 1 s and hangs up 5 s later with Q.850 cause 16.
	FarEndBye = "+919990000007"
	// LongCall answers after 1 s, sends a tone, refreshes the session timer as asked and
	// never hangs up.
	LongCall = "+919990000008"
	// Muted answers after 1 s and sends A-law silence (0xD5) for the whole call: RTP keeps
	// flowing, as from a muted or held phone.
	Muted = "+919990000009"
	// NoRTP answers after 1 s and sends no RTP at all: the edge ends the call as
	// media_timeout (the contrast to Muted).
	NoRTP = "+919990000019"
	// DTMF answers after 1 s and sends the RFC 4733 digits of DTMFDigits from 1 s into
	// the call, 300 ms apart.
	DTMF = "+919990000010"
	// Hold answers after 1 s, echoes, puts the call on hold 1 s later and takes it back 4 s
	// after that.
	Hold = "+919990000012"
	// Congestion rings, then 503 with Q.850 cause 34.
	Congestion = "+919990000011"
)

// DTMFDigits are the digits the DTMF number sends.
const DTMFDigits = "123#"

// Inbound DIDs of the development stack: the simulated trunk dials them towards the edge
// (hook POST /dial), and the portal arms each with the offer policy its name gives.
const (
	DIDRouted   = "+918000000001"
	DIDRejected = "+918000000002"
	DIDTimeout  = "+918000000003"
)

// InboundCaller is the default calling number of simulated inbound calls.
const InboundCaller = "+919990009999"

// Entry is one number of the plan.
type Entry struct {
	Number string
	// Check is the guided check id (docs/test-portal-design.md §4.11) the number serves;
	// empty when it serves none.
	Check string
	// Description says what the trunk does, for logs and documentation.
	Description string
	Script      simtrunk.Script
}

// ringDelay is how long the reject scripts ring before their final response, so that the
// portal shows a ringing callback before the end.
const ringDelay = 500 * time.Millisecond

// Entries returns the plan in a fixed order (a new slice on every call).
func Entries() []Entry {
	answer := func(name string) simtrunk.Script {
		s := simtrunk.Answer(time.Second)
		s.Name = name
		return s
	}
	reject := func(name string, code, q850 int, after time.Duration) simtrunk.Script {
		return simtrunk.Script{
			Name:         name,
			Provisionals: []simtrunk.Provisional{{Code: 180}},
			Final:        simtrunk.Final{Code: code, Q850: q850, After: after},
		}
	}

	echo := answer("answer-echo")
	echo.Media = simtrunk.Media{Mode: simtrunk.MediaEcho}

	switchedOff := simtrunk.Script{
		Name:         "switched-off",
		Provisionals: []simtrunk.Provisional{{Code: 183, SDP: true}},
		Final:        simtrunk.Final{Code: 480, Q850: 20, After: 2 * time.Second},
	}

	pre1xx := simtrunk.Script{
		Name:     "invalid-number-pre-1xx",
		NoTrying: true,
		Final:    simtrunk.Final{Code: 404, Q850: 1},
	}

	ring := simtrunk.RingForever()

	farBye := answer("far-end-bye")
	farBye.ByeAfter = 5 * time.Second
	farBye.ByeQ850 = 16

	long := answer("long-call")
	long.Media = simtrunk.Media{Mode: simtrunk.MediaTone}
	// Honour the edge's Session-Expires and refresher: the call must survive refreshes.
	long.SessionTimer = &simtrunk.SessionTimer{Refresher: simtrunk.RefresherAsRequested}

	muted := answer("muted")
	muted.Media = simtrunk.Media{Mode: simtrunk.MediaPattern, Pattern: []byte{0xD5}}

	noRTP := answer("no-rtp")
	noRTP.Media = simtrunk.Media{Mode: simtrunk.MediaSilence}

	dtmf := answer("dtmf")
	for i, d := range DTMFDigits {
		dtmf.Media.DTMF = append(dtmf.Media.DTMF, simtrunk.DTMF{Digit: d, At: time.Second + time.Duration(i)*300*time.Millisecond})
	}

	hold := answer("hold")
	hold.Media = simtrunk.Media{Mode: simtrunk.MediaEcho}
	hold.InDialog = []simtrunk.InDialogRequest{
		{After: time.Second, Method: sip.INVITE, Hold: true},
		{After: 5 * time.Second, Method: sip.INVITE},
	}

	return []Entry{
		{Answer, "answer", "180, answer after 1 s, echo", echo},
		{Busy, "busy", "180, 486 Q.850 17", reject("busy", 486, 17, ringDelay)},
		{NoAnswer, "no_answer", "180, 480 Q.850 19 after 8 s", reject("no-answer", 480, 19, 8*time.Second)},
		{SwitchedOff, "switched_off", "183 with early media, 480 Q.850 20 after 2 s", switchedOff},
		{InvalidNumber, "invalid_number", "180, 404 Q.850 1", reject("invalid-number", 404, 1, ringDelay)},
		{InvalidNumberPre1xx, "", "no 100 Trying, 404 Q.850 1 at once (502 refused on POST /v1/calls)", pre1xx},
		{RingForever, "cancel", "180, rings until cancelled", ring},
		{FarEndBye, "far_end_bye", "answer after 1 s, BYE Q.850 16 after 5 s", farBye},
		{LongCall, "long_call", "answer after 1 s, tone, session timer refreshes, no BYE", long},
		{Muted, "muted", "answer after 1 s, A-law silence (0xD5) RTP", muted},
		{NoRTP, "", "answer after 1 s, no RTP at all (media_timeout)", noRTP},
		{DTMF, "dtmf", "answer after 1 s, DTMF " + DTMFDigits + " from 1 s", dtmf},
		{Hold, "", "answer after 1 s, echo, on hold from 1 s to 5 s", hold},
		{Congestion, "", "180, 503 Q.850 34", reject("congestion", 503, 34, ringDelay)},
	}
}

// DefaultScript is played for numbers outside the plan: answer after 1 s and echo, so any
// other number in the allowed prefixes still gives a working call.
func DefaultScript() simtrunk.Script {
	s := simtrunk.Answer(time.Second)
	s.Name = "default-echo"
	s.Media = simtrunk.Media{Mode: simtrunk.MediaEcho}
	return s
}

// Install sets every number's script and the default script on t.
func Install(t *simtrunk.Trunk) {
	for _, e := range Entries() {
		t.SetScript(e.Number, e.Script)
	}
	t.SetDefaultScript(DefaultScript())
}

// CheckNumbers maps each guided check id to the number (or, for inbound checks, the DID)
// that runs it locally. It is the value of GOSSIP_TESTPORTAL_CHECK_NUMBERS in the
// development stack.
func CheckNumbers() map[string]string {
	m := map[string]string{
		"inbound_routed":   DIDRouted,
		"inbound_rejected": DIDRejected,
		"inbound_timeout":  DIDTimeout,
	}
	for _, e := range Entries() {
		if e.Check != "" {
			m[e.Check] = e.Number
		}
	}
	return m
}

// CheckNumbersJSON is CheckNumbers as a JSON object (keys sorted).
func CheckNumbersJSON() string {
	b, err := json.Marshal(CheckNumbers())
	if err != nil {
		panic(err) // a map of strings always marshals
	}
	return string(b)
}
