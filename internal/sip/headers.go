package sip

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	siplib "github.com/emiago/sipgo/sip"
)

// Header names and compact forms the helpers below look at.
const (
	HeaderSessionExpires = "Session-Expires"
	HeaderMinSE          = "Min-SE"
	HeaderRequire        = "Require"
	HeaderSupported      = "Supported"
	HeaderRetryAfter     = "Retry-After"
	HeaderRSeq           = "RSeq"
	HeaderRAck           = "RAck"
)

var compactNames = map[string]string{
	HeaderSessionExpires: "x",
	HeaderSupported:      "k",
}

// headerValues returns the values of every header line called name or its
// compact form, in order.
func headerValues(m siplib.Message, name string) []string {
	hs := m.GetHeaders(name)
	if c, ok := compactNames[name]; ok {
		hs = append(hs, m.GetHeaders(c)...)
	}
	out := make([]string, 0, len(hs))
	for _, h := range hs {
		out = append(out, h.Value())
	}
	return out
}

var errSyntax = errors.New("sip: header syntax")

// parseDelta parses delta-seconds (1*DIGIT, at most 10 digits, fits int32
// range by RFC 3261 §25: up to 2^32-1; we cap at a day for timers).
func parseDelta(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 10 || !isDigits(s) {
		return 0, errSyntax
	}
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return 0, errSyntax
	}
	return int(n), nil
}

// SessionExpires is a Session-Expires header value (RFC 4028 §4).
type SessionExpires struct {
	Delta     int    // seconds
	Refresher string // "uac", "uas" or "" when absent
}

// String renders s as a header value.
func (s SessionExpires) String() string {
	v := strconv.Itoa(s.Delta)
	if s.Refresher != "" {
		v += ";refresher=" + s.Refresher
	}
	return v
}

// ParseSessionExpires parses "delta-seconds *(;param)". refresher must be
// uac or uas (case-insensitive) when present; other params are ignored.
func ParseSessionExpires(v string) (SessionExpires, error) {
	delta, params := cutUnquoted(v, ';')
	n, err := parseDelta(delta)
	if err != nil {
		return SessionExpires{}, fmt.Errorf("sip: Session-Expires %q: %w", v, err)
	}
	se := SessionExpires{Delta: n}
	for len(params) > 0 {
		var p string
		p, params = cutUnquoted(params, ';')
		name, val, _ := strings.Cut(p, "=")
		if !strings.EqualFold(strings.TrimSpace(name), "refresher") {
			continue
		}
		switch r := strings.ToLower(strings.TrimSpace(val)); r {
		case "uac", "uas":
			se.Refresher = r
		default:
			return SessionExpires{}, fmt.Errorf("sip: Session-Expires %q: bad refresher: %w", v, errSyntax)
		}
	}
	return se, nil
}

// SessionExpiresFromMessage returns the Session-Expires (or "x") header of m.
func SessionExpiresFromMessage(m siplib.Message) (SessionExpires, bool, error) {
	vs := headerValues(m, HeaderSessionExpires)
	if len(vs) == 0 {
		return SessionExpires{}, false, nil
	}
	se, err := ParseSessionExpires(vs[0])
	return se, err == nil, err
}

// ParseMinSE parses a Min-SE value: delta-seconds with optional params.
func ParseMinSE(v string) (int, error) {
	delta, _ := cutUnquoted(v, ';')
	n, err := parseDelta(delta)
	if err != nil {
		return 0, fmt.Errorf("sip: Min-SE %q: %w", v, err)
	}
	return n, nil
}

// MinSEFromMessage returns the Min-SE header of m.
func MinSEFromMessage(m siplib.Message) (int, bool, error) {
	vs := headerValues(m, HeaderMinSE)
	if len(vs) == 0 {
		return 0, false, nil
	}
	n, err := ParseMinSE(vs[0])
	return n, err == nil, err
}

// OptionTags returns the option tags of every header line called name
// (Require, Supported, Proxy-Require, Unsupported; Supported also as "k"),
// split on commas, trimmed, lower-cased and de-duplicated, in order.
func OptionTags(m siplib.Message, name string) []string {
	var out []string
	for _, v := range headerValues(m, name) {
		for t := range strings.SplitSeq(v, ",") {
			t = strings.ToLower(strings.TrimSpace(t))
			if t != "" && !contains(out, t) {
				out = append(out, t)
			}
		}
	}
	return out
}

// HasOptionTag reports whether a header called name in m lists tag
// (case-insensitive), for example HasOptionTag(res, HeaderRequire, "100rel").
func HasOptionTag(m siplib.Message, name, tag string) bool {
	return contains(OptionTags(m, name), strings.ToLower(tag))
}

// UnsupportedTags returns the tags m requires (Require) that are not in
// supported, for a 420 Bad Extension with an Unsupported header.
func UnsupportedTags(m siplib.Message, supported ...string) []string {
	var out []string
	for _, t := range OptionTags(m, HeaderRequire) {
		ok := false
		for _, s := range supported {
			if strings.EqualFold(s, t) {
				ok = true
				break
			}
		}
		if !ok {
			out = append(out, t)
		}
	}
	return out
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// ParseRetryAfter parses a Retry-After value (RFC 3261 §20.33):
// delta-seconds, an optional "(comment)" and optional params such as
// ;duration=. Only the delta is returned.
func ParseRetryAfter(v string) (time.Duration, error) {
	v = strings.TrimSpace(v)
	end := 0
	for end < len(v) && v[end] >= '0' && v[end] <= '9' {
		end++
	}
	n, err := parseDelta(v[:end])
	if err != nil {
		return 0, fmt.Errorf("sip: Retry-After %q: %w", v, err)
	}
	rest := strings.TrimSpace(v[end:])
	if rest != "" && rest[0] != '(' && rest[0] != ';' {
		return 0, fmt.Errorf("sip: Retry-After %q: %w", v, errSyntax)
	}
	return time.Duration(n) * time.Second, nil
}

// RetryAfterFromMessage returns the Retry-After of m, if present and valid.
func RetryAfterFromMessage(m siplib.Message) (time.Duration, bool) {
	vs := headerValues(m, HeaderRetryAfter)
	if len(vs) == 0 {
		return 0, false
	}
	d, err := ParseRetryAfter(vs[0])
	return d, err == nil
}

// ParseRSeq parses an RSeq value (RFC 3262): 1..2^32-1.
func ParseRSeq(v string) (uint32, error) {
	n, err := parseDelta(v)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("sip: RSeq %q: %w", v, errSyntax)
	}
	return uint32(n), nil
}

// RAck is an RAck header value (RFC 3262 §7.2): the RSeq and CSeq of the
// reliable provisional response being acknowledged, and its method.
type RAck struct {
	RSeq   uint32
	CSeq   uint32
	Method siplib.RequestMethod
}

// String renders r as a header value, "RSeq CSeq Method".
func (r RAck) String() string {
	return strconv.FormatUint(uint64(r.RSeq), 10) + " " + strconv.FormatUint(uint64(r.CSeq), 10) + " " + string(r.Method)
}

// ParseRAck parses "response-num SP CSeq-num SP Method".
func ParseRAck(v string) (RAck, error) {
	f := strings.Fields(v)
	if len(f) != 3 {
		return RAck{}, fmt.Errorf("sip: RAck %q: %w", v, errSyntax)
	}
	rseq, err1 := parseDelta(f[0])
	cseq, err2 := parseDelta(f[1])
	if err1 != nil || err2 != nil || rseq == 0 || !isToken(f[2]) {
		return RAck{}, fmt.Errorf("sip: RAck %q: %w", v, errSyntax)
	}
	return RAck{RSeq: uint32(rseq), CSeq: uint32(cseq), Method: siplib.RequestMethod(strings.ToUpper(f[2]))}, nil
}

func isToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 'A' || c > 'Z' && c < 'a' || c > 'z' {
			return false
		}
	}
	return true
}
