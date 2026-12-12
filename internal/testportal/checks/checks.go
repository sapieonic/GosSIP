// Package checks holds the guided spike checks: the catalogue, the automatic comparison with
// the expected outcome, the runs and the exports (docs/test-portal-design.md §4.11).
// WP0 defines the types and Book; WP4 adds Catalogue, Evaluate, ExportMarkdown and
// ExportJSON.
package checks

import (
	"time"
)

// Check is one guided check of the catalogue.
type Check struct {
	ID, Title, Row, RowCheck, Assumption string // Row is the §5 "#", RowCheck its "Check"
	Direction                            string // "outbound" or "inbound"
	Expect                               Expectation
	MappingRows                          []string // failure-mapping.json ids
	// DTMFDigits are the digits the tester said they would press (dtmf, WithDTMFDigits);
	// "" only asks for at least one dtmf frame.
	DTMFDigits string
}

// Expectation is the expected outcome of a check: any one of Outcomes counts as a match.
type Expectation struct {
	Text     string // human-readable, shown on the page
	Outcomes []Outcome
}

// Outcome is one acceptable end of a call. Empty fields (nil, "", 0) are not compared.
type Outcome struct {
	Status      string   // hangup / inbound-status status, e.g. "busy"
	Reasons     []string // acceptable reasons; ReasonNull for a null reason
	EndedBy     string   // "local", "remote", "system"
	Answered    *bool
	SIPStatuses []int
	Q850        []int
	// Refused: the dial itself failed with this HTTP status (e.g. 502 refused before any
	// 1xx) and these details (e.g. "call_status": "busy").
	RefusedHTTP    int
	RefusedDetails map[string]string
}

// ReasonNull stands for a null reason in Outcome.Reasons.
const ReasonNull = "null"

// AutoState is the automatic comparison's result.
type AutoState string

// Automatic comparison results. The tester always sets the verdict; these only help.
const (
	AutoPending AutoState = "pending" // the call has not ended
	AutoMatch   AutoState = "match"
	AutoDiffers AutoState = "differs"
)

// AutoResult is what Evaluate found.
type AutoResult struct {
	State            AutoState
	Field, Want, Got string // the first difference, when State is AutoDiffers
}

// Verdicts, the §5 "Result" words.
const (
	VerdictPass    = "pass"
	VerdictFail    = "fail"
	VerdictSetting = "setting"
	VerdictAction  = "action"
)

// Run is one run of a check.
type Run struct {
	ID, CheckID, Number, CallID, Verdict, Notes, Tester string
	StartedAt, VerdictAt                                time.Time
	Auto                                                AutoResult
	Observed                                            string
	// RejectStatus is the status inbound_rejected armed the DID with (kept on the run, so a
	// later change of the DID's policy does not change what this run expects).
	RejectStatus int
	// DTMFDigits are the digits the tester entered for the dtmf check ("" when none).
	DTMFDigits string
}

// ValidDTMF reports whether s is 1 to MaxDTMFDigits DTMF digits (0-9, *, #, A-D).
func ValidDTMF(s string) bool {
	if len(s) == 0 || len(s) > MaxDTMFDigits {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && c != '*' && c != '#' && (c < 'A' || c > 'D') {
			return false
		}
	}
	return true
}

// MaxDTMFDigits bounds the digits a tester may enter for the dtmf check.
const MaxDTMFDigits = 32

// Meta is the export header (and the settings JSON block of §5).
type Meta struct{ Trunk, Provider, Date, Tester, Version, BootID, SettingsJSON string }
