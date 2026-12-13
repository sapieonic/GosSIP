package sip

import (
	"fmt"
	"strings"
)

// NumberFormat is how a trunk wants numbers written in the Request-URI, To
// and caller-ID headers (api/openapi.yaml NumberFormat).
type NumberFormat string

// Number formats. For +919812345678 with country code 91: e164_plus →
// +919812345678, e164_digits → 919812345678, national_0 → 09812345678,
// national → 9812345678.
const (
	FormatE164Plus   NumberFormat = "e164_plus"
	FormatE164Digits NumberFormat = "e164_digits"
	FormatNational0  NumberFormat = "national_0"
	FormatNational   NumberFormat = "national"
)

// ParseNumberFormat validates the API spelling.
func ParseNumberFormat(s string) (NumberFormat, error) {
	switch f := NumberFormat(s); f {
	case FormatE164Plus, FormatE164Digits, FormatNational0, FormatNational:
		return f, nil
	}
	return "", fmt.Errorf("sip: unknown number format %q", s)
}

// internationalPrefix is dialled before a foreign number in a national
// format (ITU-T E.164 recommendation, and India's prefix).
const internationalPrefix = "00"

// formatNumber writes an E.164 number ("+" and digits) in format f, using
// country code cc for the national formats. A number in another country
// cannot be written nationally; it gets the international prefix "00"
// instead. Input that is not "+" followed by digits is returned unchanged
// (callers validate numbers against the contract before dialling).
func formatNumber(e164 string, f NumberFormat, cc string) string {
	digits, ok := strings.CutPrefix(e164, "+")
	if !ok || !isDigits(digits) {
		return e164
	}
	switch f {
	case FormatE164Digits:
		return digits
	case FormatNational0, FormatNational:
		national, ok := strings.CutPrefix(digits, cc)
		if cc == "" || !ok || national == "" {
			return internationalPrefix + digits
		}
		if f == FormatNational0 {
			return "0" + national
		}
		return national
	default:
		return "+" + digits
	}
}

// DialString writes e164 in format f with country code cc, as formatNumber does, and
// reports whether the result reads back (ParseNumber, the way a carrier with that format
// reads a user part) as exactly e164. It is false for input that is not "+" and digits,
// and for numbers that a national format cannot carry unchanged: with country code 91,
// +910441234567 is written "00441234567" in national_0, which reads back as the
// international number +441234567, and +9100441234567 likewise in national (ADR 0037).
// It is also false for real numbers whose national significant number starts with 0
// (Italy +39 0…, Côte d'Ivoire +225 0…), which a national format cannot write
// unambiguously; such numbers need an e164_* format.
func DialString(e164 string, f NumberFormat, cc string) (string, bool) {
	s := formatNumber(e164, f, cc)
	back, ok := ParseNumber(s, f, cc)
	return s, ok && back == e164
}

// ParseNumber turns a number received from a trunk (a SIP user part) into
// E.164 using the trunk's format and country code. Visual separators
// ("-", ".", "(", ")", " ") are removed. "+…" and "00…" are international
// whatever the format. Otherwise: e164_* formats read the digits as E.164;
// national_0 reads "0…" as national and anything else as E.164 digits;
// national reads "0…" or plain digits as national. It returns false for
// anything that does not give 1 to 15 digits, such as "anonymous".
func ParseNumber(user string, f NumberFormat, cc string) (string, bool) {
	s := strings.Map(func(r rune) rune {
		switch r {
		case '-', '.', '(', ')', ' ':
			return -1
		}
		return r
	}, user)
	var digits string
	switch {
	case strings.HasPrefix(s, "+"):
		digits = s[1:]
	case strings.HasPrefix(s, internationalPrefix):
		digits = s[len(internationalPrefix):]
	case f == FormatNational0 && strings.HasPrefix(s, "0"),
		f == FormatNational && strings.HasPrefix(s, "0"):
		if cc == "" {
			return "", false
		}
		digits = cc + s[1:]
	case f == FormatNational:
		if cc == "" {
			return "", false
		}
		digits = cc + s
	default:
		digits = s
	}
	if len(digits) == 0 || len(digits) > 15 || !isDigits(digits) {
		return "", false
	}
	return "+" + digits, true
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
