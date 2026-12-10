package trunks

import (
	"time"
)

// State is a trunk's health (api/openapi.yaml TrunkState).
type State string

// Trunk states. A trunk is unknown until its first probe after a PUT, down
// after FailuresToDown failed probes in a row, and up again after one
// success. Only StateDown refuses dials.
const (
	StateUnknown State = "unknown"
	StateUp      State = "up"
	StateDown    State = "down"
)

// FailuresToDown is the number of failed probes in a row that marks a trunk
// down (PA-8).
const FailuresToDown = 3

// ProbeResult is the outcome class of one probe (api/openapi.yaml ProbeResult).
type ProbeResult string

// Probe results. OPTIONS is ok on any final response except 408/503 (PA-8);
// REGISTER is ok on 2xx only.
const (
	ResultOK       ProbeResult = "ok"
	ResultTimeout  ProbeResult = "timeout"  // no response
	ResultRejected ProbeResult = "rejected" // OPTIONS 408/503, or REGISTER refused
	ResultError    ProbeResult = "error"    // DNS, connect or transport failure
)

// ProbeKind is the request a probe sends.
type ProbeKind string

// Probe kinds (TrunkCheckResult.kind).
const (
	KindOptions  ProbeKind = "options"
	KindRegister ProbeKind = "register"
)

// Outcome is what a Prober reports for one probe.
type Outcome struct {
	Result    ProbeResult
	SIPStatus int           // final status received, 0 when none
	RTT       time.Duration // request to final response; 0 when none
	Err       error         // for logs, when Result is timeout or error
}

// Health is a trunk's probe state.
type Health struct {
	State               State
	LastCheckedAt       time.Time // zero before the first probe
	LastResult          ProbeResult
	LastSIPStatus       int
	ConsecutiveFailures int
	RTT                 time.Duration
}

// apply records a probe outcome and returns the new health. It is the whole
// state machine: ok resets the failure count and marks the trunk up; any
// other result counts one failure, and FailuresToDown failures in a row mark
// it down. Before that the state does not change (unknown stays unknown).
func (h Health) apply(o Outcome, at time.Time) Health {
	h.LastCheckedAt = at
	h.LastResult = o.Result
	h.LastSIPStatus = o.SIPStatus
	h.RTT = o.RTT
	if o.Result == ResultOK {
		h.ConsecutiveFailures = 0
		h.State = StateUp
		return h
	}
	h.ConsecutiveFailures++
	if h.ConsecutiveFailures >= FailuresToDown {
		h.State = StateDown
	}
	return h
}

// RegistrationState is the REGISTER state shown in views and health.
type RegistrationState string

// Registration states (TrunkRegistrationStatus.state).
const (
	RegistrationDisabled    RegistrationState = "disabled"
	RegistrationRegistering RegistrationState = "registering"
	RegistrationRegistered  RegistrationState = "registered"
	RegistrationFailed      RegistrationState = "failed"
)

// Registration is a trunk's REGISTER status. The registrar loop (phase 3)
// owns it and reports it with Registry.SetRegistration.
type Registration struct {
	State         RegistrationState
	ExpiresAt     time.Time // zero when not registered
	LastSIPStatus int       // 0 when none
	LastError     string
	// Failures counts failed REGISTER attempts since the last success. It
	// is not part of the API view.
	Failures int
}

// StateChange is passed to the state-change hook (metrics and logs).
type StateChange struct {
	From, To State
	Outcome  Outcome
	At       time.Time
}

// Timestamp formats as the contract's Timestamp: RFC 3339 in UTC with
// exactly three fractional digits.
type Timestamp time.Time

const timestampLayout = "2006-01-02T15:04:05.000Z"

// MarshalJSON implements json.Marshaler.
func (t Timestamp) MarshalJSON() ([]byte, error) {
	return []byte(`"` + time.Time(t).UTC().Format(timestampLayout) + `"`), nil
}

// String returns the contract form.
func (t Timestamp) String() string { return time.Time(t).UTC().Format(timestampLayout) }

func nullableTime(t time.Time) *Timestamp {
	if t.IsZero() {
		return nil
	}
	ts := Timestamp(t)
	return &ts
}

func nullableInt(n int) *int {
	if n == 0 {
		return nil
	}
	return &n
}
