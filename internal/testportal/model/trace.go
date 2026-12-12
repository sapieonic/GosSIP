package model

import "strings"

// TraceIDFromTraceParent returns the trace id of a W3C traceparent
// ("00-<32 hex>-<16 hex>-<2 hex>"), or "" when tp is not a valid one. The portal reads
// trace ids for display only and has no OpenTelemetry SDK.
func TraceIDFromTraceParent(tp string) string {
	parts := strings.Split(strings.TrimSpace(tp), "-")
	if len(parts) < 4 || len(parts[0]) != 2 || parts[0] == "ff" || len(parts[2]) != 16 || len(parts[3]) != 2 ||
		!isHex(parts[0]) || !isHex(parts[2]) || !isHex(parts[3]) || parts[2] == "0000000000000000" ||
		(parts[0] == "00" && len(parts) != 4) {
		return ""
	}
	if !ValidTraceID(parts[1]) {
		return ""
	}
	return parts[1]
}

// ValidTraceID reports whether s is a W3C trace id: 32 lower-case hex digits, not all zero.
func ValidTraceID(s string) bool {
	return len(s) == 32 && isHex(s) && s != "00000000000000000000000000000000"
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return s != ""
}
