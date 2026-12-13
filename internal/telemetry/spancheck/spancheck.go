// Package spancheck holds the checks, shared by the tests of every package that makes
// spans, that no personal data reaches a span (ADR 0036, ADR 0040): no telephone number
// and no IP address in a span name, the status description, an event name, a span, event
// or link attribute, or the resource.
package spancheck

import (
	"net/netip"
	"regexp"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// digitRun is a telephone number: 7 or more digits in a row.
var digitRun = regexp.MustCompile(`[0-9]{7,}`)

// NoPersonalData fails t if a span name, status description, event name or string
// attribute value of spans (of the span, its events, its links or its resource) holds a
// telephone number (a run of 7 or more digits) or an IP address. Values of idKeys
// (ULIDs, hex ids) are exempt from the digit check only: an id must never carry an
// address either. Non-string attributes are not checked (a number attribute is a count
// or a code, never a telephone number on these spans).
func NoPersonalData(t testing.TB, spans []sdktrace.ReadOnlySpan, idKeys ...attribute.Key) {
	t.Helper()
	ids := make(map[attribute.Key]bool, len(idKeys))
	for _, k := range idKeys {
		ids[k] = true
	}
	text := func(what, s string, isID bool) {
		t.Helper()
		if !isID && digitRun.MatchString(s) {
			t.Errorf("%s = %q holds a telephone number", what, s)
		}
		if HasIP(s) {
			t.Errorf("%s = %q holds an IP address", what, s)
		}
	}
	check := func(where string, kvs []attribute.KeyValue) {
		t.Helper()
		for _, kv := range kvs {
			var vals []string
			switch kv.Value.Type() {
			case attribute.STRING:
				vals = []string{kv.Value.AsString()}
			case attribute.STRINGSLICE:
				vals = kv.Value.AsStringSlice()
			}
			for _, s := range vals {
				text(where+" "+string(kv.Key), s, ids[kv.Key])
			}
		}
	}
	for _, s := range spans {
		text("span name", s.Name(), false)
		text(s.Name()+": status description", s.Status().Description, false)
		check(s.Name()+": attribute", s.Attributes())
		for _, e := range s.Events() {
			text(s.Name()+": event name", e.Name, false)
			check(s.Name()+": event "+e.Name, e.Attributes)
		}
		for _, l := range s.Links() {
			check(s.Name()+": link attribute", l.Attributes)
		}
		if r := s.Resource(); r != nil {
			check(s.Name()+": resource", r.Attributes())
		}
	}
}

// HasIP reports whether s holds an IPv4 or IPv6 address: s itself, or one of its parts
// split at the separators of SIP and URL syntax (@ / ; , = < > " ' and white space) and
// at '-' and '_', which carriers use to join an address to other text in a Call-ID
// ("198.51.100.7_5060_abc"); each part alone, with a port (host:port, [v6]:port) or in
// brackets.
func HasIP(s string) bool {
	if isAddr(s) {
		return true
	}
	parts := strings.FieldsFunc(s, func(r rune) bool {
		switch r {
		case '@', '/', ';', ',', '=', '<', '>', '"', '\'', ' ', '\t', '\n', '\r', '-', '_':
			return true
		}
		return false
	})
	for _, p := range parts {
		if isAddr(p) {
			return true
		}
	}
	return false
}

// isAddr reports whether p is an address, an address and port, or a bracketed address,
// optionally after a scheme such as "sip:".
func isAddr(p string) bool {
	for {
		if _, err := netip.ParseAddr(p); err == nil {
			return true
		}
		if _, err := netip.ParseAddrPort(p); err == nil {
			return true
		}
		if b, ok := strings.CutPrefix(p, "["); ok {
			if b, ok := strings.CutSuffix(b, "]"); ok {
				if _, err := netip.ParseAddr(b); err == nil {
					return true
				}
			}
		}
		// "sip:1.2.3.4": drop a leading scheme (letters then a colon) and try again.
		i := strings.IndexByte(p, ':')
		if i <= 0 || !isScheme(p[:i]) {
			return false
		}
		p = p[i+1:]
	}
}

func isScheme(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}
