package spancheck

import "testing"

func TestHasIP(t *testing.T) {
	for s, want := range map[string]bool{
		"198.51.100.7":                  true,
		"01jf3k@198.51.100.7":           true,
		"203.0.113.9:5060":              true,
		"[2001:db8::1]:5060":            true,
		"[2001:db8::1]":                 true,
		"2001:db8::1":                   true,
		"sip:+91@203.0.113.9:5060":      true,
		"sip:203.0.113.9":               true,
		"http://192.0.2.1/x":            true,
		"a 192.0.2.1 b":                 true,
		"01jf3kq8zv9x2m4n":              false,
		"call_01jf3kq8zv9x2m4n6p7r8s9t": false,
		"+91***10":                      false,
		"1.5":                           false,
		"sip.invite":                    false,
		"agency.example":                false,
		"POST /v1/calls":                false,
		"":                              false,
	} {
		if got := HasIP(s); got != want {
			t.Errorf("HasIP(%q) = %v, want %v", s, got, want)
		}
	}
}

// Carrier Call-IDs and similar ids join an address to other text with '-' or '_'
// (ADR 0040).
func TestHasIPSplitsAtDashAndUnderscore(t *testing.T) {
	for s, want := range map[string]bool{
		"198.51.100.7_5060_abc":   true,
		"10.20.30.40-5060-a1b2c3": true,
		"abc-198.51.100.7":        true,
		"x_[2001:db8::1]_y":       true,
		"01jf3kq8-zv9x_2m4n":      false,
	} {
		if got := HasIP(s); got != want {
			t.Errorf("HasIP(%q) = %v, want %v", s, got, want)
		}
	}
}
