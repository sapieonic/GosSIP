package netguard

import (
	"bytes"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	siplib "github.com/emiago/sipgo/sip"
)

// smsg is a stream message: header lines, Content-Length and body.
func smsg(body string, lines ...string) string {
	return strings.Join(lines, "\r\n") + "\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + body
}

var (
	sOK       = smsg("", "SIP/2.0 200 OK", via, "To: <sip:a@x>;tag=1")
	sInvite   = smsg("v=0\r\n", "INVITE sip:+918000000001@e SIP/2.0", via, "To: <sip:+918000000001@e>")
	sReInvite = smsg("", "INVITE sip:a@x SIP/2.0", via, "To: <sip:a@x>;tag=abc")
	sAck      = smsg("", "ACK sip:a@x SIP/2.0", via, "To: <sip:a@x>;tag=abc")
)

// completed feeds the reads and returns the kinds of the completed messages, and whether
// the stream refused a read.
func completed(reads ...string) ([]Traffic, bool) {
	var s SIPStream
	var got []Traffic
	for _, r := range reads {
		if !s.feed([]byte(r), func(k Traffic) bool { got = append(got, k); return true }) {
			s.broken = true
			return got, false
		}
	}
	return got, true
}

func TestSIPStreamFraming(t *testing.T) {
	N, D, R := TrafficNew, TrafficDialog, TrafficResponse
	bodyWithInvite := smsg("INVITE sip:x@y SIP/2.0\r\nTo: <sip:x@y>\r\nContent-Length: 0\r\n\r\n", "SIP/2.0 200 OK", via)
	for _, tt := range []struct {
		name  string
		reads []string
		want  []Traffic
		ok    bool
	}{
		{"one response", []string{sOK}, []Traffic{R}, true},
		{"response then INVITEs in one read", []string{sOK + sInvite + sInvite}, []Traffic{R, N, N}, true},
		{"keep-alives between", []string{"\r\n\r\n" + sOK + "\r\n\r\n" + sInvite}, []Traffic{R, N}, true},
		{"split in the start line", []string{sOK + "INVITE sip:+91800", sInvite[len("INVITE sip:+91800"):]}, []Traffic{R, N}, true},
		{"split in a CRLF", []string{sInvite[:strings.Index(sInvite, "\r\n")+1], sInvite[strings.Index(sInvite, "\r\n")+1:]}, []Traffic{N}, true},
		{"split in the body", []string{sInvite[:len(sInvite)-2], sInvite[len(sInvite)-2:] + sReInvite}, []Traffic{N, D}, true},
		{"body is not parsed", []string{bodyWithInvite + sAck}, []Traffic{R, D}, true},
		{"header end split", []string{strings.TrimSuffix(sOK, "\n"), "\n" + sInvite}, []Traffic{R, N}, true},
		{"compact l", []string{"SIP/2.0 200 OK\r\n" + via + "\r\nl: 3\r\n\r\nabc" + sInvite}, []Traffic{R, N}, true},
		{"last Content-Length wins", []string{"SIP/2.0 200 OK\r\n" + via + "\r\nContent-Length: 50\r\nContent-Length: 0\r\n\r\n" + sInvite}, []Traffic{R, N}, true},
		{"folded Content-Length", []string{"SIP/2.0 200 OK\r\n" + via + "\r\nContent-Length:\r\n 3\r\n\r\nabc" + sInvite}, []Traffic{R, N}, true},
		{"missing Content-Length", []string{"SIP/2.0 200 OK\r\n" + via + "\r\n\r\n" + sInvite}, nil, false},
		{"invalid Content-Length", []string{"SIP/2.0 200 OK\r\nContent-Length: 1x\r\n\r\n" + sInvite}, nil, false},
		{"negative Content-Length", []string{"SIP/2.0 200 OK\r\nContent-Length: -1\r\n\r\n"}, nil, false},
		{"too large", []string{"SIP/2.0 200 OK\r\nContent-Length: 70000\r\n\r\n"}, nil, false},
		{"stray CR", []string{"SIP/2.0 200 OK\rX\r\n\r\n"}, nil, false},
		{"endless header", []string{"INVITE sip:a@x SIP/2.0\r\n", strings.Repeat("X-A: b\r\n", MaxSIPMessage/8+1)}, nil, false},
		{"incomplete", []string{"INVITE sip:a@x SIP/2.0\r\nTo: <sip:a@x>\r\n"}, nil, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := completed(tt.reads...)
			if ok != tt.ok || !slices.Equal(got, tt.want) {
				t.Fatalf("got %v ok=%v, want %v ok=%v", got, ok, tt.want, tt.ok)
			}
		})
	}
}

// Wherever a stream is cut into two reads, the same messages are charged.
func TestSIPStreamEverySplit(t *testing.T) {
	stream := "\r\n" + sOK + sInvite + "\r\n\r\n" + sReInvite + sAck + sInvite
	want := []Traffic{TrafficResponse, TrafficNew, TrafficDialog, TrafficDialog, TrafficNew}
	for i := range len(stream) + 1 {
		for j := i; j <= len(stream); j += 7 {
			got, ok := completed(stream[:i], stream[i:j], stream[j:])
			// A read of a lone CR or LF is a keep-alive to sipgo too; the message after it
			// then starts with a stray byte and may only be charged more strictly.
			if !ok || !atLeastAsStrict(got, want) {
				t.Fatalf("split %d/%d: %v ok=%v", i, j, got, ok)
			}
		}
	}
}

// atLeastAsStrict reports whether got charges the same messages as want, each under the
// same or a stricter kind (TrafficNew < TrafficDialog < TrafficResponse).
func atLeastAsStrict(got, want []Traffic) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] > want[i] {
			return false
		}
	}
	return true
}

func TestSIPStreamFeedChargesEveryRead(t *testing.T) {
	var s SIPStream
	var got []Traffic
	charge := func(k Traffic) bool { got = append(got, k); return true }
	for _, r := range []string{"\r\n\r\n", sInvite[:10], sInvite[10:], sOK + sOK} {
		if !s.Feed([]byte(r), charge) {
			t.Fatal("refused")
		}
	}
	want := []Traffic{TrafficDialog, TrafficDialog, TrafficNew, TrafficResponse, TrafficResponse}
	if !slices.Equal(got, want) {
		t.Fatalf("charged %v, want %v", got, want)
	}
	if !s.Idle() {
		t.Fatal("not idle between messages")
	}
}

// A refused charge stops the read at once and the stream refuses everything after.
func TestSIPStreamStopsOnRefusal(t *testing.T) {
	var s SIPStream
	n := 0
	ok := s.Feed([]byte(sOK+sInvite+sInvite+sInvite), func(k Traffic) bool {
		n++
		return k != TrafficNew
	})
	if ok || n != 2 {
		t.Fatalf("ok=%v after %d charges", ok, n)
	}
	var b SIPStream
	if b.Feed([]byte("SIP/2.0 200 OK\r\n\r\n"), func(Traffic) bool { return true }) {
		t.Fatal("missing Content-Length accepted")
	}
	if b.Feed([]byte(sOK), func(Traffic) bool { return true }) || b.Idle() {
		t.Fatal("broken stream accepted a read")
	}
}

// A stream cannot be spoofed blind, so the stray-response check (a UDP guard) does not
// apply to it: a response without a z9hG4bK branch on a TCP connection is charged as a
// response and the connection, with every dialog signalled on it, is kept (review D3).
// Requests behind it are still charged.
func TestSIPStreamStrayResponseKeepsStream(t *testing.T) {
	stray := "SIP/2.0 200 OK\r\nVia: SIP/2.0/TCP 192.0.2.1;branch=1234\r\n" +
		"From: <sip:a@b>;tag=1\r\nTo: <sip:c@d>;tag=2\r\nCall-ID: x\r\nCSeq: 1 OPTIONS\r\nContent-Length: 0\r\n\r\n"
	s := SIPStream{Known: knownSet("live-1")}
	var got []Traffic
	charge := func(k Traffic) bool { got = append(got, k); return k != TrafficStray }
	if !s.Feed([]byte(stray), charge) {
		t.Fatal("one stray response failed the stream")
	}
	if !s.Feed([]byte(stray+sInvite+byeKnown), charge) {
		t.Fatal("stream failed after a stray response")
	}
	want := []Traffic{TrafficResponse, TrafficResponse, TrafficNew, TrafficKnown}
	if !slices.Equal(got, want) {
		t.Fatalf("charged %v, want %v", got, want)
	}
}

func TestClassifySIPPipelined(t *testing.T) {
	for _, tt := range []struct {
		name string
		in   string
		want Traffic
	}{
		{"response then INVITEs", sOK + sInvite + sInvite, TrafficNew},
		{"response then re-INVITE", sOK + sReInvite, TrafficDialog},
		{"responses", sOK + sOK + "\r\n\r\n", TrafficResponse},
		{"INVITE inside a body", smsg(sInvite, "SIP/2.0 200 OK", via), TrafficResponse},
	} {
		if got := ClassifySIP([]byte(tt.in)); got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}

// FuzzSIPStream cuts a byte stream into reads and feeds it both to SIPStream and to sipgo's
// stream parser, the way sipgo's TCP transport does once the read filter passes a read. No
// message sipgo hands to the stack may go uncharged, and no request may be charged as a
// response.
func FuzzSIPStream(f *testing.F) {
	f.Add([]byte(sOK+sInvite+sInvite), uint16(7), uint16(90))
	f.Add([]byte("\r\n\r\n"+sOK+"\r\n"+sReInvite+sAck), uint16(1), uint16(2))
	f.Add([]byte("SIP/2.0 200 OK\r\nContent-Length:\r\n 3\r\n\r\nabc"+sInvite), uint16(30), uint16(31))
	f.Add([]byte("SIP/2.0 200 OK\r\nX-A: b\r\n Content-Length: 5\r\nl: 0\r\n\r\n"+sInvite), uint16(26), uint16(27))
	for _, tt := range classifyCases {
		f.Add([]byte(tt.in), uint16(3), uint16(5))
	}
	f.Fuzz(func(t *testing.T, data []byte, cut1, cut2 uint16) {
		c1 := int(cut1) % (len(data) + 1)
		c2 := c1 + int(cut2)%(len(data)-c1+1)
		reads := [][]byte{data[:c1], data[c1:c2], data[c2:]}

		var s SIPStream
		var ours []Traffic
		par := siplib.NewParser().NewSIPStream()
		var theirs []siplib.Message
		for _, r := range reads {
			if len(r) == 0 || len(bytes.Trim(r, "\x00")) == 0 {
				continue // sipgo skips these before the read filter
			}
			idle := s.Idle()
			if !s.feed(r, func(k Traffic) bool { ours = append(ours, k); return true }) {
				break
			}
			if len(r) <= 4 && idle && len(bytes.Trim(r, "\r\n")) == 0 {
				continue // sipgo's keep-alive rule (its parser is between messages when we are)
			}
			err := parseStream(par, r, func(m siplib.Message) { theirs = append(theirs, m) })
			if err != nil && !errors.Is(err, siplib.ErrParseSipPartial) {
				break // sipgo closes the connection
			}
		}
		if len(theirs) > len(ours) {
			t.Fatalf("sipgo parsed %d messages, %d charged (%v)", len(theirs), len(ours), ours)
		}
		for i, m := range theirs {
			checkKind(t, ours[i], m)
		}
	})
}

// parseStream runs sipgo's stream parser. It does not recover: sipgo's TCP read loop has
// no recover either, so a panic there would stop the edge, and the fuzz target must fail
// on it (audit DOS-7).
func parseStream(par *siplib.ParserStream, b []byte, cb func(siplib.Message)) error {
	return par.ParseSIPStream(b, cb)
}

// checkKind fails when kind is looser than what sipgo made of m as far as framing goes: a
// request is never charged as a response. Whether a request deserves TrafficDialog is
// ClassifySIP's business (FuzzClassifySIP).
func checkKind(t *testing.T, kind Traffic, m siplib.Message) {
	t.Helper()
	_, isResp := m.(*siplib.Response)
	switch kind {
	case TrafficResponse:
		if !isResp {
			t.Fatalf("charged as response, sipgo parsed %T", m)
		}
	case TrafficDialog:
		if isResp {
			t.Fatalf("charged as dialog, sipgo parsed a response")
		}
	}
}
