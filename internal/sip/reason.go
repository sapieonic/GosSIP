package sip

import (
	"strconv"
	"strings"

	siplib "github.com/emiago/sipgo/sip"
)

// Reason header protocols (RFC 3326).
const (
	ProtocolSIP  = "SIP"
	ProtocolQ850 = "Q.850"
)

// Reason is one reason-value of a Reason header (RFC 3326), for example
// Q.850;cause=16;text="Normal call clearing".
type Reason struct {
	Protocol string // ProtocolQ850, ProtocolSIP, or another token as received
	Cause    int
	Text     string // unquoted; may be empty
}

// String renders r as a Reason header value. Text is quoted and escaped;
// control characters are dropped so the value can never break a header line.
func (r Reason) String() string {
	var b strings.Builder
	b.WriteString(r.Protocol)
	b.WriteString(";cause=")
	b.WriteString(strconv.Itoa(r.Cause))
	if r.Text != "" {
		b.WriteString(`;text="`)
		for i := 0; i < len(r.Text); i++ {
			switch c := r.Text[i]; {
			case c == '"' || c == '\\':
				b.WriteByte('\\')
				b.WriteByte(c)
			case c < 0x20 || c == 0x7f:
				// dropped
			default:
				b.WriteByte(c)
			}
		}
		b.WriteByte('"')
	}
	return b.String()
}

// Header returns r as a Reason header.
func (r Reason) Header() siplib.Header { return siplib.NewHeader("Reason", r.String()) }

// Q850Reason is a Reason with protocol Q.850 for cause, with text if given.
func Q850Reason(cause int, text string) Reason {
	return Reason{Protocol: ProtocolQ850, Cause: cause, Text: text}
}

// ParseReasons parses a Reason header value with one or more comma-separated
// reason-values. Commas and semicolons inside quoted text are kept. Protocol
// names Q.850 and SIP are matched case-insensitively and returned in their
// canonical spelling. Values without a valid cause (Q.850: 1..127, SIP:
// 100..699, others: 0..999) are skipped; nothing is ever an error.
func ParseReasons(v string) []Reason {
	var out []Reason
	for len(v) > 0 {
		var item string
		item, v = nextItem(v)
		if r, ok := parseReasonValue(item); ok {
			out = append(out, r)
		}
	}
	return out
}

// ParseReason returns the first valid Q.850 cause in a Reason header value.
func ParseReason(v string) (q850 int, ok bool) {
	for _, r := range ParseReasons(v) {
		if r.Protocol == ProtocolQ850 {
			return r.Cause, true
		}
	}
	return 0, false
}

// ReasonsFromMessage parses every Reason header of m, in order.
func ReasonsFromMessage(m siplib.Message) []Reason {
	hs := m.GetHeaders("Reason")
	out := make([]Reason, 0, len(hs))
	for _, h := range hs {
		out = append(out, ParseReasons(h.Value())...)
	}
	return out
}

// Q850FromMessage returns the first Q.850 cause in any Reason header of m.
func Q850FromMessage(m siplib.Message) (int, bool) {
	for _, r := range ReasonsFromMessage(m) {
		if r.Protocol == ProtocolQ850 {
			return r.Cause, true
		}
	}
	return 0, false
}

// nextItem splits off the first comma-separated element of v, respecting
// quoted strings with backslash escapes.
func nextItem(v string) (item, rest string) { return cutUnquoted(v, ',') }

func parseReasonValue(s string) (Reason, bool) {
	proto, params := cutUnquoted(s, ';')
	proto = strings.TrimSpace(proto)
	if !isTokenString(proto) {
		return Reason{}, false
	}
	r := Reason{Protocol: proto, Cause: -1}
	switch {
	case strings.EqualFold(proto, ProtocolQ850):
		r.Protocol = ProtocolQ850
	case strings.EqualFold(proto, ProtocolSIP):
		r.Protocol = ProtocolSIP
	}
	for len(params) > 0 {
		var p string
		p, params = cutUnquoted(params, ';')
		name, val, _ := strings.Cut(p, "=")
		name, val = strings.TrimSpace(name), strings.TrimSpace(val)
		switch strings.ToLower(name) {
		case "cause":
			if r.Cause < 0 {
				r.Cause = parseCause(val)
			}
		case "text":
			if r.Text == "" {
				r.Text = unquote(val)
			}
		}
	}
	lo, hi := 0, 999
	switch r.Protocol {
	case ProtocolQ850:
		lo, hi = 1, 127
	case ProtocolSIP:
		lo, hi = 100, 699
	}
	if r.Cause < lo || r.Cause > hi {
		return Reason{}, false
	}
	return r, true
}

// cutUnquoted is strings.Cut on sep, ignoring sep inside quoted strings.
func cutUnquoted(s string, sep byte) (before, after string) {
	inQuote := false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case inQuote && c == '\\':
			i++
		case c == '"':
			inQuote = !inQuote
		case c == sep && !inQuote:
			return s[:i], s[i+1:]
		}
	}
	return s, ""
}

func parseCause(s string) int {
	if s == "" || len(s) > 3 {
		return -1
	}
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return -1
		}
		n = n*10 + int(s[i]-'0')
	}
	return n
}

// unquote removes surrounding quotes and backslash escapes. An unquoted
// token is returned as is; an unterminated quote keeps what follows it.
func unquote(s string) string {
	if len(s) == 0 || s[0] != '"' {
		return s
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s):
			i++
			b.WriteByte(s[i])
		case c == '"':
			return b.String()
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// isTokenString reports whether s is an RFC 3261 token.
func isTokenString(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !isHostChar(c) && strings.IndexByte(".!%*_+`'~", c) < 0 {
			return false
		}
	}
	return true
}

// isHostChar reports whether c is a letter, digit or hyphen.
func isHostChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-'
}
