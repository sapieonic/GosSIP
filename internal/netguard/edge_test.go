package netguard

import (
	"slices"
	"testing"
)

// TestSIPStreamContentLengthForms: the Content-Length forms carriers and
// fuzzers produce, framed exactly as sipgo frames them (strconv.ParseUint
// base 10, 32 bits, after trimming spaces and tabs).
func TestSIPStreamContentLengthForms(t *testing.T) {
	t.Parallel()
	R, N := TrafficResponse, TrafficNew
	for _, tt := range []struct {
		name string
		cl   string
		body string
		want []Traffic
		ok   bool
	}{
		{"leading zeros", "0003", "abc", []Traffic{R, N}, true},
		{"tab after the value", "3\t", "abc", []Traffic{R, N}, true},
		{"folded with trailing tab", "\r\n\t3\t", "abc", []Traffic{R, N}, true},
		{"plus sign", "+3", "abc", nil, false},
		{"2^32-1 is too large", "4294967295", "", nil, false},
		{"2^32 overflows", "4294967296", "", nil, false},
		{"20 digits", "99999999999999999999", "", nil, false},
		{"empty", "", "", nil, false},
		{"name in another case", "", "", nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hdr := "Content-Length: " + tt.cl
			if tt.name == "name in another case" {
				hdr = "content-LENGTH: 3"
				tt.body, tt.want, tt.ok = "abc", []Traffic{R, N}, true
			}
			got, ok := completed("SIP/2.0 200 OK\r\n" + via + "\r\n" + hdr + "\r\n\r\n" + tt.body + sInvite)
			if ok != tt.ok || !slices.Equal(got, tt.want) {
				t.Fatalf("got %v ok=%v, want %v ok=%v", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestTrafficStringAll(t *testing.T) {
	t.Parallel()
	for k, want := range map[Traffic]string{
		TrafficNew: "new", TrafficDialog: "dialog", TrafficResponse: "response",
		TrafficConn: "conn", TrafficKnown: "known_dialog", TrafficStray: "stray_response", Traffic(99): "unknown",
	} {
		if got := k.String(); got != want {
			t.Errorf("%d: %q, want %q", k, got, want)
		}
	}
}
