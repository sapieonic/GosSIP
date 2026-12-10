package sip

import (
	"reflect"
	"strings"
	"testing"

	siplib "github.com/emiago/sipgo/sip"
)

func TestParseReasons(t *testing.T) {
	tests := []struct {
		in   string
		want []Reason
	}{
		{`Q.850;cause=16;text="Normal call clearing"`, []Reason{{ProtocolQ850, 16, "Normal call clearing"}}},
		{`Q.850;cause=16;text="Normal call clearing", SIP;cause=200;text="OK"`,
			[]Reason{{ProtocolQ850, 16, "Normal call clearing"}, {ProtocolSIP, 200, "OK"}}},
		{`SIP;cause=487;text="Request Terminated", Q.850;cause=31`,
			[]Reason{{ProtocolSIP, 487, "Request Terminated"}, {ProtocolQ850, 31, ""}}},
		{`q.850 ; cause = 17 ; text = "User busy"`, []Reason{{ProtocolQ850, 17, "User busy"}}},
		{`sip;cause=486`, []Reason{{ProtocolSIP, 486, ""}}},
		{`Q.850;text="a, b; c";cause=34`, []Reason{{ProtocolQ850, 34, "a, b; c"}}},
		{`Q.850;cause=21;text="say \"no\", please"`, []Reason{{ProtocolQ850, 21, `say "no", please`}}},
		{`Q.850;cause=16;text=Normal`, []Reason{{ProtocolQ850, 16, "Normal"}}},
		{`Q.850;cause=16;cause=17`, []Reason{{ProtocolQ850, 16, ""}}},
		{`RELEASE_CAUSE;cause=7`, []Reason{{"RELEASE_CAUSE", 7, ""}}},
		{`Q.850;cause=16;x-foo=bar;text="t"`, []Reason{{ProtocolQ850, 16, "t"}}},
		{`Q.850;cause=16;text="unterminated, SIP;cause=200`, []Reason{{ProtocolQ850, 16, "unterminated, SIP;cause=200"}}},
		// invalid entries are skipped
		{``, nil},
		{`,,`, nil},
		{`Q.850`, nil},
		{`Q.850;cause=`, nil},
		{`Q.850;cause=0`, nil},
		{`Q.850;cause=128`, nil},
		{`Q.850;cause=1a`, nil},
		{`Q.850;cause=0016`, nil},
		{`SIP;cause=99`, nil},
		{`SIP;cause=700`, nil},
		{`;cause=16`, nil},
		{`Q 850;cause=16`, nil},
		{`Q.850;cause=-1`, nil},
		{`Q.850;cause=99, garbage, SIP;cause=503`, []Reason{{ProtocolQ850, 99, ""}, {ProtocolSIP, 503, ""}}},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got := ParseReasons(tt.in)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("ParseReasons(%q) = %#v, want %#v", tt.in, got, tt.want)
			}
		})
	}
}

func TestParseReason(t *testing.T) {
	tests := []struct {
		in   string
		want int
		ok   bool
	}{
		{`Q.850;cause=16`, 16, true},
		{`SIP;cause=200;text="OK", Q.850;cause=16;text="Normal, clearing"`, 16, true},
		{`SIP;cause=486`, 0, false},
		{`Q.850;cause=300`, 0, false},
		{``, 0, false},
	}
	for _, tt := range tests {
		got, ok := ParseReason(tt.in)
		if got != tt.want || ok != tt.ok {
			t.Errorf("ParseReason(%q) = %d, %v; want %d, %v", tt.in, got, ok, tt.want, tt.ok)
		}
	}
}

func TestReasonsFromMessage(t *testing.T) {
	req := siplib.NewRequest(siplib.BYE, siplib.Uri{Scheme: "sip", Host: "x"})
	req.AppendHeader(siplib.NewHeader("Reason", `SIP;cause=200;text="Call completed elsewhere"`))
	req.AppendHeader(siplib.NewHeader("Reason", `Q.850;cause=26`))
	if got := ReasonsFromMessage(req); len(got) != 2 || got[1].Cause != 26 {
		t.Fatalf("ReasonsFromMessage = %v", got)
	}
	if c, ok := Q850FromMessage(req); !ok || c != 26 {
		t.Fatalf("Q850FromMessage = %d, %v", c, ok)
	}
	empty := siplib.NewRequest(siplib.BYE, siplib.Uri{Scheme: "sip", Host: "x"})
	if _, ok := Q850FromMessage(empty); ok {
		t.Fatal("Q850FromMessage on no header")
	}
}

func TestReasonString(t *testing.T) {
	tests := []struct {
		r    Reason
		want string
	}{
		{Q850Reason(16, "Normal call clearing"), `Q.850;cause=16;text="Normal call clearing"`},
		{Q850Reason(31, ""), `Q.850;cause=31`},
		{Reason{ProtocolSIP, 487, `a "q" \ b`}, `SIP;cause=487;text="a \"q\" \\ b"`},
		{Reason{ProtocolQ850, 16, "line\r\nInjected: x"}, `Q.850;cause=16;text="lineInjected: x"`},
	}
	for _, tt := range tests {
		if got := tt.r.String(); got != tt.want {
			t.Errorf("String() = %q, want %q", got, tt.want)
		}
		if h := tt.r.Header(); h.Name() != "Reason" || h.Value() != tt.want {
			t.Errorf("Header() = %v", h)
		}
		// Round trip.
		if got := ParseReasons(tt.r.String()); len(got) != 1 || got[0] != stripControl(tt.r) {
			t.Errorf("round trip of %q = %v", tt.r.String(), got)
		}
	}
}

func stripControl(r Reason) Reason {
	b := make([]byte, 0, len(r.Text))
	for i := 0; i < len(r.Text); i++ {
		if c := r.Text[i]; c >= 0x20 && c != 0x7f {
			b = append(b, c)
		}
	}
	r.Text = string(b)
	return r
}

func FuzzParseReason(f *testing.F) {
	for _, s := range []string{
		`Q.850;cause=16;text="Normal call clearing"`,
		`Q.850;cause=16;text="Normal call clearing", SIP;cause=200;text="OK"`,
		`SIP;cause=487;text="a, b; \"c\""`,
		`q.850;cause=127`,
		`Q.850;text="unterminated`,
		`,;=",\`,
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		rs := ParseReasons(s)
		for _, r := range rs {
			switch r.Protocol {
			case ProtocolQ850:
				if r.Cause < 1 || r.Cause > 127 {
					t.Fatalf("Q.850 cause %d out of range", r.Cause)
				}
			case ProtocolSIP:
				if r.Cause < 100 || r.Cause > 699 {
					t.Fatalf("SIP cause %d out of range", r.Cause)
				}
			}
			// What we render parses back to the same value (text without
			// control characters), and never contains a line break.
			out := r.String()
			if strings.ContainsAny(out, "\r\n") {
				t.Fatalf("rendered reason contains a line break: %q", out)
			}
			back := ParseReasons(out)
			if len(back) != 1 || back[0] != stripControl(r) {
				t.Fatalf("round trip %q -> %q -> %v", s, out, back)
			}
		}
		q, ok := ParseReason(s)
		if ok && (q < 1 || q > 127) {
			t.Fatalf("ParseReason = %d", q)
		}
	})
}
