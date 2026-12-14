package trunks

import (
	"testing"

	"github.com/sapieonic/gossip/internal/sip"
)

// Whatever passes Dialable and the destination allowlist is, on the wire, a number the
// carrier reads back inside the allowlist (ADR 0037). With a national format, an E.164
// number whose national part starts with 0 would otherwise go out with the international
// prefix "00" although the edge checked +91.
func TestDialableKeepsAllowedNumbersInsideTheAllowlist(t *testing.T) {
	cases := []struct {
		format sip.NumberFormat
		e164   string // all pass the contract pattern ^\+[1-9][0-9]{6,14}$ and +91
		ok     bool
	}{
		{sip.FormatNational0, "+919812345678", true},
		{sip.FormatNational, "+919812345678", true},
		{sip.FormatNational0, "+910441234567", false},
		{sip.FormatNational, "+9100441234567", false},
		{sip.FormatNational0, "+91088212345678", false},
		{sip.FormatE164Digits, "+910441234567", true},
	}
	for _, tc := range cases {
		tgt := Target{NumberFormat: tc.format, CountryCode: "91", AllowedPrefixes: []string{"+91"}}.withEdgePrefixes([]string{"+91"})
		if !tgt.DestinationAllowed(tc.e164) {
			t.Fatalf("%s refused by the allowlist", tc.e164)
		}
		if got := tgt.Dialable(tc.e164); got != tc.ok {
			t.Errorf("%s %s: Dialable = %v, want %v", tc.format, tc.e164, got, tc.ok)
		}
		if !tgt.Dialable(tc.e164) {
			continue
		}
		wire, _ := sip.DialString(tc.e164, tgt.NumberFormat, tgt.CountryCode)
		if dialled, ok := tgt.ParseNumber(wire); !ok || !tgt.DestinationAllowed(dialled) {
			t.Errorf("allowed %s is sent as %q, which the carrier dials as %q", tc.e164, wire, dialled)
		}
	}
}
