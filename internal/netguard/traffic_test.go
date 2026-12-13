package netguard

import (
	"strings"
	"testing"

	siplib "github.com/emiago/sipgo/sip"
)

// msg joins lines with CRLF and ends the header section.
func msg(lines ...string) string { return strings.Join(lines, "\r\n") + "\r\n\r\n" }

const via = "Via: SIP/2.0/UDP 203.0.113.5:5060;branch=z9hG4bK776asdhds"

var classifyCases = []struct {
	name string
	in   string
	want Traffic
}{
	{"empty", "", TrafficDialog},
	{"crlf keepalive", "\r\n\r\n", TrafficDialog},
	{"200 OK", msg("SIP/2.0 200 OK", via, "To: <sip:b@x>;tag=1"), TrafficResponse},
	{"100 Trying", msg("SIP/2.0 100 Trying", via), TrafficResponse},
	{"183 multiword reason", msg("SIP/2.0 183 Session Progress", via), TrafficResponse},
	{"response after crlf", "\r\n" + msg("SIP/2.0 180 Ringing", via), TrafficResponse},
	{"lower-case version is not trusted", msg("sip/2.0 200 OK"), TrafficNew},
	{"response-looking request", msg("SIP/2.0 200 SIP/2.0"), TrafficNew},
	{"response-looking request sip", msg("SIP/2.0 200 sip"), TrafficNew},
	{"response without crlf", "SIP/2.0 200 OK\r\n" + via, TrafficResponse},
	// A response no client transaction of the edge can match is stray (audit DOS-2): its
	// first Via has no RFC 3261 branch. The check is lenient about spelling.
	{"response without headers", "SIP/2.0 200 OK", TrafficStray},
	{"response without Via", msg("SIP/2.0 200 OK", "Call-ID: x"), TrafficStray},
	{"response Via without branch", msg("SIP/2.0 200 OK", "Via: SIP/2.0/UDP 203.0.113.5:5060"), TrafficStray},
	{"response RFC 2543 branch", msg("SIP/2.0 200 OK", "Via: SIP/2.0/UDP 203.0.113.5;branch=1234"), TrafficStray},
	{"response cookie in another param", msg("SIP/2.0 200 OK", "Via: SIP/2.0/UDP 203.0.113.5;received=z9hG4bK1"), TrafficStray},
	{"response branch only in a later hop", msg("SIP/2.0 200 OK", "Via: SIP/2.0/UDP 1.2.3.4, SIP/2.0/UDP 5.6.7.8;branch=z9hG4bK2"), TrafficStray},
	{"response branch only in a later Via", msg("SIP/2.0 200 OK", "Via: SIP/2.0/UDP 1.2.3.4", via), TrafficStray},
	{"response branch with spaces", msg("SIP/2.0 200 OK", "Via: SIP/2.0/UDP 1.2.3.4 ; BRANCH = Z9HG4BKabc"), TrafficResponse},
	{"response compact Via", msg("SIP/2.0 200 OK", "v: SIP/2.0/UDP 1.2.3.4;rport=5;branch=z9hG4bKabc"), TrafficResponse},
	{"response folded Via", msg("SIP/2.0 200 OK", "Via: SIP/2.0/UDP 1.2.3.4", " ;branch=z9hG4bKabc"), TrafficResponse},
	{"stray response behind a request", msg("BYE sip:a@x SIP/2.0", "To: <sip:a@x>;tag=1", "Content-Length: 0") + msg("SIP/2.0 200 OK"), TrafficStray},
	{"response missing reason", msg("SIP/2.0 200"), TrafficNew},

	{"new INVITE", msg("INVITE sip:a@x SIP/2.0", via, "To: <sip:a@x>", "From: <sip:b@y>;tag=9"), TrafficNew},
	{"re-INVITE", msg("INVITE sip:a@x SIP/2.0", via, "To: <sip:a@x>;tag=abc", "From: <sip:b@y>;tag=9"), TrafficDialog},
	{"re-INVITE compact", msg("INVITE sip:a@x SIP/2.0", "t: <sip:a@x>;tag=abc"), TrafficDialog},
	{"re-INVITE header name case", msg("INVITE sip:a@x SIP/2.0", "TO : <sip:a@x>;tag=abc"), TrafficDialog},
	{"upper-case TAG (sipgo ignores it)", msg("INVITE sip:a@x SIP/2.0", "To: <sip:a@x>;TAG=abc"), TrafficNew},
	{"space after semicolon (sipgo ignores it)", msg("INVITE sip:a@x SIP/2.0", "To: <sip:a@x>; tag=abc"), TrafficNew},
	{"space before equals (sipgo ignores it)", msg("INVITE sip:a@x SIP/2.0", "To: <sip:a@x>;tag =abc"), TrafficNew},
	{"second tag param", msg("INVITE sip:a@x SIP/2.0", "To: <sip:a@x>;tag=;tag=b"), TrafficDialog},
	// Threat model §7.2: sipgo keeps the last tag parameter, and its value runs to the next
	// ';', so a later empty tag= leaves it with no tag.
	{"tag, space, empty tag (§7.2)", "INVITE :00 SIP\r\nTo: <sip:00>;tag=0 ;tag=\r\n\r\n", TrafficNew},
	{"BYE tag, space, empty tag", msg("BYE sip:a@b SIP/2.0", "To: <sip:a@b>;tag=abc ;tag=", "Call-ID: x", "CSeq: 2 BYE"), TrafficNew},
	{"tag then empty tag", msg("BYE sip:a@b SIP/2.0", "To: <sip:a@b>;tag=abc;tag="), TrafficNew},
	{"tag with trailing space", msg("INVITE :00 SIP", "To: <sip:00>;tag=0 "), TrafficDialog},
	{"tag, space, other param", msg("BYE sip:a@b SIP/2.0", "To: <sip:a@b>;tag=abc ;x=1"), TrafficDialog},
	{"tag with inner space", msg("BYE sip:a@b SIP/2.0", "To: <sip:a@b>;tag=abc x"), TrafficNew},
	{"re-INVITE addr-spec", msg("INVITE sip:a@x SIP/2.0", "To: sip:a@x;tag=abc"), TrafficDialog},
	{"lower-case method", msg("invite sip:a@x SIP/2.0", "To: <sip:a@x>;tag=abc"), TrafficDialog},
	{"folded To", msg("INVITE sip:a@x SIP/2.0", "To: <sip:a@x>", " ;tag=abc"), TrafficDialog},
	{"tag in URI only", msg("INVITE sip:a@x SIP/2.0", "To: <sip:a@x;tag=abc>"), TrafficNew},
	{"tag in display name", msg("INVITE sip:a@x SIP/2.0", `To: "x;tag=1" <sip:a@x>`), TrafficNew},
	{"escaped quote", msg("INVITE sip:a@x SIP/2.0", `To: "x\";tag=1" <sip:a@x>`), TrafficNew},
	{"empty tag", msg("INVITE sip:a@x SIP/2.0", "To: <sip:a@x>;tag="), TrafficNew},
	{"tagx param", msg("INVITE sip:a@x SIP/2.0", "To: <sip:a@x>;tagx=1"), TrafficNew},
	{"From tag only", msg("INVITE sip:a@x SIP/2.0", "From: <sip:b@y>;tag=9", "To: <sip:a@x>"), TrafficNew},
	{"second To ignored", msg("INVITE sip:a@x SIP/2.0", "To: <sip:a@x>", "To: <sip:a@x>;tag=1"), TrafficNew},
	// A request with a repeated To, From, Call-ID or CSeq header is never in-dialog: sipgo keeps
	// the last of them, the classifier would have to guess which one counts (audit DOS-1).
	{"two To headers, first tagged", msg("BYE sip:a@x SIP/2.0", "To: <sip:a@x>;tag=1", "To: <sip:a@x>"), TrafficNew},
	{"two To headers, both tagged", msg("INVITE sip:a@x SIP/2.0", "To: <sip:a@x>;tag=1", "t: <sip:a@x>;tag=2"), TrafficNew},
	{"repeated From", msg("BYE sip:a@x SIP/2.0", "To: <sip:a@x>;tag=1", "From: <sip:b@y>;tag=9", "f: <sip:c@y>;tag=8"), TrafficNew},
	{"repeated CSeq", msg("BYE sip:a@x SIP/2.0", "To: <sip:a@x>;tag=1", "CSeq: 2 BYE", "CSeq: 3 BYE"), TrafficNew},
	{"repeated Call-ID", msg("BYE sip:a@x SIP/2.0", "To: <sip:a@x>;tag=1", "Call-ID: a", "i: b"), TrafficNew},
	{"repeated To on ACK", msg("ACK sip:a@x SIP/2.0", "To: <sip:a@x>;tag=1", "To: <sip:a@x>"), TrafficNew},
	{"tag in body", "INVITE sip:a@x SIP/2.0\r\nTo: <sip:a@x>\r\n\r\nTo: <sip:a@x>;tag=1\r\n", TrafficNew},
	{"Totally not To", msg("INVITE sip:a@x SIP/2.0", "Tox: <sip:a@x>;tag=1"), TrafficNew},
	{"bare LF lines", "INVITE sip:a@x SIP/2.0\nTo: <sip:a@x>;tag=1\n\n", TrafficNew},

	{"ACK", msg("ACK sip:a@x SIP/2.0", "To: <sip:a@x>;tag=1"), TrafficDialog},
	{"ACK no tag", msg("ACK sip:a@x SIP/2.0"), TrafficDialog},
	{"CANCEL", msg("CANCEL sip:a@x SIP/2.0", "To: <sip:a@x>"), TrafficDialog},
	{"BYE", msg("BYE sip:a@x SIP/2.0", "To: <sip:a@x>;tag=1"), TrafficDialog},
	{"BYE no tag", msg("BYE sip:a@x SIP/2.0", "To: <sip:a@x>"), TrafficNew},
	{"PRACK", msg("PRACK sip:a@x SIP/2.0", "To: <sip:a@x>;tag=1"), TrafficDialog},
	{"UPDATE", msg("UPDATE sip:a@x SIP/2.0", "To: <sip:a@x>;tag=1"), TrafficDialog},
	{"INFO", msg("INFO sip:a@x SIP/2.0", "To: <sip:a@x>;tag=1"), TrafficDialog},
	{"OPTIONS", msg("OPTIONS sip:a@x SIP/2.0", "To: <sip:a@x>"), TrafficNew},
	{"OPTIONS with tag", msg("OPTIONS sip:a@x SIP/2.0", "To: <sip:a@x>;tag=1"), TrafficNew},
	{"REGISTER with tag", msg("REGISTER sip:x SIP/2.0", "To: <sip:a@x>;tag=1"), TrafficNew},
	{"unknown method", msg("FOO sip:a@x SIP/2.0", "To: <sip:a@x>;tag=1"), TrafficNew},
	{"request without version", msg("INVITE sip:a@x", "To: <sip:a@x>;tag=1"), TrafficNew},
	{"garbage", "\x00\x01\x02 hello", TrafficNew},
	{"stray CR", "INVITE sip:a@x SIP/2.0\rTo: <sip:a@x>;tag=1\r\n\r\n", TrafficNew},
}

// strayNeutral is what ClassifySIP, which does not depend on the transport, makes of the
// classifyCases a datagram drops as stray.
var strayNeutral = map[string]Traffic{"stray response behind a request": TrafficDialog}

// classifyCases are datagrams (ClassifySIPDatagram); ClassifySIP sorts them the same,
// except that it has no stray responses.
func TestClassifySIP(t *testing.T) {
	for _, tt := range classifyCases {
		t.Run(tt.name, func(t *testing.T) {
			if got := ClassifySIPDatagram([]byte(tt.in), nil); got != tt.want {
				t.Errorf("ClassifySIPDatagram(%q) = %v, want %v", tt.in, got, tt.want)
			}
			want := tt.want
			if want == TrafficStray {
				want = TrafficResponse
				if k, ok := strayNeutral[tt.name]; ok {
					want = k
				}
			}
			if got := ClassifySIP([]byte(tt.in)); got != want {
				t.Errorf("ClassifySIP(%q) = %v, want %v", tt.in, got, want)
			}
		})
	}
}

func TestClassifySIPDoesNotAllocate(t *testing.T) {
	in := []byte(msg("INVITE sip:a@x SIP/2.0", via, `To: "Bob" <sip:a@x;user=phone> ; tag = abc`, "From: <sip:b@y>;tag=9"))
	if n := testing.AllocsPerRun(1000, func() { ClassifySIPDatagram(in, func(_, _ []byte) bool { return true }) }); n != 0 {
		t.Fatalf("%v allocations", n)
	}
}

func TestTrafficString(t *testing.T) {
	for k, want := range map[Traffic]string{TrafficNew: "new", TrafficDialog: "dialog", TrafficResponse: "response", TrafficConn: "conn", Traffic(99): "unknown"} {
		if got := k.String(); got != want {
			t.Errorf("%d: %q, want %q", k, got, want)
		}
	}
}

// FuzzClassifySIP checks that ClassifySIP never panics and only ever errs
// towards the tight bucket: whenever sipgo parses the same bytes, a
// TrafficResponse must parse as a response and a TrafficDialog request must
// be ACK or CANCEL or carry a To tag sipgo also sees.
func FuzzClassifySIP(f *testing.F) {
	for _, tt := range classifyCases {
		f.Add([]byte(tt.in))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		got := ClassifySIP(b)
		m, err := parse(b)
		if err != nil || m == nil {
			return
		}
		switch got {
		case TrafficResponse:
			if _, ok := m.(*siplib.Response); !ok {
				t.Fatalf("classified as response, sipgo parsed %T", m)
			}
		case TrafficDialog:
			req, ok := m.(*siplib.Request)
			if !ok {
				t.Fatalf("classified as dialog, sipgo parsed %T", m)
			}
			switch req.Method {
			case siplib.ACK, siplib.CANCEL:
				return
			}
			to := req.To()
			if to == nil {
				t.Fatalf("dialog %s without To", req.Method)
			}
			if tag, _ := to.Params.Get("tag"); tag == "" {
				t.Fatalf("dialog %s, sipgo sees no To tag in %q", req.Method, to.Value())
			}
		}
	})
}

// parse runs sipgo's datagram parser. It does not recover: sipgo's UDP read loop has no
// recover either, so the fuzz targets must fail on a sipgo panic (audit DOS-7).
func parse(b []byte) (siplib.Message, error) {
	return siplib.ParseMessage(b)
}
