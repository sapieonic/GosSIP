package simtrunk

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/emiago/sipgo/sip"
)

var q850Text = map[int]string{
	1:   "Unallocated (unassigned) number",
	16:  "Normal call clearing",
	17:  "User busy",
	18:  "No user responding",
	19:  "No answer from user (user alerted)",
	21:  "Call rejected",
	28:  "Invalid number format",
	31:  "Normal, unspecified",
	34:  "No circuit/channel available",
	38:  "Network out of order",
	41:  "Temporary failure",
	42:  "Switching equipment congestion",
	102: "Recovery on timer expiry",
	127: "Interworking, unspecified",
}

// Q850Reason returns a Reason header value for a Q.850 cause.
func Q850Reason(cause int) string {
	if t, ok := q850Text[cause]; ok {
		return fmt.Sprintf("Q.850;cause=%d;text=%q", cause, t)
	}
	return fmt.Sprintf("Q.850;cause=%d", cause)
}

// hasToken reports whether any header with this name lists the token (comma
// separated, case insensitive).
func hasToken(m sip.Message, name, token string) bool {
	for _, h := range m.GetHeaders(name) {
		for v := range strings.SplitSeq(h.Value(), ",") {
			if strings.EqualFold(strings.TrimSpace(v), token) {
				return true
			}
		}
	}
	return false
}

// sessionExpires parses "delta;refresher=uac" from Session-Expires (or its
// compact form x). ok is false when the header is absent or malformed.
func sessionExpires(m sip.Message) (delta int, refresher string, ok bool) {
	h := firstHeader(m, "Session-Expires")
	if h == nil {
		h = firstHeader(m, "x")
	}
	if h == nil {
		return 0, "", false
	}
	parts := strings.Split(h.Value(), ";")
	d, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || d <= 0 {
		return 0, "", false
	}
	for _, p := range parts[1:] {
		k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
		if strings.EqualFold(k, "refresher") {
			refresher = strings.ToLower(strings.TrimSpace(v))
		}
	}
	return d, refresher, true
}

// firstHeader returns the first header with this name, or nil.
func firstHeader(m sip.Message, name string) sip.Header {
	if hs := m.GetHeaders(name); len(hs) > 0 {
		return hs[0]
	}
	return nil
}

func addHeaders(m sip.Message, hs []Header) {
	for _, h := range hs {
		m.AppendHeader(sip.NewHeader(h.Name, h.Value))
	}
}

func reasonPhrase(code int, given string) string {
	if given != "" {
		return given
	}
	if p, ok := phrases[code]; ok {
		return p
	}
	switch {
	case code < 200:
		return "Session Progress"
	case code < 300:
		return "OK"
	default:
		return "Error"
	}
}

// phrases are the RFC 3261 reason phrases (US spelling is part of the protocol).
var phrases = map[int]string{
	100: "Trying", 180: "Ringing", 181: "Call Is Being Forwarded", 182: "Queued", 183: "Session Progress",
	200: "OK", 202: "Accepted",
	401: "Unauthorized", //nolint:misspell // RFC 3261 reason phrase
	400: "Bad Request", 403: "Forbidden", 404: "Not Found", 405: "Method Not Allowed",
	407: "Proxy Authentication Required", 408: "Request Timeout", 415: "Unsupported Media Type",
	420: "Bad Extension", 421: "Extension Required", 422: "Session Interval Too Small", 423: "Interval Too Brief",
	429: "Too Many Requests", 480: "Temporarily Unavailable", 481: "Call/Transaction Does Not Exist",
	484: "Address Incomplete", 486: "Busy Here", 487: "Request Terminated", 488: "Not Acceptable Here",
	491: "Request Pending", 500: "Server Internal Error", 502: "Bad Gateway", 503: "Service Unavailable",
	504: "Server Time-out", 600: "Busy Everywhere", 603: "Decline", 604: "Does Not Exist Anywhere",
}
