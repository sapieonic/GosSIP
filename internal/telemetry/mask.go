package telemetry

import "strings"

// maskAnonymous is what MaskE164 returns for anything that is not an E.164 number.
const maskAnonymous = "***"

// twoDigitCodes are the country calling codes of two digits (ITU-T E.164 zones 2 to 9);
// every other code in those zones has three digits, zones 1 and 7 have one (ADR 0036).
var twoDigitCodes = map[string]bool{
	"20": true, "27": true, "30": true, "31": true, "32": true, "33": true, "34": true, "36": true,
	"39": true, "40": true, "41": true, "43": true, "44": true, "45": true, "46": true, "47": true,
	"48": true, "49": true, "51": true, "52": true, "53": true, "54": true, "55": true, "56": true,
	"57": true, "58": true, "60": true, "61": true, "62": true, "63": true, "64": true, "65": true,
	"66": true, "81": true, "82": true, "84": true, "86": true, "90": true, "91": true, "92": true,
	"93": true, "94": true, "95": true, "98": true,
}

// MaskE164 reduces a telephone number to its country calling code and last two digits
// ("+919876543210" → "+91***10"), the only form of a number allowed in span attributes
// (ADR 0036). One leading "+" is optional; anything that is not 7 to 15 digits starting
// with 1–9 gives "***". The last two digits are kept only when at least four stay hidden.
func MaskE164(s string) string {
	d := strings.TrimPrefix(s, "+")
	if len(d) < 7 || len(d) > 15 || d[0] < '1' || d[0] > '9' {
		return maskAnonymous
	}
	for i := 0; i < len(d); i++ {
		if d[i] < '0' || d[i] > '9' {
			return maskAnonymous
		}
	}
	cc := 3
	switch {
	case d[0] == '1' || d[0] == '7':
		cc = 1
	case twoDigitCodes[d[:2]]:
		cc = 2
	}
	masked := "+" + d[:cc] + maskAnonymous
	if len(d)-cc-2 >= 4 {
		masked += d[len(d)-2:]
	}
	return masked // guard:M32
}
