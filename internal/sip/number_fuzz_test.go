package sip

import (
	"strings"
	"testing"
)

// FuzzParseNumber: numbers come from carriers' user parts. ParseNumber
// never panics, returns "+" and 1 to 15 digits when it accepts, and what
// FormatNumber writes for a trunk is read back by ParseNumber as the same
// E.164 number for every format.
func FuzzParseNumber(f *testing.F) {
	for _, s := range []string{"+919812345678", "09812345678", "9812345678", "00441234567", "anonymous", "+91 (98) 123-45.678", "", "+", "0", "%2B91"} {
		f.Add(s, "91")
	}
	formats := []NumberFormat{FormatE164Plus, FormatE164Digits, FormatNational0, FormatNational}
	f.Fuzz(func(t *testing.T, user, cc string) {
		for _, fm := range formats {
			n, ok := ParseNumber(user, fm, cc)
			if !ok {
				continue
			}
			d := strings.TrimPrefix(n, "+")
			if d == n || len(d) < 1 || len(d) > 15 || !isDigits(d) {
				t.Fatalf("ParseNumber(%q, %s, %q) = %q", user, fm, cc, n)
			}
			if !validCC(cc) || d[0] == '0' || (cc != "" && strings.HasPrefix(d, cc+"0")) {
				// A country code trunk validation refuses, a number that is
				// no E.164 number ("+0…"), or a national significant number
				// starting with 0 (written "00…" it reads as international)
				// cannot round-trip.
				continue
			}
			for _, out := range formats {
				w := FormatNumber(n, out, cc)
				back, ok := ParseNumber(w, out, cc)
				if !ok || back != n {
					t.Fatalf("%q → %s %q → %q, %v; want %q", user, out, w, back, ok, n)
				}
			}
		}
	})
}

func validCC(cc string) bool {
	return cc == "" || (len(cc) <= 3 && isDigits(cc) && cc[0] != '0')
}
